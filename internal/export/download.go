package export

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"github.com/withlakeview/lakeview-export/internal/lakeview"
)

const (
	// A URL that storage still refuses after two fresh signatures is not an expiry.
	maxRefetchesPerObject = 2
	// Network drops and storage 5xx: retried from where the file stopped.
	maxRetriesPerObject = 3
)

// A single-part upload's ETag is the MD5 of the file. A multipart one has a "-<parts>" suffix
// and is no checksum, so it is not compared.
var md5ETag = regexp.MustCompile(`^[0-9a-f]{32}$`)

// urlSource hands out the manifest's signed URLs and re-reads the export on storage 403 or 404.
// gen counts the re-reads. When several downloads need fresh URLs, only the first one
// re-reads the export; the others see gen has moved on and use the fresh URLs.
type urlSource struct {
	client *lakeview.Client
	id     string

	mu      sync.Mutex
	gen     int
	objects []lakeview.Object
	urls    map[string]string
	refused map[string]bool
	seen    map[string]bool
	skipped []lakeview.SkippedVideo
}

func newURLSource(client *lakeview.Client, exp lakeview.Export) *urlSource {
	s := &urlSource{client: client, id: exp.ID, seen: make(map[string]bool), skipped: []lakeview.SkippedVideo{}}
	s.set(exp.Manifest)
	return s
}

func (s *urlSource) set(m *lakeview.Manifest) {
	// Only the current read explains missing URLs. Keep every skip for export.json.
	s.refused = make(map[string]bool, len(m.Skipped))
	for _, video := range m.Skipped {
		s.refused[video.VideoID] = true
		if !s.seen[video.VideoID] {
			s.seen[video.VideoID] = true
			s.skipped = append(s.skipped, video)
		}
	}
	s.objects = m.Objects
	s.urls = make(map[string]string, len(m.Objects))
	for _, obj := range m.Objects {
		s.urls[obj.Key] = obj.URL
	}
}

func (s *urlSource) get(obj lakeview.Object) (string, int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.urls[obj.Key], s.gen, s.refused[obj.VideoID]
}

func (s *urlSource) refresh(ctx context.Context, seen int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if seen != s.gen {
		return nil
	}
	exp, err := s.client.GetExport(ctx, s.id)
	if err != nil {
		return fmt.Errorf("re-reading the export for fresh URLs: %w", err)
	}
	if exp.Manifest == nil {
		return fmt.Errorf("export %s is %s and has no manifest any more", s.id, exp.Status)
	}
	s.set(exp.Manifest)
	s.gen++
	return nil
}

type outcome struct {
	skipped bool // already there
	refused bool // left out by Lakeview, which the skipped list reports
	deleted bool
	missing bool
	reason  string // empty for a finished file
}

// downloadObject resumes a partial download and records the finished file in SHA256SUMS.
func downloadObject(ctx context.Context, o Options, urls *urlSource, sums *sumsFile, obj lakeview.Object) (outcome, error) {
	rel := "files/" + obj.Key
	path, err := localPath(o.Dir, "files", obj.Key)
	if err != nil {
		return outcome{}, err
	}
	if sums.has(rel) {
		if _, err := os.Stat(path); err == nil {
			return outcome{skipped: true}, nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return outcome{}, err
	}

	part := path + ".part"
	omit := func(reason string, deleted bool) (outcome, error) {
		// Partial files outside the export cannot be resumed.
		if deleted {
			if err := os.Remove(part); err != nil && !os.IsNotExist(err) {
				return outcome{}, err
			}
		}
		return outcome{reason: reason, deleted: deleted}, nil
	}
	var checked404 bool
	var etag string
	for refetches, retries := 0, 0; ; {
		signed, gen, refusedVideo := urls.get(obj)
		if signed == "" {
			if refusedVideo {
				return outcome{refused: true}, nil
			}
			return omit("no longer in the export (deleted, taken down or replaced)", true)
		}
		before := fileSize(part)
		etag, err = fetchInto(ctx, signed, part)
		if err == nil {
			break
		}
		// The caps are for a file that makes no progress. A long download that keeps moving may
		// drop and outlive its URL many times.
		if fileSize(part) > before {
			refetches, retries = 0, 0
		}
		var refused storageRefusal
		switch {
		case errors.Is(err, errNotFound):
			if checked404 {
				return outcome{missing: true, reason: "storage has no file that Lakeview still lists (404)"}, nil
			}
			checked404 = true
			if err := urls.refresh(ctx, gen); err != nil {
				return outcome{}, err
			}
		case errors.Is(err, errExpired) && refetches < maxRefetchesPerObject:
			refetches++
			if err := urls.refresh(ctx, gen); err != nil {
				return outcome{}, err
			}
		case errors.Is(err, errExpired):
			return omit("storage refused the file even with fresh links (403)", false)
		case errors.As(err, &refused):
			return omit(refused.Error(), false)
		case isTransient(err) && retries < maxRetriesPerObject && ctx.Err() == nil:
			retries++
			if err := o.Sleep(ctx, time.Duration(retries)*2*time.Second); err != nil {
				return outcome{}, err
			}
		default:
			return outcome{}, fmt.Errorf("%s: %w", obj.Key, err)
		}
	}

	sha, sum, err := hashFile(part)
	if err != nil {
		return outcome{}, err
	}
	if md5ETag.MatchString(etag) && etag != sum {
		if err := os.Remove(part); err != nil {
			return outcome{}, err
		}
		return omit("checksum differs from the one storage holds", false)
	}
	if err := os.Rename(part, path); err != nil {
		return outcome{}, err
	}
	return outcome{}, sums.add(rel, sha)
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

type transientError struct{ err error }

func (e transientError) Error() string { return e.err.Error() }
func (e transientError) Unwrap() error { return e.err }

func isTransient(err error) bool {
	var t transientError
	return errors.As(err, &t)
}

func hashFile(path string) (sha, sum string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	s, m := sha256.New(), md5.New()
	if _, err := io.Copy(io.MultiWriter(s, m), f); err != nil {
		return "", "", err
	}
	return hex.EncodeToString(s.Sum(nil)), hex.EncodeToString(m.Sum(nil)), nil
}

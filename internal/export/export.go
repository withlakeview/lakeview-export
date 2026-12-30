// Package export downloads a whole Lakeview library into a folder and can check it later.
//
// The folder holds:
//
//	files/<object key>    every file in the export, under the key Lakeview stores it at
//	metadata/<id>.json    each Video as GET /v1/videos/{id} returns it
//	export.json           the export's manifest without its signed URLs: which file is which
//	SHA256SUMS            one line per finished file, in the format `sha256sum -c` reads
//	.lakeview-export.json the export id and tiers, so running again resumes the same export
package export

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/withlakeview/lakeview-export/internal/lakeview"
)

const stateFile = ".lakeview-export.json"

// Lakeview's own poll interval; used when an answer leaves it out.
const defaultPollAfter = 3 * time.Second

type Options struct {
	Client *lakeview.Client
	Dir    string
	// Tiers is sent as the export's `tiers`: "assets" adds generated Assets such as captions,
	// "renditions" adds the encoded Renditions. The Source and uploaded Assets always come.
	Tiers    []string
	Parallel int
	// New ignores a saved export and starts another, for a library that changed since.
	New bool
	Log io.Writer
	// Sleep waits between polls and between retries. Nil means lakeview.Sleep.
	Sleep func(context.Context, time.Duration) error
}

// Summary counts files and records each missing file or Video's details.
type Summary struct {
	Downloaded, Skipped, Gone int
	Omissions                 []Omission
}

// Omission explains why a file or Video details were left out.
type Omission struct {
	VideoID, Title string
	Key            string // empty for Video details
	Reason         string
	Deleted        bool // Video details returned 404 or the file left the export
	Missing        bool // storage returned 404 twice for a file Lakeview still lists
}

// HasMissing reports whether storage lacked a file Lakeview still listed.
func (s Summary) HasMissing() bool {
	for _, item := range s.Omissions {
		if item.Missing {
			return true
		}
	}
	return false
}

// HasRefusals reports omissions that need another run, including missing files.
func (s Summary) HasRefusals() bool {
	for _, item := range s.Omissions {
		if !item.Deleted {
			return true
		}
	}
	return false
}

func (s *Summary) logOmissions(w io.Writer) {
	reasons := make(map[string][]string)
	for _, item := range s.Omissions {
		if !slices.Contains(reasons[item.VideoID], item.Reason) {
			reasons[item.VideoID] = append(reasons[item.VideoID], item.Reason)
		}
	}
	for _, item := range s.Omissions {
		if list := reasons[item.VideoID]; len(list) > 0 {
			fmt.Fprintf(w, "Video %s %q not fully exported: %s\n", item.VideoID, item.Title, strings.Join(list, ", "))
			delete(reasons, item.VideoID)
		}
	}
}

// Run starts or resumes an export into o.Dir. It records omissions in the summary
// and continues. Other errors stop the run, which can be resumed.
func Run(ctx context.Context, o Options) (Summary, error) {
	if o.Parallel < 1 {
		o.Parallel = 1
	}
	if o.Log == nil {
		o.Log = io.Discard
	}
	if o.Sleep == nil {
		o.Sleep = lakeview.Sleep
	}
	if err := os.MkdirAll(o.Dir, 0o755); err != nil {
		return Summary{}, err
	}

	exp, state, err := startOrResume(ctx, o)
	if err != nil {
		return Summary{}, err
	}
	if exp, err = waitUntilBuilt(ctx, o, exp); err != nil {
		return Summary{}, err
	}
	m := exp.Manifest
	urls := newURLSource(o.Client, exp)
	m.Skipped = urls.skipped
	logSkipped(o.Log, m.Skipped)

	// Check the initial keys and IDs before writing the manifest.
	for _, obj := range m.Objects {
		if _, err := localPath(o.Dir, "files", obj.Key); err != nil {
			return Summary{}, err
		}
	}
	for _, v := range m.Videos {
		if _, err := localPath(o.Dir, "metadata", v.ID+".json"); err != nil {
			return Summary{}, err
		}
	}
	if err := writeManifest(o.Dir, m); err != nil {
		return Summary{}, err
	}

	sums, err := openSums(o.Dir)
	if err != nil {
		return Summary{}, err
	}
	summary, err := downloadAll(ctx, o, exp, sums, urls)
	defer summary.logOmissions(o.Log)
	if urls.gen > 0 || summary.Gone > 0 {
		deleted := make(map[string]bool)
		for _, item := range summary.Omissions {
			if item.Deleted {
				deleted[item.Key] = true
			}
		}
		// Keep files already downloaded even if a later read stopped listing them.
		m.Objects = slices.DeleteFunc(m.Objects, func(obj lakeview.Object) bool {
			_, listed := urls.urls[obj.Key]
			return (!listed || deleted[obj.Key]) && !sums.has("files/"+obj.Key)
		})
		m.Counts.Objects = len(m.Objects)
		logSkipped(o.Log, urls.skipped[len(m.Skipped):])
		m.Skipped = urls.skipped
		err = errors.Join(err, writeManifest(o.Dir, m))
	}
	if err != nil {
		return summary, err
	}
	// Any metadata omission keeps MetadataDone false so the next run reads the details again.
	beforeMetadata := len(summary.Omissions)
	if err := writeMetadata(ctx, o, m.Videos, !state.MetadataDone, &summary); err != nil {
		return summary, err
	}
	state.MetadataDone = len(summary.Omissions) == beforeMetadata
	if err := writeState(o.Dir, state); err != nil {
		return summary, err
	}
	fmt.Fprintf(o.Log, "done: %d downloaded, %d already there, %d no longer in the export, %d videos\n", summary.Downloaded, summary.Skipped, summary.Gone, len(m.Videos))
	return summary, nil
}

func logSkipped(log io.Writer, skipped []lakeview.SkippedVideo) {
	for _, video := range skipped {
		message := video.Reason
		switch video.Reason {
		case "video_archived":
			message = "renditions not exported, the video is archived"
		case "no_edition":
			message = "Lakeview has no processed files for it"
		case "video_deleted":
			message = "the video was deleted"
		}
		fmt.Fprintf(log, "Video %s %q: %s\n", video.VideoID, video.Title, message)
	}
}

// downloadAll runs o.Parallel downloads at once and cancels the others on a fatal error.
func downloadAll(ctx context.Context, o Options, exp lakeview.Export, sums *sumsFile, urls *urlSource) (Summary, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	objects := exp.Manifest.Objects
	queued := make(map[string]bool, len(objects))
	for _, obj := range objects {
		queued[obj.Key] = true
	}
	titles := make(map[string]string, len(exp.Manifest.Videos))
	for _, v := range exp.Manifest.Videos {
		titles[v.ID] = v.Title
	}
	var summary Summary
	var finished int
	var mu sync.Mutex // protects the summary, progress count and log
	var firstErr error
	var errOnce sync.Once
	var wg sync.WaitGroup

	for start := 0; start < len(objects); {
		gen := urls.gen
		jobs := make(chan lakeview.Object)
		for range o.Parallel {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for obj := range jobs {
					outcome, err := downloadObject(ctx, o, urls, sums, obj)
					if err != nil {
						errOnce.Do(func() { firstErr = err; cancel() })
						continue
					}
					mu.Lock()
					switch {
					case outcome.refused:
					case outcome.skipped:
						summary.Skipped++
					case outcome.reason != "":
						if outcome.deleted {
							summary.Gone++
						}
						summary.Omissions = append(summary.Omissions, Omission{
							VideoID: obj.VideoID, Title: titles[obj.VideoID], Key: obj.Key,
							Reason: outcome.reason, Deleted: outcome.deleted, Missing: outcome.missing,
						})
					default:
						summary.Downloaded++
					}
					finished++
					fmt.Fprintf(o.Log, "[%d/%d] %s\n", finished, len(objects), obj.Key)
					mu.Unlock()
				}
			}()
		}
	send:
		for _, obj := range objects[start:] {
			select {
			case jobs <- obj:
			case <-ctx.Done():
				break send
			}
		}
		close(jobs)
		wg.Wait()
		if gen == urls.gen {
			break
		}

		// A replacement can introduce new keys while we refresh the links.
		start = len(objects)
		for _, obj := range urls.objects {
			if !queued[obj.Key] {
				queued[obj.Key] = true
				objects = append(objects, obj)
			}
		}
		if ctx.Err() != nil {
			break
		}
	}
	exp.Manifest.Objects = objects

	if firstErr == nil {
		firstErr = ctx.Err()
	}
	return summary, firstErr
}

// writeManifest keeps the manifest without its URLs: they are signed, expire within the
// hour, and would let anyone holding the file download the library until then.
func writeManifest(dir string, m *lakeview.Manifest) error {
	unsigned := *m
	unsigned.Objects = make([]lakeview.Object, len(m.Objects))
	for i, obj := range m.Objects {
		obj.URL = ""
		unsigned.Objects[i] = obj
	}
	raw, err := json.MarshalIndent(unsigned, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "export.json"), append(raw, '\n'), 0o644)
}

// writeMetadata skips a Video whose file is there from an earlier run, unless refresh is set.
// It records deletions and refusals in the summary and continues with the next Video.
func writeMetadata(ctx context.Context, o Options, videos []lakeview.Video, refresh bool, summary *Summary) error {
	for _, v := range videos {
		path, _ := localPath(o.Dir, "metadata", v.ID+".json")
		if _, err := os.Stat(path); err == nil && !refresh {
			continue
		}
		raw, err := o.Client.GetVideo(ctx, v.ID)
		var apiErr *lakeview.APIError
		if errors.As(err, &apiErr) && apiErr.Status >= 400 && apiErr.Status < 500 && apiErr.Status != 401 && apiErr.Status != 429 {
			item := Omission{VideoID: v.ID, Title: v.Title, Reason: fmt.Sprintf("Lakeview refused video details (%d)", apiErr.Status)}
			if apiErr.Status == 404 {
				item.Deleted = true
				item.Reason = "deleted"
			}
			summary.Omissions = append(summary.Omissions, item)
			continue
		}
		if err != nil {
			return fmt.Errorf("reading video %s: %w", v.ID, err)
		}
		content := []byte(raw)
		if indented, err := indentJSON(raw); err == nil {
			content = indented
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := writeAtomically(path, append(content, '\n')); err != nil {
			return err
		}
	}
	return nil
}

func indentJSON(raw []byte) ([]byte, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	return json.MarshalIndent(v, "", "  ")
}

func writeAtomically(path string, content []byte) error {
	tmp := path + ".part"
	if err := os.WriteFile(tmp, content, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// localPath joins a server-given name under dir/sub and refuses one that would land outside it.
func localPath(dir, sub, name string) (string, error) {
	rel := filepath.FromSlash(name)
	if name == "" || strings.ContainsAny(name, "\\\n\r") || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("unsafe name %q in the export: it would be written outside %s", name, filepath.Join(dir, sub))
	}
	return filepath.Join(dir, sub, rel), nil
}

package export

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/withlakeview/lakeview-export/internal/lakeview"
)

func options(f *fakeLakeview, dir string) Options {
	return Options{
		Client:   lakeview.New(f.apiURL(), "tok_secret"),
		Dir:      dir,
		Tiers:    []string{"assets"},
		Parallel: 2,
		Log:      &bytes.Buffer{},
		Sleep:    func(context.Context, time.Duration) error { return nil },
	}
}

func sha(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func saveState(t *testing.T, dir, state string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, stateFile), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
}

// savePart leaves files/<key>.part as a stopped download would.
func savePart(t *testing.T, dir, key, content string) {
	t.Helper()
	path := filepath.Join(dir, "files", filepath.FromSlash(key)+".part")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRunDownloadsTheLibraryWithChecksumsAndMetadata(t *testing.T) {
	f := newFakeLakeview(t)
	f.statuses = []string{"queued", "running", "succeeded"}
	f.addObject("vid_a", "vid_a/source.mp4", "original video a")
	f.addObject("vid_a", "vid_a/captions/en.vtt", "WEBVTT\n\nhello")
	f.addObject("vid_b", "vid_b/source.mov", "original video b")
	dir := t.TempDir()

	summary, err := Run(context.Background(), options(f, dir))
	if err != nil {
		t.Fatal(err)
	}

	if summary.Downloaded != 3 || summary.Skipped != 0 {
		t.Fatalf("summary = %+v", summary)
	}
	if f.creates != 1 || f.createBodies[0] != `{"tiers":["assets"]}` || f.idemKeys[0] == "" {
		t.Fatalf("creates=%d bodies=%q idempotency keys=%q", f.creates, f.createBodies, f.idemKeys)
	}
	for _, h := range f.authHeaders {
		if h != "Bearer tok_secret" {
			t.Fatalf("Authorization = %q", h)
		}
	}
	if got := readFile(t, filepath.Join(dir, "files", "vid_a", "captions", "en.vtt")); got != "WEBVTT\n\nhello" {
		t.Fatalf("caption = %q", got)
	}
	sums := readFile(t, filepath.Join(dir, "SHA256SUMS"))
	for key, content := range map[string]string{
		"vid_a/source.mp4":      "original video a",
		"vid_a/captions/en.vtt": "WEBVTT\n\nhello",
		"vid_b/source.mov":      "original video b",
	} {
		if !strings.Contains(sums, sha(content)+"  files/"+key+"\n") {
			t.Fatalf("SHA256SUMS lacks %s:\n%s", key, sums)
		}
	}
	if got := readFile(t, filepath.Join(dir, "metadata", "vid_b.json")); !strings.Contains(got, `"title": "Title vid_b"`) {
		t.Fatalf("metadata = %s", got)
	}
	manifest := readFile(t, filepath.Join(dir, "export.json"))
	if !strings.Contains(manifest, `"skipped": []`) {
		t.Errorf("missing empty skipped list: %s", manifest)
	}
	if strings.Contains(manifest, "X-Amz-Signature") || !strings.Contains(manifest, `"key": "vid_b/source.mov"`) {
		t.Fatalf("export.json must list the objects without their signed URLs:\n%s", manifest)
	}
	if entries, _ := filepath.Glob(filepath.Join(dir, "files", "*", "*.part")); len(entries) != 0 {
		t.Fatalf("left part files: %v", entries)
	}
}

func TestRunResumesAPartialFileOfTheSameExport(t *testing.T) {
	f := newFakeLakeview(t)
	f.addObject("vid_a", "vid_a/source.mp4", "0123456789abcdef")
	dir := t.TempDir()
	saveState(t, dir, `{"export_id":"exp_1","tiers":["assets"]}`)
	savePart(t, dir, "vid_a/source.mp4", "0123456789")

	if _, err := Run(context.Background(), options(f, dir)); err != nil {
		t.Fatal(err)
	}

	if f.creates != 0 {
		t.Fatalf("started a new export instead of resuming exp_1")
	}
	if len(f.ranges) != 1 || f.ranges[0] != "bytes=10-" {
		t.Fatalf("ranges = %q", f.ranges)
	}
	if got := readFile(t, filepath.Join(dir, "files", "vid_a", "source.mp4")); got != "0123456789abcdef" {
		t.Fatalf("file = %q", got)
	}
	if !strings.Contains(readFile(t, filepath.Join(dir, "SHA256SUMS")), sha("0123456789abcdef")) {
		t.Fatal("the checksum must cover the whole file, not only the resumed part")
	}
}

func TestRunSkipsFilesAlreadyDownloaded(t *testing.T) {
	f := newFakeLakeview(t)
	f.addObject("vid_a", "vid_a/source.mp4", "original")
	dir := t.TempDir()
	if _, err := Run(context.Background(), options(f, dir)); err != nil {
		t.Fatal(err)
	}
	gets := f.storageGets

	summary, err := Run(context.Background(), options(f, dir))
	if err != nil {
		t.Fatal(err)
	}

	if f.storageGets != gets || summary.Skipped != 1 || summary.Downloaded != 0 {
		t.Fatalf("second run fetched %d more objects; summary %+v", f.storageGets-gets, summary)
	}
	if strings.Count(readFile(t, filepath.Join(dir, "SHA256SUMS")), "\n") != 1 {
		t.Fatal("SHA256SUMS lists the file twice")
	}
}

func TestRunFetchesFreshURLsWhenTheyExpire(t *testing.T) {
	f := newFakeLakeview(t)
	f.expireOnce = true
	f.addObject("vid_a", "vid_a/source.mp4", "original")
	dir := t.TempDir()

	if _, err := Run(context.Background(), options(f, dir)); err != nil {
		t.Fatal(err)
	}

	if f.generation < 2 {
		t.Fatalf("manifest read %d times; expected a re-read after the 403", f.generation)
	}
	if got := readFile(t, filepath.Join(dir, "files", "vid_a", "source.mp4")); got != "original" {
		t.Fatalf("file = %q", got)
	}
}

func TestRunRejectsAFileWhoseETagDoesNotMatch(t *testing.T) {
	f := newFakeLakeview(t)
	f.badETag = "00000000000000000000000000000000"
	f.addObject("vid_a", "vid_a/source.mp4", "original")
	dir := t.TempDir()

	s, err := Run(t.Context(), options(f, dir))

	if err != nil || !s.HasRefusals() || s.HasMissing() || len(s.Omissions) != 1 || !strings.Contains(s.Omissions[0].Reason, "checksum") {
		t.Fatalf("summary=%+v err=%v", s, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "files", "vid_a", "source.mp4.part")); !os.IsNotExist(err) {
		t.Fatal("corrupt partial file left behind")
	}
	if _, statErr := os.Stat(filepath.Join(dir, "files", "vid_a", "source.mp4")); !os.IsNotExist(statErr) {
		t.Fatal("a corrupt file must not be kept under its final name")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "SHA256SUMS")); len(b) != 0 {
		t.Fatalf("SHA256SUMS = %q", b)
	}
}

func TestRunRefusesAKeyThatEscapesTheFolder(t *testing.T) {
	f := newFakeLakeview(t)
	f.addObject("vid_a", "vid_a/../../evil", "x")
	dir := t.TempDir()

	_, err := Run(context.Background(), options(f, dir))

	if err == nil || !strings.Contains(err.Error(), "unsafe") {
		t.Fatalf("err = %v", err)
	}
	if f.storageGets != 0 {
		t.Fatal("downloaded before checking the key")
	}
}

func TestRunReportsWhyTheExportFailed(t *testing.T) {
	f := newFakeLakeview(t)
	f.statuses = []string{"running", "failed"}
	f.failReason = "too_many_objects"

	_, err := Run(context.Background(), options(f, t.TempDir()))

	if err == nil || !strings.Contains(err.Error(), "too_many_objects") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunStartsANewExportWhenTheSavedOneIsGone(t *testing.T) {
	f := newFakeLakeview(t)
	f.addObject("vid_a", "vid_a/source.mp4", "original")
	dir := t.TempDir()
	saveState(t, dir, `{"export_id":"exp_gone","tiers":["assets"]}`)

	if _, err := Run(context.Background(), options(f, dir)); err != nil {
		t.Fatal(err)
	}

	if f.creates != 1 {
		t.Fatalf("creates = %d", f.creates)
	}
	var state savedState
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(dir, stateFile))), &state); err != nil || state.ExportID != "exp_1" {
		t.Fatalf("state = %v (%v)", state, err)
	}
}

func TestRunContinuesPastRefusedFilesAndRetriesThemNextTime(t *testing.T) {
	f := newFakeLakeview(t)
	f.storageStatus = map[string]int{"a/1": 403, "a/2": 410, "a/3": 410}
	o := options(f, t.TempDir())
	for key := range f.storageStatus {
		f.addObject("a", key, "segment")
		savePart(t, o.Dir, key, "seg")
	}
	f.addObject("b", "b/source", "rest")
	s, err := Run(t.Context(), o)
	if err != nil || s.Downloaded != 1 || f.polls != 3 || len(s.Omissions) != 3 || !s.HasRefusals() {
		t.Fatalf("summary=%+v polls=%d err=%v", s, f.polls, err)
	}
	for _, item := range s.Omissions {
		if item.VideoID != "a" || item.Title != "Title a" || f.storageStatus[item.Key] == 0 || item.Deleted || item.Reason == "" || strings.Contains(item.Reason, "secret") {
			t.Fatalf("unexpected omission: %+v", item)
		}
	}
	log := o.Log.(*bytes.Buffer).String()
	if strings.Count(log, "Title a") != 1 || !strings.Contains(log, "403") || strings.Count(log, "410") != 1 || strings.Contains(log, "secret") {
		t.Fatal(log)
	}
	if sums := readFile(t, filepath.Join(o.Dir, "SHA256SUMS")); strings.Contains(sums, "files/a/") {
		t.Fatal(sums)
	}
	for key := range f.storageStatus {
		if got := readFile(t, filepath.Join(o.Dir, "files", key+".part")); got != "seg" {
			t.Fatalf("%s.part = %q", key, got)
		}
	}
	f.mu.Lock()
	f.storageStatus = nil
	f.ranges = nil
	f.mu.Unlock()
	s, err = Run(t.Context(), o)
	if got := strings.Join(f.ranges, ","); got != "bytes=3-,bytes=3-,bytes=3-" {
		t.Fatalf("resume ranges = %q", got)
	}
	if err != nil || s.Downloaded != 3 || s.Skipped != 1 {
		t.Fatalf("summary=%+v err=%v", s, err)
	}
}

func TestRunDownloadsReplacementOnRefresh(t *testing.T) {
	f := newFakeLakeview(t)
	f.addObject("a", "a/old", "original")
	f.addObject("a", "a/new", "trimmed")
	f.omitOnRefresh = "a/old"
	f.addOnRefresh = "a/new"
	f.storageStatus = map[string]int{"a/old": 404}
	o := options(f, t.TempDir())

	s, err := Run(t.Context(), o)
	if err != nil || s.Downloaded != 1 || s.Gone != 1 || len(s.Omissions) != 1 || s.Omissions[0].Key != "a/old" {
		t.Fatalf("summary=%+v err=%v log=%s", s, err, o.Log)
	}
	if got := readFile(t, filepath.Join(o.Dir, "files", "a", "new")); got != "trimmed" {
		t.Fatalf("replacement = %q", got)
	}
	if got := readFile(t, filepath.Join(o.Dir, "SHA256SUMS")); got != sha("trimmed")+"  files/a/new\n" {
		t.Fatalf("SHA256SUMS = %q", got)
	}
	var m lakeview.Manifest
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(o.Dir, "export.json"))), &m); err != nil {
		t.Fatal(err)
	}
	if m.Counts.Objects != 1 || len(m.Objects) != 1 || m.Objects[0].Key != "a/new" || m.Objects[0].URL != "" {
		t.Fatalf("manifest = %+v", m)
	}
}

func TestRunReportsAFileNoLongerInTheExport(t *testing.T) {
	f := newFakeLakeview(t)
	f.addObject("a", "a/source", "original")
	f.addObject("b", "b/source", "rest")
	f.omitOnRefresh = "a/source"
	f.expireOnce = true
	o := options(f, t.TempDir())
	savePart(t, o.Dir, "a/source", "orig")
	s, err := Run(t.Context(), o)
	if err != nil || s.Gone != 1 || s.HasRefusals() || s.Downloaded != 1 || !strings.Contains(o.Log.(*bytes.Buffer).String(), "Title a") {
		t.Fatalf("summary=%+v err=%v log=%s", s, err, o.Log)
	}
	if log := o.Log.(*bytes.Buffer).String(); !strings.Contains(log, "1 no longer in the export") || !strings.Contains(log, "no longer in the export (deleted, taken down or replaced)") {
		t.Fatalf("log=%s", log)
	}
	if _, err := os.Stat(filepath.Join(o.Dir, "files", "a/source.part")); !os.IsNotExist(err) {
		t.Fatal("leftover part")
	}
}

func TestRunContinuesPastRefusedMetadata(t *testing.T) {
	f := newFakeLakeview(t)
	f.videos = []string{"a", "b"}
	f.videoStatus = map[string]int{"a": 403}
	o := options(f, t.TempDir())
	s, err := Run(t.Context(), o)
	if err != nil || len(s.Omissions) != 1 || s.Omissions[0].Key != "" || s.Omissions[0].VideoID != "a" || !s.HasRefusals() {
		t.Fatalf("summary=%+v err=%v", s, err)
	}
	readFile(t, filepath.Join(o.Dir, "metadata", "b.json"))
	log := o.Log.(*bytes.Buffer).String()
	if !strings.Contains(log, "Title a") || !strings.Contains(log, "403") {
		t.Fatal(log)
	}
}

func TestRunStopsOnFatalResponses(t *testing.T) {
	for _, test := range []struct {
		name           string
		storage, video int
		refresh        bool
	}{
		{"storage unauthorized", 401, 0, false},
		{"storage timeout", 408, 0, false},
		{"storage rate limited", 429, 0, false},
		{"storage unavailable", 503, 0, false},
		{"metadata unauthorized", 0, 401, false},
		{"failed refresh", 403, 0, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFakeLakeview(t)
			f.addObject("a", "a/source", "original")
			f.storageStatus = map[string]int{"a/source": test.storage}
			f.videoStatus = map[string]int{"a": test.video}
			if test.refresh {
				f.statuses = []string{"succeeded", "failed"}
			}
			if _, err := Run(t.Context(), options(f, t.TempDir())); err == nil {
				t.Fatal("expected fatal error")
			}
			switch test.storage {
			case 408, 429, 503:
				if f.storageGets != 4 {
					t.Fatalf("got %d storage requests, want 4", f.storageGets)
				}
			}
		})
	}
}

func TestRunLogsEarlierOmissionsOnFatalError(t *testing.T) {
	f := newFakeLakeview(t)
	f.addObject("a", "a/source", "original")
	f.addObject("b", "b/source", "rest")
	f.storageStatus = map[string]int{"a/source": 410, "b/source": 401}
	o := options(f, t.TempDir())
	o.Parallel = 1
	_, err := Run(t.Context(), o)
	log := o.Log.(*bytes.Buffer).String()
	if err == nil || !strings.Contains(log, "Title a") || !strings.Contains(log, "410") {
		t.Fatalf("err=%v log=%s", err, log)
	}
}

func TestRunReportsSkippedVideosAndKeepsThemInManifest(t *testing.T) {
	f := newFakeLakeview(t)
	o := options(f, t.TempDir())
	o.Tiers = []string{"assets", "renditions"}
	for _, reason := range []string{"video_archived", "no_edition", "video_deleted", "future_reason"} {
		f.addObject(reason, reason+"/source.mp4", "source")
		f.skipped = append(f.skipped, map[string]string{"video_id": reason, "title": "Title\n", "reason": reason})
	}
	summary, err := Run(context.Background(), o)
	if err != nil || len(summary.Omissions) != 0 || summary.Downloaded != 4 {
		t.Fatalf("summary=%+v err=%v", summary, err)
	}
	log := o.Log.(*bytes.Buffer).String()
	for _, message := range []string{"renditions not exported, the video is archived", "Lakeview has no processed files for it", "the video was deleted", "future_reason"} {
		if strings.Count(log, `"Title\n": `+message+"\n") != 1 {
			t.Errorf("missing %q in %q", message, log)
		}
	}
	var saved struct{ Skipped []map[string]string }
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(o.Dir, "export.json"))), &saved); err != nil || !reflect.DeepEqual(saved.Skipped, f.skipped) {
		t.Fatalf("saved=%v err=%v", saved, err)
	}
}

func TestRunKeepsRefusedFileInManifestAfterRefresh(t *testing.T) {
	f := newFakeLakeview(t)
	f.addObject("a", "a/720p.ts", "segment")
	f.expireOnce = true
	f.noURLOnRefresh = "a/720p.ts"
	f.skippedOnRefresh = []map[string]string{{"video_id": "a", "title": "Title a", "reason": "video_archived"}}
	o := options(f, t.TempDir())
	o.Tiers = []string{"renditions"}

	s, err := Run(t.Context(), o)
	if err != nil || s.Downloaded != 0 {
		t.Fatalf("summary=%+v err=%v", s, err)
	}
	var m lakeview.Manifest
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(o.Dir, "export.json"))), &m); err != nil {
		t.Fatal(err)
	}
	if m.Counts.Objects != 1 || len(m.Objects) != 1 || m.Objects[0].Key != "a/720p.ts" {
		t.Fatalf("manifest = %+v", m)
	}
}

func TestRunReportsVideoArchivedDuringRefresh(t *testing.T) {
	f := newFakeLakeview(t)
	f.addObject("a", "a/720p.ts", "segment")
	f.addObject("a", "a/source", "original")
	f.omitOnRefresh = "a/720p.ts"
	f.expireOnce = true
	f.addObject("b", "b/source", "other")
	f.skipped = []map[string]string{{"video_id": "b", "title": "Title b", "reason": "no_edition"}}
	f.skippedOnRefresh = append(f.skipped, map[string]string{"video_id": "a", "title": "Title a", "reason": "video_archived"})
	o := options(f, t.TempDir())
	o.Tiers = []string{"renditions"}
	s, err := Run(t.Context(), o)
	log := o.Log.(*bytes.Buffer).String()
	if err != nil || s.Gone != 0 || len(s.Omissions) != 0 || s.Downloaded != 2 || s.Skipped != 0 {
		t.Errorf("summary=%+v err=%v log=%s", s, err, log)
	}
	if strings.Count(log, `Video b "Title b":`) != 1 || strings.Count(log, `Video a "Title a": renditions not exported, the video is archived`) != 1 {
		t.Errorf("summary=%+v err=%v log=%s", s, err, log)
	}
	var saved struct{ Skipped []map[string]string }
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(o.Dir, "export.json"))), &saved); err != nil || !reflect.DeepEqual(saved.Skipped, f.skippedOnRefresh) {
		t.Fatalf("saved=%v err=%v", saved, err)
	}
}

func TestRunReportsMissingFileStillListedByLakeview(t *testing.T) {
	f := newFakeLakeview(t)
	const key = "a/source"
	f.addObject("a", key, "original")
	f.addObject("b", "b/source", "rest")
	f.storageStatus = map[string]int{key: 404}
	o := options(f, t.TempDir())
	savePart(t, o.Dir, key, "orig")

	s, err := Run(t.Context(), o)
	if err != nil || s.Downloaded != 1 || s.Gone != 0 || len(s.Omissions) != 1 || !s.HasRefusals() {
		t.Fatalf("summary=%+v err=%v", s, err)
	}
	item := s.Omissions[0]
	if !s.HasMissing() || !item.Missing || item.Key != key || item.Deleted || item.Reason != "storage has no file that Lakeview still lists (404)" {
		t.Fatalf("unexpected omission: %+v", item)
	}
	if f.polls != 2 || f.storageGetsByKey[key] != 2 {
		t.Fatalf("polls=%d storage gets=%v", f.polls, f.storageGetsByKey)
	}
	if got := readFile(t, filepath.Join(o.Dir, "files", key+".part")); got != "orig" {
		t.Fatalf("partial file = %q", got)
	}
	if sums := readFile(t, filepath.Join(o.Dir, "SHA256SUMS")); strings.Contains(sums, key) {
		t.Fatal(sums)
	}
	if log := o.Log.(*bytes.Buffer).String(); !strings.Contains(log, "Title a") || !strings.Contains(log, "404") {
		t.Fatal(log)
	}
}

func TestRunDropsListedObjectWithoutURL(t *testing.T) {
	f := newFakeLakeview(t)
	f.addObject("a", "a/source", "original")
	f.expireOnce = true
	f.noURLOnRefresh = "a/source"
	o := options(f, t.TempDir())

	s, err := Run(t.Context(), o)
	if err != nil || s.Gone != 1 {
		t.Fatalf("summary=%+v err=%v", s, err)
	}
	var m lakeview.Manifest
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(o.Dir, "export.json"))), &m); err != nil {
		t.Fatal(err)
	}
	if m.Counts.Objects != 0 || len(m.Objects) != 0 {
		t.Fatalf("manifest = %+v", m)
	}
}

func TestRunRecordsReplacementBeforeStopping(t *testing.T) {
	f := newFakeLakeview(t)
	f.addObject("a", "a/old", "original")
	f.addObject("b", "b/source", "other")
	f.addObject("a", "a/new", "trimmed")
	f.omitOnRefresh = "a/old"
	f.addOnRefresh = "a/new"
	f.storageStatus = map[string]int{"a/old": 404, "b/source": 401}
	o := options(f, t.TempDir())
	o.Parallel = 1

	if _, err := Run(t.Context(), o); err == nil {
		t.Fatal("expected storage error")
	}
	var m lakeview.Manifest
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(o.Dir, "export.json"))), &m); err != nil {
		t.Fatal(err)
	}
	if m.Counts.Objects != 2 || len(m.Objects) != 2 || m.Objects[1].Key != "a/new" {
		t.Fatalf("manifest = %+v", m)
	}
}

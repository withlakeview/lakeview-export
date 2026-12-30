package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVersionCommandPrintsTheBuildVersion(t *testing.T) {
	old := version
	version = "v1.2.3"
	t.Cleanup(func() { version = old })
	var out bytes.Buffer

	code := run([]string{"version"}, &out, &out)

	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if got := out.String(); got != "lakeview-export v1.2.3\n" {
		t.Fatalf("output = %q", got)
	}
}

func TestHelpGoesToStdoutAndSucceeds(t *testing.T) {
	var out, errOut bytes.Buffer

	code := run([]string{"--help"}, &out, &errOut)

	if code != 0 || out.Len() == 0 || errOut.Len() != 0 {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, out.String(), errOut.String())
	}
}

func TestDownloadNeedsAToken(t *testing.T) {
	t.Setenv("LAKEVIEW_TOKEN", "")
	var out, errOut bytes.Buffer

	code := run([]string{"download", "--to", t.TempDir()}, &out, &errOut)

	if code != 2 || !strings.Contains(errOut.String(), "LAKEVIEW_TOKEN") {
		t.Fatalf("code=%d stderr=%q", code, errOut.String())
	}
}

func TestVerifyFailsOnAChangedFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "files"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "files", "a.mp4"), []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(strings.Repeat("0", 64)+"  files/a.mp4\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer

	code := run([]string{"verify", dir}, &out, &errOut)

	if code != 1 || !strings.Contains(out.String(), "files/a.mp4: checksum differs") {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, out.String(), errOut.String())
	}
}

func TestDownloadRefusesAFolderWithoutTo(t *testing.T) {
	t.Setenv("LAKEVIEW_TOKEN", "tok")
	var out, errOut bytes.Buffer

	code := run([]string{"download", t.TempDir()}, &out, &errOut)

	if code != 2 || !strings.Contains(errOut.String(), "--to") {
		t.Fatalf("code=%d stderr=%q", code, errOut.String())
	}
}

func TestDownloadReportsOmissions(t *testing.T) {
	t.Setenv("LAKEVIEW_TOKEN", "token")
	for _, test := range []struct {
		name         string
		status, code int
		message      string
	}{
		{"refused", 403, 1, "The rest was downloaded. Run the same command again to retry."},
		{"deleted", 404, 0, "deleted"},
		{"unauthorized", 401, 1, "Run the same command again to resume"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/exports" {
					io.WriteString(w, `{"data":{"id":"exp","attributes":{"status":"succeeded","manifest":{"videos":[{"id":"a","title":"My video"}]}}}}`)
					return
				}
				w.WriteHeader(test.status)
			}))
			defer server.Close()
			t.Setenv("LAKEVIEW_URL", server.URL)
			var log bytes.Buffer
			code := run([]string{"download", "--to", t.TempDir()}, io.Discard, &log)
			if code != test.code || !strings.Contains(log.String(), test.message) || (test.status != 401 && strings.Count(log.String(), "My video") != 1) {
				t.Fatalf("code=%d log=%s", code, &log)
			}
		})
	}
}

func TestDownloadReportsMissingFile(t *testing.T) {
	t.Setenv("LAKEVIEW_TOKEN", "token")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/exports", "/v1/exports/exp":
			fmt.Fprintf(w, `{"data":{"id":"exp","attributes":{"status":"succeeded","manifest":{
				"videos":[{"id":"a","title":"My video"}],
				"objects":[{"video_id":"a","key":"a/source","url":"http://%s/storage"}]
			}}}}`, r.Host)
		case "/v1/videos/a":
			io.WriteString(w, `{"data":{"id":"a"}}`)
		case "/storage":
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	t.Setenv("LAKEVIEW_URL", server.URL)
	var log bytes.Buffer
	code := run([]string{"download", "--to", t.TempDir()}, io.Discard, &log)
	if code != 1 || !strings.Contains(log.String(), "--new") || strings.Contains(log.String(), "rest was downloaded") {
		t.Fatalf("code=%d log=%s", code, &log)
	}
}

func TestDownloadContinuesAfterAChecksumMismatch(t *testing.T) {
	t.Setenv("LAKEVIEW_TOKEN", "token")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/exports":
			fmt.Fprintf(w, `{"data":{"id":"exp","attributes":{"status":"succeeded","manifest":{
				"videos":[{"id":"a","title":"My video"}],
				"objects":[{"video_id":"a","key":"a/bad","url":"http://%s/bad"},
				           {"video_id":"a","key":"a/good","url":"http://%s/good"}]
			}}}}`, r.Host, r.Host)
		case "/v1/videos/a":
			io.WriteString(w, `{"data":{"id":"a"}}`)
		case "/bad":
			w.Header().Set("ETag", strings.Repeat("0", 32))
			io.WriteString(w, "bad")
		case "/good":
			io.WriteString(w, "good")
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	t.Setenv("LAKEVIEW_URL", server.URL)
	dir := t.TempDir()
	var log bytes.Buffer
	code := run([]string{"download", "--parallel", "1", "--to", dir}, io.Discard, &log)
	sums, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS"))
	if code != 1 || err != nil || !strings.Contains(string(sums), "files/a/good") || strings.Contains(string(sums), "files/a/bad") {
		t.Fatalf("code=%d sums=%q err=%v log=%s", code, sums, err, &log)
	}
	if !strings.Contains(log.String(), "checksum") || !strings.Contains(log.String(), "Run the same command again") || strings.Contains(log.String(), "--new") {
		t.Fatalf("log=%s", &log)
	}
}

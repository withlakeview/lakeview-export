package lakeview

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestClientWaitsOutTheRateLimit(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"data":{"type":"exports","id":"exp_1","attributes":{"type":"export","status":"running","error":null,"poll_after_seconds":3,"manifest":null}}}`))
	}))
	defer srv.Close()
	var waited []time.Duration
	c := New(srv.URL, "tok")
	c.Sleep = func(_ context.Context, d time.Duration) error { waited = append(waited, d); return nil }

	exp, err := c.GetExport(context.Background(), "exp_1")

	if err != nil || exp.Status != "running" || exp.PollAfter != 3*time.Second {
		t.Fatalf("export = %+v, err = %v", exp, err)
	}
	if len(waited) != 1 || waited[0] != 7*time.Second {
		t.Fatalf("waited = %v", waited)
	}
}

func TestClientReportsTheAPIErrorDetail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errors":[{"status":"403","title":"Forbidden","detail":"This token lacks the operations:read ability."}]}`))
	}))
	defer srv.Close()

	_, err := New(srv.URL, "tok").GetExport(context.Background(), "exp_1")

	if err == nil || !strings.Contains(err.Error(), "operations:read") || !IsStatus(err, http.StatusForbidden) {
		t.Fatalf("err = %v", err)
	}
}

func TestClientRetriesAServerError(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"data":{"type":"exports","id":"exp_1","attributes":{"type":"export","status":"running","error":null,"poll_after_seconds":3,"manifest":null}}}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "tok")
	c.Sleep = func(context.Context, time.Duration) error { return nil }

	exp, err := c.GetExport(context.Background(), "exp_1")

	if err != nil || exp.Status != "running" || calls != 2 {
		t.Fatalf("export = %+v, err = %v, calls = %d", exp, err, calls)
	}
}

// The answers below have the shape of the API's own examples: one JSON:API resource, with the
// wait and the file list among its attributes.
func TestClientReadsTheFileListOfASucceededExport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"type":"exports","id":"exp_1","attributes":{
			"team_id":"1","created_by":{"type":"api_key","id":"1"},
			"type":"export","status":"succeeded","rollup":{"videos":1,"objects":1},"error":null,
			"poll_after_seconds":null,
			"manifest":{
				"export":{"scope":"library","tiers":["renditions","assets"],"expires_in_seconds":3600},
				"counts":{"videos":1,"objects":1},
				"videos":[{"id":"01jh8z3v4w5x6y7z8a9b0c1d2e","title":"Onboarding walkthrough","description":"How to invite your team."}],
				"objects":[{"video_id":"01jh8z3v4w5x6y7z8a9b0c1d2e","kind":"source","type":null,"language":null,
					"key":"videos/01jh8z3v4w5x6y7z8a9b0c1d2e/source.mp4",
					"url":"https://storage.example.com/videos/01jh8z3v4w5x6y7z8a9b0c1d2e/source.mp4?X-Amz-Signature=abc"}]
			}}}}`))
	}))
	defer srv.Close()

	exp, err := New(srv.URL, "tok").GetExport(context.Background(), "exp_1")

	if err != nil || exp.Status != "succeeded" || exp.PollAfter != 0 || exp.Manifest == nil {
		t.Fatalf("export = %+v, err = %v", exp, err)
	}
	m := exp.Manifest
	if m.Export.Scope != "library" || len(m.Export.Tiers) != 2 || m.Export.ExpiresInSeconds != 3600 || m.Counts.Videos != 1 || m.Counts.Objects != 1 {
		t.Fatalf("manifest = %+v", m)
	}
	if len(m.Videos) != 1 || m.Videos[0].Title != "Onboarding walkthrough" || m.Videos[0].Description == nil {
		t.Fatalf("videos = %+v", m.Videos)
	}
	if len(m.Objects) != 1 || m.Objects[0].Key != "videos/01jh8z3v4w5x6y7z8a9b0c1d2e/source.mp4" || m.Objects[0].Kind != "source" || !strings.HasPrefix(m.Objects[0].URL, "https://storage.example.com/") {
		t.Fatalf("objects = %+v", m.Objects)
	}
}

func TestClientReadsWhyAnExportFailed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"type":"exports","id":"exp_1","attributes":{"type":"export","status":"failed","rollup":{"videos":0,"objects":0},"error":{"class":"rejected","reason":"too_many_objects"},"poll_after_seconds":null,"manifest":null}}}`))
	}))
	defer srv.Close()

	exp, err := New(srv.URL, "tok").GetExport(context.Background(), "exp_1")

	if err != nil || exp.Status != "failed" || exp.FailReason != "too_many_objects" || exp.Manifest != nil {
		t.Fatalf("export = %+v, err = %v", exp, err)
	}
}

func TestCreateExportRetriesOnlyAnInFlightConflict(t *testing.T) {
	var keys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		w.WriteHeader(http.StatusConflict)
		if len(keys) == 1 {
			w.Write([]byte(`{"errors":[{"code":"idempotency_conflict_in_flight"}]}`))
			return
		}
		w.Write([]byte(`{"errors":[{"code":"other","detail":"Conflict"},{"code":"idempotency_conflict_in_flight"}]}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "tok")
	var waited []time.Duration
	c.Sleep = func(_ context.Context, d time.Duration) error { waited = append(waited, d); return nil }

	_, err := c.CreateExport(t.Context(), nil)
	if !IsStatus(err, 409) || !strings.Contains(err.Error(), "Conflict") || len(keys) != 2 || keys[0] == "" || keys[0] != keys[1] || len(waited) != 1 || waited[0] != 2*time.Second {
		t.Fatalf("keys=%v waited=%v err=%v", keys, waited, err)
	}
}

func TestCreateExportSucceedsAfterInFlightConflict(t *testing.T) {
	var keys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/exports" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		if len(keys) == 1 {
			w.WriteHeader(http.StatusConflict)
			w.Write([]byte(`{"errors":[{"code":"idempotency_conflict_in_flight"}]}`))
			return
		}
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"data":{"type":"exports","id":"exp_1","attributes":{"status":"queued"}}}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "tok")
	c.Sleep = func(context.Context, time.Duration) error { return nil }

	exp, err := c.CreateExport(t.Context(), nil)
	if err != nil || exp.ID != "exp_1" || exp.Status != "queued" || len(keys) != 2 || keys[0] == "" || keys[0] != keys[1] {
		t.Fatalf("export=%+v keys=%v err=%v", exp, keys, err)
	}
}

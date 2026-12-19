package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iQonAi/agent-task/internal/store"
)

// newTestServer returns an api.Server backed by a fresh temp-dir database.
func newTestServer(t *testing.T) *Server {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return NewServer(s, nil)
}

// get issues an in-memory request againstg the route -- no socket, no port.
func get(t *testing.T, srv *Server, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestHealthz(t *testing.T) {
	rec := get(t, newTestServer(t), "/v1/healthz")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
}

func TestReposEndpoint(t *testing.T) {
	srv := newTestServer(t)
	if err := srv.store.UpsertRepo(store.Repo{
		Name: "agent-task", Owner: "iQonAi", Repo: "agent-task",
		DefaultBranch: "main", TokenRef: "gh-token-agent-task",
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	rec := get(t, srv, "/v1/repos")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var repos []store.Repo
	if err := json.Unmarshal(rec.Body.Bytes(), &repos); err != nil {
		t.Fatalf("decode: %v (body %s)", err, rec.Body)
	}
	if len(repos) != 1 || repos[0].Name != "agent-task" {
		t.Fatalf("got %+v, want one repo named agent-task", repos)
	}
	if repos[0].TokenRef != "gh-token-agent-task" {
		t.Errorf("token_ref = %q", repos[0].TokenRef)
	}
}

func TestTasksEmptyIsArray(t *testing.T) {
	rec := get(t, newTestServer(t), "/v1/tasks")
	if got := rec.Body.String(); got != "[]\n" {
		t.Errorf("body = %q, want %q", got, "[]\n")
	}
}

func TestMethodNotAllowed(t *testing.T) {
	srv := newTestServer(t)
	req := httptest.NewRequest(http.MethodPost, "/v1/repos", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", rec.Code)
	}
	assertErrorBody(t, rec, "method_not_allowed")
}

func TestUnknownPathIsJSON404(t *testing.T) {
	rec := get(t, newTestServer(t), "/v1/nope")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	assertErrorBody(t, rec, "not_found")
}

// assertErrorBody fails t unless rec holds a JSON ErrorBody with wantCode
// and a message.
func assertErrorBody(t *testing.T, rec *httptest.ResponseRecorder, wantCode string) {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	var body ErrorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v (body %q)", err, rec.Body)
	}
	if body.Error.Code != wantCode || body.Error.Message == "" {
		t.Fatalf("error = %+v, want code %q and a message", body.Error, wantCode)
	}
}

func TestErrorBodyShape(t *testing.T) {
	rec := get(t, newTestServer(t), "/v1/tasks/nope")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	var body ErrorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v (body %s)", err, rec.Body)
	}
	if body.Error.Code != "not_found" || body.Error.Message == "" {
		t.Fatalf("error = %+v, want code not_found and a message", body.Error)
	}
}

// errSubmitter fails every Submit with err.
type errSubmitter struct{ err error }

func (f errSubmitter) Submit(SubmitRequest) (string, error) { return "", f.err }

func (f errSubmitter) Cancel(string) error { return nil }

func TestSubmitErrorStatus(t *testing.T) {
	cases := []struct {
		name      string
		err       error
		wantCode  int
		wantField string
	}{
		{name: "validation is 400", err: &ValidationError{Field: "repo", Message: "unknown repo"}, wantCode: http.StatusBadRequest, wantField: "repo"},
		{name: "unavailable is 503", err: &UnavailableError{Err: errors.New("task queue full")}, wantCode: http.StatusServiceUnavailable},
		{name: "anything else is 500", err: errors.New("disk full"), wantCode: http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(newTestServer(t).store, errSubmitter{err: tc.err})
			req := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(`{"repo":"x","agent":"mock","task":"t"}`))
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantCode)
			}
			var body ErrorBody
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode: %v (body %s)", err, rec.Body)
			}
			if body.Error.Field != tc.wantField || body.Error.Message != tc.err.Error() {
				t.Fatalf("error = %+v, want field %q and message %q", body.Error, tc.wantField, tc.err.Error())
			}
		})
	}
}

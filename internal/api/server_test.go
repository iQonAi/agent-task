package api

import (
	"encoding/json"
	"errors"
	"fmt"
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
	return NewServer(s, nil, nil)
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

// errSubmitter fails every Submit and Cancel with err.
type errSubmitter struct{ err error }

func (f errSubmitter) Submit(SubmitRequest) (store.Task, error) { return store.Task{}, f.err }

func (f errSubmitter) Cancel(string) (store.Task, error) { return store.Task{}, f.err }

func TestSubmitterErrorStatus(t *testing.T) {
	cases := []struct {
		name      string
		err       error
		wantCode  int
		wantField string
	}{
		{name: "validation is 400", err: &ValidationError{Field: "repo", Message: "unknown repo"}, wantCode: http.StatusBadRequest, wantField: "repo"},
		{name: "unknown task is 404", err: fmt.Errorf("%w: %q", store.ErrTaskNotFound, "t9"), wantCode: http.StatusNotFound},
		{name: "conflict is 409", err: &ConflictError{Message: "task already ended"}, wantCode: http.StatusConflict},
		{name: "anything else is 500", err: errors.New("disk full"), wantCode: http.StatusInternalServerError},
	}
	for _, tc := range cases {
		for _, call := range []struct{ method, path, body string }{
			{http.MethodPost, "/v1/tasks", `{"repo":"x","agent":"mock","task":"t"}`},
			{http.MethodPost, "/v1/tasks/t9/cancel", ""},
		} {
			t.Run(tc.name+" "+call.path, func(t *testing.T) {
				srv := NewServer(newTestServer(t).store, errSubmitter{err: tc.err}, nil)
				req := httptest.NewRequest(call.method, call.path, strings.NewReader(call.body))
				rec := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rec, req)
				if rec.Code != tc.wantCode {
					t.Fatalf("status = %d, want %d", rec.Code, tc.wantCode)
				}
				var body ErrorBody
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatalf("decode: %v (body %s)", err, rec.Body)
				}
				if body.Error.Code != CodeForStatus(tc.wantCode) || body.Error.Field != tc.wantField || body.Error.Message != tc.err.Error() {
					t.Fatalf("error = %+v, want code %q, field %q and message %q", body.Error, CodeForStatus(tc.wantCode), tc.wantField, tc.err.Error())
				}
			})
		}
	}
}

// okSubmitter saves nothing and hands back task.
type okSubmitter struct{ task store.Task }

func (f okSubmitter) Submit(SubmitRequest) (store.Task, error) { return f.task, nil }

func (f okSubmitter) Cancel(string) (store.Task, error) { return f.task, nil }

// TestSubmitAndCancelReturnTheTask covers POST /v1/tasks, which answers 201
// with the task, and the cancel route, which answers 200 with the task.
func TestSubmitAndCancelReturnTheTask(t *testing.T) {
	srv := NewServer(newTestServer(t).store, okSubmitter{task: store.Task{ID: "t9", State: store.StateQueued}}, nil)
	for _, tc := range []struct {
		path, body string
		wantCode   int
	}{
		{"/v1/tasks", `{"repo":"x","agent":"mock","task":"t"}`, http.StatusCreated},
		{"/v1/tasks/t9/cancel", "", http.StatusOK},
	} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body)))
		var task store.Task
		if err := json.Unmarshal(rec.Body.Bytes(), &task); err != nil {
			t.Fatalf("%s: decode: %v (body %s)", tc.path, err, rec.Body)
		}
		if rec.Code != tc.wantCode || task.ID != "t9" || task.State != store.StateQueued {
			t.Fatalf("%s: status %d, task %+v, want %d and task t9 queued", tc.path, rec.Code, task, tc.wantCode)
		}
	}
}

// TestTaskAndEventsRoutes covers GET /v1/tasks/{id}, which returns the task
// alone, and GET /v1/tasks/{id}/events, which returns its events. Both
// answer 404 for an unknown task.
func TestTaskAndEventsRoutes(t *testing.T) {
	srv := newTestServer(t)
	if err := srv.store.UpsertRepo(store.Repo{Name: "r", Owner: "o", Repo: "r", DefaultBranch: "main"}); err != nil {
		t.Fatalf("seed repo: %v", err)
	}
	repos, _ := srv.store.ListRepos()
	if err := srv.store.CreateTask(store.NewTask{ID: "t1", RepoID: repos[0].ID, Source: "task"}); err != nil {
		t.Fatalf("seed task: %v", err)
	}
	if err := srv.store.UpdateTaskState("t1", store.StateFailed, "task queue full"); err != nil {
		t.Fatalf("fail task: %v", err)
	}
	if err := srv.store.InsertEvent("t1", store.EventState, "queued->failed: task queue full"); err != nil {
		t.Fatalf("seed event: %v", err)
	}

	rec := get(t, srv, "/v1/tasks/t1")
	var task store.Task
	if err := json.Unmarshal(rec.Body.Bytes(), &task); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("task: status %d, decode err %v (body %s)", rec.Code, err, rec.Body)
	}
	if task.ID != "t1" || task.State != store.StateFailed || task.FailureReason != "task queue full" {
		t.Fatalf("task = %+v, want t1 failed with its reason", task)
	}

	rec = get(t, srv, "/v1/tasks/t1/events")
	var events []store.Event
	if err := json.Unmarshal(rec.Body.Bytes(), &events); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("events: status %d, decode err %v (body %s)", rec.Code, err, rec.Body)
	}
	if len(events) != 1 || events[0].Message != "queued->failed: task queue full" {
		t.Fatalf("events = %+v, want the one seeded event", events)
	}

	for _, path := range []string{"/v1/tasks/nope", "/v1/tasks/nope/events"} {
		rec := get(t, srv, path)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s: status = %d, want 404", path, rec.Code)
		}
		assertErrorBody(t, rec, "not_found")
	}
}

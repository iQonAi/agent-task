package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/iQonAi/agent-task/internal/store"
)

var (
	errNoSubmitter  = errors.New("task submission is not available on this server")
	errTaskNotFound = errors.New("task not found")
)

// SubmitRequest is the body of POST /v1/tasks.
type SubmitRequest struct {
	Repo  string `json:"repo"`
	Agent string `json:"agent"`
	Task  string `json:"task,omitempty"`
	Issue int    `json:"issue,omitempty"`
}

// ValidationError is an error caused by the request itself. The server
// answers it with 400 and code bad_input; Field names the field at fault.
type ValidationError struct {
	Field   string
	Message string
}

func (e *ValidationError) Error() string { return e.Message }

// UnavailableError is a Submit error caused by the daemon being unable to
// take work right now, such as a full queue. The server answers it with 503.
type UnavailableError struct {
	Err error
}

func (e *UnavailableError) Error() string { return e.Err.Error() }

func (e *UnavailableError) Unwrap() error { return e.Err }

// Submitter enqueues and cancels tasks. Implemented by the daemon; nil for the
// read-only server (M0/M1 tests).
type Submitter interface {
	Submit(SubmitRequest) (taskID string, err error)
	Cancel(taskID string) error
}

// Server holds what the handlers need.
type Server struct {
	store *store.Store
	sub   Submitter
}

func NewServer(s *store.Store, sub Submitter) *Server {
	return &Server{store: s, sub: sub}
}

// Handler builds the route table. http.ServeMux is the stdlib router; modern Go
// lets the method be part of the pattern, so a POST /v1/repos 405s for free.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/healthz", s.handleHealthz)
	mux.HandleFunc("GET /v1/repos", s.handleRepos)
	mux.HandleFunc("GET /v1/tasks", s.handleTasks)
	mux.HandleFunc("GET /v1/tasks/{id}", s.handleTaskStatus)
	mux.HandleFunc("POST /v1/tasks", s.handleSubmit)
	mux.HandleFunc("POST /v1/tasks/{id}/cancel", s.handleCancel)
	return jsonRouteErrors(mux)
}

// jsonRouteErrors wraps mux so the answers it makes on its own, 404 for an
// unknown path and 405 for a wrong method, come back as an ErrorBody (codes
// not_found and method_not_allowed) instead of plain text. Matched routes
// pass through unchanged.
func jsonRouteErrors(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pattern := mux.Handler(r); pattern != "" {
			mux.ServeHTTP(w, r)
			return
		}
		rec := &statusRecorder{header: http.Header{}, status: http.StatusNotFound}
		mux.ServeHTTP(rec, r)
		if allow := rec.header.Get("Allow"); allow != "" {
			w.Header().Set("Allow", allow)
		}
		writeError(w, rec.status, fmt.Errorf("%s %s: %s", r.Method, r.URL.Path, http.StatusText(rec.status)))
	})
}

// statusRecorder is a ResponseWriter that keeps the status and headers a
// handler sets and drops its body.
type statusRecorder struct {
	header http.Header
	status int
}

func (s *statusRecorder) Header() http.Header { return s.header }

func (s *statusRecorder) Write(b []byte) (int, error) { return len(b), nil }

func (s *statusRecorder) WriteHeader(status int) { s.status = status }

func (s *Server) handleSubmit(w http.ResponseWriter, r *http.Request) {
	if s.sub == nil {
		writeError(w, http.StatusServiceUnavailable, errNoSubmitter)
		return
	}
	var sr SubmitRequest
	if err := json.NewDecoder(r.Body).Decode(&sr); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	id, err := s.sub.Submit(sr)
	if err != nil {
		writeError(w, submitStatus(err), err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"task_id": id})
}

// submitStatus returns the HTTP status for a Submit error: 400 for a
// ValidationError, 503 for an UnavailableError, and 500 for anything else.
func submitStatus(err error) int {
	var invalid *ValidationError
	var unavailable *UnavailableError
	switch {
	case errors.As(err, &invalid):
		return http.StatusBadRequest
	case errors.As(err, &unavailable):
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	if s.sub == nil {
		writeError(w, http.StatusServiceUnavailable, errNoSubmitter)
		return
	}
	if err := s.sub.Cancel(r.PathValue("id")); err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "cancelling"})
}

// handleTaskStatus returns a task plus its audit events.
func (s *Server) handleTaskStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	tasks, err := s.store.ListTasks()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	var found *store.Task
	for i := range tasks {
		if tasks[i].ID == id {
			found = &tasks[i]
			break
		}
	}
	if found == nil {
		writeError(w, http.StatusNotFound, errTaskNotFound)
		return
	}
	events, err := s.store.ListEvents(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if events == nil {
		events = []store.Event{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"task": found, "events": events})
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleRepos(w http.ResponseWriter, r *http.Request) {
	repos, err := s.store.ListRepos()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	if repos == nil {
		repos = []store.Repo{}
	}
	writeJSON(w, http.StatusOK, repos)
}

func (s *Server) handleTasks(w http.ResponseWriter, r *http.Request) {
	tasks, err := s.store.ListTasks()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}

	if tasks == nil {
		tasks = []store.Task{}
	}
	writeJSON(w, http.StatusOK, tasks)
}

// writeJSON sets the header, status, and body - in that order, which matters:
// after WriteHeader the headers are already on the wire.
func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("encode response", "error", err)
	}
}

// ErrorBody is the JSON body the daemon sends with every error status.
type ErrorBody struct {
	Error ErrorDetail `json:"error"`
}

// ErrorDetail says what went wrong. Code is a stable name a program can
// match on, Message is for people, and Field, when set, names the request
// field at fault.
type ErrorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Field   string `json:"field,omitempty"`
}

// CodeForStatus returns the error code the daemon uses for an HTTP status.
func CodeForStatus(status int) string {
	switch {
	case status == http.StatusNotFound:
		return "not_found"
	case status == http.StatusMethodNotAllowed:
		return "method_not_allowed"
	case status == http.StatusServiceUnavailable:
		return "unavailable"
	case status >= 500:
		return "internal"
	default:
		return "bad_input"
	}
}

// writeError logs err and sends it as an ErrorBody with the given status.
// A ValidationError also fills in the body's field.
func writeError(w http.ResponseWriter, status int, err error) {
	slog.Error("request failed", "error", err)
	detail := ErrorDetail{Code: CodeForStatus(status), Message: err.Error()}
	var invalid *ValidationError
	if errors.As(err, &invalid) {
		detail.Field = invalid.Field
	}
	writeJSON(w, status, ErrorBody{Error: detail})
}

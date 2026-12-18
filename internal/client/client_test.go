package client

import (
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"testing"
)

// fakeDaemon serves handler on a temp Unix socket and returns its path.
func fakeDaemon(t *testing.T, handler http.Handler) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "fake.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{Handler: handler}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return sock
}

func TestReposDecodes(t *testing.T) {
	sock := fakeDaemon(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/repos" {
			t.Errorf("path = %q, want /v1/repos", r.URL.Path)
		}
		w.Write([]byte(`[{"name":"agent-task","owner":"iQonAi","repo":"agent-task","default_branch":"main"}]`))
	}))

	repos, err := New(sock).Repos()
	if err != nil {
		t.Fatalf("repos: %v", err)
	}
	if len(repos) != 1 || repos[0].Owner != "iQonAi" {
		t.Fatalf("got %+v", repos)
	}
}

func TestErrorStatusIsReported(t *testing.T) {
	sock := fakeDaemon(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))

	_, err := New(sock).Tasks()
	var de *Error
	if !errors.As(err, &de) {
		t.Fatalf("err = %v, want a *client.Error", err)
	}
	if de.Status != http.StatusInternalServerError || de.Code != "internal" || de.Message != "boom" {
		t.Fatalf("got %+v, want status 500, code internal, message boom", de)
	}
}

func TestJSONErrorBodyIsDecoded(t *testing.T) {
	sock := fakeDaemon(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":{"code":"bad_request","message":"repo is not registered","field":"repo"}}`))
	}))

	_, err := New(sock).Submit("nope", "mock", "x", 0)
	var de *Error
	if !errors.As(err, &de) {
		t.Fatalf("err = %v, want a *client.Error", err)
	}
	want := Error{Status: 400, Code: "bad_request", Message: "repo is not registered", Field: "repo"}
	if *de != want {
		t.Fatalf("got %+v, want %+v", *de, want)
	}
}

func TestNoDaemonIsAnError(t *testing.T) {
	_, err := New(filepath.Join(t.TempDir(), "nope.sock")).Repos()
	var ue *UnreachableError
	if !errors.As(err, &ue) {
		t.Fatalf("err = %v, want a *client.UnreachableError", err)
	}
}

func TestLegacyStringErrorBodyIsDecoded(t *testing.T) {
	sock := fakeDaemon(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"unknown repo \"nope\""}`))
	}))

	_, err := New(sock).Submit("nope", "mock", "x", 0)
	var de *Error
	if !errors.As(err, &de) {
		t.Fatalf("err = %v, want a *client.Error", err)
	}
	if de.Code != "bad_request" || de.Message != `unknown repo "nope"` {
		t.Fatalf("got %+v, want code bad_request and the legacy message", de)
	}
}

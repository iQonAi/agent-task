package client

import (
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/iQonAi/agent-task/internal/api"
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
	if de.Status != http.StatusInternalServerError || de.Code != "internal" || de.Message != "500 Internal Server Error" {
		t.Fatalf("got %+v, want status 500, code internal, and the status as the message", de)
	}
}

func TestJSONErrorBodyIsDecoded(t *testing.T) {
	sock := fakeDaemon(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":{"code":"bad_input","message":"repo is not registered","field":"repo"}}`))
	}))

	_, err := New(sock).Submit("nope", "mock", "x", 0)
	var de *Error
	if !errors.As(err, &de) {
		t.Fatalf("err = %v, want a *client.Error", err)
	}
	want := Error{Status: 400, ErrorDetail: api.ErrorDetail{Code: "bad_input", Message: "repo is not registered", Field: "repo"}}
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

// TestDaemonUpButBrokenIsNotUnreachable covers a socket that accepts the
// connection and then fails: closing it at once, or never answering. Only a
// failed connect means the daemon is down, so these errors must not be
// *UnreachableError, while a missing socket still is.
func TestDaemonUpButBrokenIsNotUnreachable(t *testing.T) {
	cases := []struct {
		name   string
		handle func(net.Conn)
	}{
		{"closes the connection", func(c net.Conn) { c.Close() }},
		{"never answers", func(c net.Conn) { io.Copy(io.Discard, c); c.Close() }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sock := filepath.Join(t.TempDir(), "hung.sock")
			ln, err := net.Listen("unix", sock)
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			t.Cleanup(func() { ln.Close() })
			go func() {
				for {
					conn, err := ln.Accept()
					if err != nil {
						return
					}
					tc.handle(conn)
				}
			}()

			c := New(sock)
			c.http.Timeout = 200 * time.Millisecond
			_, err = c.Repos()
			var ue *UnreachableError
			if err == nil || errors.As(err, &ue) {
				t.Fatalf("err = %v, want a plain error that is not *client.UnreachableError", err)
			}
		})
	}

	_, err := New(filepath.Join(t.TempDir(), "missing.sock")).Repos()
	var ue *UnreachableError
	if !errors.As(err, &ue) {
		t.Fatalf("missing socket: err = %v, want a *client.UnreachableError", err)
	}
}

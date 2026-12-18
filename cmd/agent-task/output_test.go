package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iQonAi/agent-task/internal/api"
	"github.com/iQonAi/agent-task/internal/controller"
	"github.com/iQonAi/agent-task/internal/store"
)

// serveSocket serves handler on a temp Unix socket and returns its path.
func serveSocket(t *testing.T, handler http.Handler) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{Handler: handler}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return sock
}

// fakeSubmitter accepts every submit as task t1 and cancels only t1.
type fakeSubmitter struct{}

func (fakeSubmitter) Submit(api.SubmitRequest) (string, error) { return "t1", nil }

func (fakeSubmitter) Cancel(id string) error {
	if id != "t1" {
		return errors.New("task not found")
	}
	return nil
}

// testDaemon runs the real api.Server on a temp socket, backed by a store
// that holds one repo (agent-task) and one task (t1), and returns the socket.
func testDaemon(t *testing.T) string {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.UpsertRepo(store.Repo{Name: "agent-task", Owner: "iQonAi", Repo: "agent-task", DefaultBranch: "main"}); err != nil {
		t.Fatalf("seed repo: %v", err)
	}
	repos, err := st.ListRepos()
	if err != nil {
		t.Fatalf("list repos: %v", err)
	}
	if err := st.CreateTask(store.NewTask{ID: "t1", RepoID: repos[0].ID, Source: "manual", Agent: "mock"}); err != nil {
		t.Fatalf("seed task: %v", err)
	}
	if err := st.InsertEvent("t1", "created", "task created"); err != nil {
		t.Fatalf("seed event: %v", err)
	}
	return serveSocket(t, api.NewServer(st, fakeSubmitter{}).Handler())
}

// runCLI runs the CLI with args and returns its exit code, stdout, and stderr.
func runCLI(args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := run(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// TestExitCodes covers one case per exit code: 0 worked, 2 bad input (local
// or a daemon 4xx), 3 daemon not reachable, 5 daemon 5xx. A failing call
// prints an api.ErrorBody on stderr.
func TestExitCodes(t *testing.T) {
	sock := testDaemon(t)
	broken := serveSocket(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"error":{"code":"internal","message":"database is locked"}}`))
	}))
	missing := filepath.Join(t.TempDir(), "missing.sock")

	cases := []struct {
		name      string
		args      []string
		wantCode  int
		wantError string
		wantField string
	}{
		{name: "0 worked", args: []string{"ls", "--socket", sock}, wantCode: exitOK},
		{name: "0 for -h", args: []string{"ls", "-h"}, wantCode: exitOK},
		{name: "2 missing flag", args: []string{"submit", "--socket", sock}, wantCode: exitBadInput, wantError: "bad_input", wantField: "repo"},
		{name: "2 unknown flag", args: []string{"ls", "--nope"}, wantCode: exitBadInput, wantError: "bad_input"},
		{name: "2 unknown command", args: []string{"frobnicate"}, wantCode: exitBadInput, wantError: "bad_input"},
		{name: "2 daemon 4xx", args: []string{"status", "--socket", sock, "nope"}, wantCode: exitBadInput, wantError: "not_found"},
		{name: "3 daemon unreachable", args: []string{"ls", "--socket", missing}, wantCode: exitUnreachable, wantError: "daemon_unreachable"},
		{name: "5 daemon 5xx", args: []string{"ls", "--socket", broken}, wantCode: exitInternal, wantError: "internal"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, _, stderr := runCLI(tc.args...)
			if code != tc.wantCode {
				t.Fatalf("exit code = %d, want %d (stderr %q)", code, tc.wantCode, stderr)
			}
			if tc.wantError == "" {
				return
			}
			var body api.ErrorBody
			if err := json.Unmarshal([]byte(stderr), &body); err != nil {
				t.Fatalf("stderr is not a JSON error body: %v (%q)", err, stderr)
			}
			if body.Error.Code != tc.wantError || body.Error.Message == "" {
				t.Fatalf("error = %+v, want code %q and a message", body.Error, tc.wantError)
			}
			if body.Error.Field != tc.wantField {
				t.Fatalf("error field = %q, want %q", body.Error.Field, tc.wantField)
			}
		})
	}
}

// TestHumanErrorIsText covers --human on a failing call: stderr is one
// readable line, not JSON, and the exit code does not change.
func TestHumanErrorIsText(t *testing.T) {
	code, _, stderr := runCLI("--human", "ls", "--socket", filepath.Join(t.TempDir(), "missing.sock"))
	if code != exitUnreachable {
		t.Fatalf("exit code = %d, want %d", code, exitUnreachable)
	}
	if !strings.HasPrefix(stderr, "agent-task: ") || json.Valid([]byte(stderr)) {
		t.Fatalf("stderr = %q, want an agent-task: text line", stderr)
	}
}

// TestCommandsJSONAndHuman runs every command that prints a result twice:
// with no flag it must print valid JSON, and with --human it must print the
// readable text instead.
func TestCommandsJSONAndHuman(t *testing.T) {
	ghDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(ghDir, "gh"), []byte(doctorGhStub), 0o755); err != nil {
		t.Fatalf("write gh stub: %v", err)
	}
	t.Setenv("PATH", ghDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("STUB_EXIT", "0")

	writeFile := func(t *testing.T, name, content string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		return path
	}
	const configYAML = "repos:\n  - {name: a, owner: o, repo: r, token_ref: gh-token-a}\n"
	credsWithToken := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "gh-token-a"), []byte("tok\n"), 0o600); err != nil {
			t.Fatalf("write credential: %v", err)
		}
		return dir
	}
	const unitWithLine = "LoadCredential=gh-token-a:/etc/agent-task/credentials/gh-token-a\n"

	cases := []struct {
		name      string
		args      func(t *testing.T) []string
		jsonWant  string
		humanWant string
	}{
		{
			name:      "repos list",
			args:      func(t *testing.T) []string { return []string{"repos", "--socket", testDaemon(t)} },
			jsonWant:  `"name":"agent-task"`,
			humanWant: "NAME",
		},
		{
			name:      "ls",
			args:      func(t *testing.T) []string { return []string{"ls", "--socket", testDaemon(t)} },
			jsonWant:  `"id":"t1"`,
			humanWant: "REPO_ID",
		},
		{
			name:      "status",
			args:      func(t *testing.T) []string { return []string{"status", "--socket", testDaemon(t), "t1"} },
			jsonWant:  `"events":[{`,
			humanWant: "state:  Created",
		},
		{
			name: "submit",
			args: func(t *testing.T) []string {
				return []string{"submit", "--repo", "agent-task", "--agent", "mock", "--task", "x", "--socket", testDaemon(t)}
			},
			jsonWant:  `{"task_id":"t1"}`,
			humanWant: "t1\n",
		},
		{
			name:      "cancel",
			args:      func(t *testing.T) []string { return []string{"cancel", "--socket", testDaemon(t), "t1"} },
			jsonWant:  `"status":"cancelling"`,
			humanWant: "cancelling t1",
		},
		{
			name: "repos add",
			args: func(t *testing.T) []string {
				return []string{"repos", "add", "--config", writeFile(t, "config.yaml", configYAML),
					"--name", "devbox", "--owner", "acme", "--repo", "devbox"}
			},
			jsonWant:  `"restart_required":true`,
			humanWant: `added repo "devbox"`,
		},
		{
			name: "repos remove",
			args: func(t *testing.T) []string {
				return []string{"repos", "remove", "--yes", "--config", writeFile(t, "config.yaml", configYAML), "a"}
			},
			jsonWant:  `"removed":true`,
			humanWant: `removed repo "a"`,
		},
		{
			name: "repos doctor",
			args: func(t *testing.T) []string {
				return []string{"repos", "doctor", "--config", writeFile(t, "config.yaml", configYAML),
					"--credentials-dir", credsWithToken(t), "--unit-file", writeFile(t, "unit", unitWithLine)}
			},
			jsonWant:  `"check":"github_access","ok":true`,
			humanWant: "[ok]   live GitHub access to o/r",
		},
		{
			name: "creds list",
			args: func(t *testing.T) []string {
				return []string{"creds", "list", "--config", writeFile(t, "config.yaml", configYAML),
					"--credentials-dir", credsWithToken(t), "--unit-file", writeFile(t, "unit", unitWithLine)}
			},
			jsonWant:  `[{"ref":"gh-token-a","status":"ok"}]`,
			humanWant: "REF",
		},
		{
			name: "creds set",
			args: func(t *testing.T) []string {
				return []string{"creds", "set", "--from-file", writeFile(t, "secret", "s3cret\n"),
					"--credentials-dir", t.TempDir(), "--unit-file", writeUnitFixture(t),
					"--socket", filepath.Join(t.TempDir(), "missing.sock"), "new-ref"}
			},
			jsonWant:  `"unit_changed":true`,
			humanWant: `wrote credential "new-ref"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/json", func(t *testing.T) {
			code, stdout, stderr := runCLI(tc.args(t)...)
			if code != exitOK {
				t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
			}
			if !json.Valid([]byte(stdout)) || !strings.Contains(stdout, tc.jsonWant) {
				t.Fatalf("stdout = %q, want valid JSON containing %q", stdout, tc.jsonWant)
			}
		})
		t.Run(tc.name+"/human", func(t *testing.T) {
			code, stdout, stderr := runCLI(append([]string{"--human"}, tc.args(t)...)...)
			if code != exitOK {
				t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
			}
			if json.Valid([]byte(stdout)) || !strings.Contains(stdout, tc.humanWant) {
				t.Fatalf("stdout = %q, want text containing %q", stdout, tc.humanWant)
			}
		})
	}
}

// TestRunResultJSONAndHuman covers the run command's output. The full
// command needs Podman, so this drives the same emit call with a fixed
// outcome.
func TestRunResultJSONAndHuman(t *testing.T) {
	result := newRunResult("t9", controller.Outcome{
		State: controller.StateCompleted, Commits: 2, Branch: "agent/mock/x-t9", Worktree: "/w",
		PRURL: "https://github.com/o/r/pull/1", Artifacts: []controller.Artifact{{Kind: "summary", Path: "/w/out/summary.md"}},
	})
	emitResult := func(o *output) error {
		return o.emit(result, func(w io.Writer) error { return writeRunResult(w, result) })
	}

	var jsonOut bytes.Buffer
	if err := emitResult(&output{stdout: &jsonOut}); err != nil {
		t.Fatalf("emit json: %v", err)
	}
	if !json.Valid(jsonOut.Bytes()) || !strings.Contains(jsonOut.String(), `"pr_url":"https://github.com/o/r/pull/1"`) {
		t.Fatalf("json = %q, want valid JSON with pr_url", jsonOut.String())
	}

	o, buf := humanOutput()
	if err := emitResult(o); err != nil {
		t.Fatalf("emit human: %v", err)
	}
	if !strings.Contains(buf.String(), "pr:       https://github.com/o/r/pull/1") {
		t.Fatalf("human = %q, want a pr: line", buf.String())
	}
}

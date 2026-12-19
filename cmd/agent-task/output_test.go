package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iQonAi/agent-task/internal/api"
	"github.com/iQonAi/agent-task/internal/controller"
	"github.com/iQonAi/agent-task/internal/pool"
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

// fakeSubmitter accepts every submit as task t1, or fails it with
// submitErr when set, and cancels only t1.
type fakeSubmitter struct {
	submitErr error
}

func (f fakeSubmitter) Submit(api.SubmitRequest) (string, error) {
	if f.submitErr != nil {
		return "", f.submitErr
	}
	return "t1", nil
}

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
	return testDaemonWith(t, fakeSubmitter{})
}

// testDaemonWith is testDaemon with the given submitter.
func testDaemonWith(t *testing.T, sub api.Submitter) string {
	t.Helper()
	return serveSocket(t, testDaemonHandler(t, sub))
}

// testDaemonHandler returns the real api.Server handler behind testDaemon.
func testDaemonHandler(t *testing.T, sub api.Submitter) http.Handler {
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
	return api.NewServer(st, sub).Handler()
}

// TestTaskIDsStayOnTaskPaths drives status and cancel with ids that hold URL
// characters. Each must exit 2 with code bad_input or not_found, print
// nothing on stdout, and send at most one request, to a task path.
func TestTaskIDsStayOnTaskPaths(t *testing.T) {
	var seen []string
	daemon := testDaemonHandler(t, fakeSubmitter{})
	sock := serveSocket(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.RequestURI)
		daemon.ServeHTTP(w, r)
	}))
	for _, cmd := range []string{"status", "cancel"} {
		for _, id := range []string{"%zz", "../repos", "", "../../healthz", "t1#junk", "t1?x=1", ".", ".."} {
			t.Run(cmd+" "+id, func(t *testing.T) {
				seen = nil
				code, stdout, stderr := runCLI(cmd, "--socket", sock, id)
				if code != exitBadInput || stdout != "" {
					t.Fatalf("exit %d, stdout %q, want exit %d and no stdout (stderr %q)", code, stdout, exitBadInput, stderr)
				}
				var body api.ErrorBody
				if err := json.Unmarshal([]byte(stderr), &body); err != nil {
					t.Fatalf("stderr is not a JSON error body: %v (%q)", err, stderr)
				}
				if body.Error.Code != "bad_input" && body.Error.Code != "not_found" {
					t.Fatalf("error = %+v, want code bad_input or not_found", body.Error)
				}
				if len(seen) > 1 || (len(seen) == 1 && !strings.HasPrefix(seen[0], "/v1/tasks/")) {
					t.Fatalf("requests = %q, want at most one, to a task path", seen)
				}
			})
		}
	}
}

// runCLI runs the CLI with args and returns its exit code, stdout, and stderr.
func runCLI(args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := run(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// TestExitCodes covers one case per exit code: 0 worked, 1 doctor checks
// failed, 2 bad input (local or a daemon 4xx), 3 daemon not reachable, 5
// daemon 5xx. A failing call prints an api.ErrorBody on stderr.
func TestExitCodes(t *testing.T) {
	sock := testDaemon(t)
	broken := serveSocket(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"error":{"code":"internal","message":"database is locked"}}`))
	}))
	missing := filepath.Join(t.TempDir(), "missing.sock")
	fullQueue := testDaemonWith(t, fakeSubmitter{submitErr: &api.UnavailableError{Err: pool.ErrQueueFull}})
	rejecting := testDaemonWith(t, fakeSubmitter{submitErr: &api.ValidationError{Field: "repo", Message: `unknown repo "nope"`}})
	doctorConfig := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(doctorConfig, []byte("repos:\n  - {name: a, owner: o, repo: r, token_ref: gh-token-a}\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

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
		{
			name:     "2 daemon rejects input",
			args:     []string{"submit", "--socket", rejecting, "--repo", "nope", "--agent", "mock", "--task", "x"},
			wantCode: exitBadInput, wantError: "bad_input", wantField: "repo",
		},
		{name: "3 daemon unreachable", args: []string{"ls", "--socket", missing}, wantCode: exitUnreachable, wantError: "daemon_unreachable"},
		{name: "5 daemon 5xx", args: []string{"ls", "--socket", broken}, wantCode: exitInternal, wantError: "internal"},
		{
			name:     "5 full queue",
			args:     []string{"submit", "--socket", fullQueue, "--repo", "agent-task", "--agent", "mock", "--task", "x"},
			wantCode: exitInternal, wantError: "unavailable",
		},
		{
			name: "1 doctor checks failed",
			args: []string{"repos", "doctor", "--config", doctorConfig,
				"--credentials-dir", t.TempDir(), "--unit-file", writeUnitFixture(t)},
			wantCode: exitFailed, wantError: "checks_failed",
		},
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

// TestSocketPermissionDenied covers a socket the user cannot open: it exits
// 3 with daemon_unreachable and says permission was denied on the socket.
func TestSocketPermissionDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the socket's file mode")
	}
	sock := testDaemon(t)
	if err := os.Chmod(sock, 0); err != nil {
		t.Fatalf("chmod socket: %v", err)
	}
	code, _, stderr := runCLI("ls", "--socket", sock)
	var body api.ErrorBody
	if err := json.Unmarshal([]byte(stderr), &body); err != nil {
		t.Fatalf("stderr is not a JSON error body: %v (%q)", err, stderr)
	}
	if code != exitUnreachable || body.Error.Code != "daemon_unreachable" ||
		!strings.Contains(body.Error.Message, "permission denied on the socket; check that your user is in the socket's group") {
		t.Fatalf("exit %d, error %+v, want exit 3 daemon_unreachable naming the socket permission", code, body.Error)
	}
}

// TestDoctorFailedKeepsResult covers repos doctor with a failed check: it
// exits 1 and still prints its result, with ok false, on stdout.
func TestDoctorFailedKeepsResult(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(config, []byte("repos:\n  - {name: a, owner: o, repo: r, token_ref: gh-token-a}\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	code, stdout, _ := runCLI("repos", "doctor", "--config", config, "--credentials-dir", t.TempDir(), "--unit-file", writeUnitFixture(t))
	var result doctorResult
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("stdout is not a doctor result: %v (%q)", err, stdout)
	}
	if code != exitFailed || result.OK || len(result.Repos) != 1 {
		t.Fatalf("exit %d, result %+v, want exit %d and one repo with ok false", code, result, exitFailed)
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
	stubSystemctl(t)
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
			jsonWant:  `"unit_changed":true,"restart":{"status":"restarted"}`,
			humanWant: `wrote credential "new-ref"`,
		},
		{
			name: "creds set with the restart skipped",
			args: func(t *testing.T) []string {
				return []string{"creds", "set", "--from-file", writeFile(t, "secret", "s3cret\n"),
					"--credentials-dir", t.TempDir(), "--unit-file", writeUnitFixture(t),
					"--socket", testDaemon(t), "new-ref"}
			},
			jsonWant:  `"restart":{"status":"skipped","reason":"1 task(s) still running (t1)"`,
			humanWant: "daemon restart skipped: 1 task(s) still running (t1)",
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
// command needs Podman, so this calls printRun, the function runRun prints
// with, on fixed outcomes and checks the exact JSON and the readable text.
func TestRunResultJSONAndHuman(t *testing.T) {
	completed := controller.Outcome{
		State: controller.StateCompleted, Commits: 2, Branch: "b", Worktree: "/w",
		PRURL: "https://github.com/o/r/pull/1", Artifacts: []controller.Artifact{{Kind: "summary", Path: "/p"}},
	}
	failed := controller.Outcome{State: controller.StateFailed, Error: "boom", ExitCode: 1}
	cases := []struct {
		out  controller.Outcome
		want string
	}{
		{completed, `{"task_id":"t9","state":"Completed","commits":2,"exit_code":0,"branch":"b","worktree":"/w","pr_url":"https://github.com/o/r/pull/1","artifacts":[{"kind":"summary","path":"/p"}]}` + "\n"},
		{failed, `{"task_id":"t9","state":"Failed","failure_reason":"boom","commits":0,"exit_code":1,"branch":"","worktree":"","artifacts":[]}` + "\n"},
	}
	for _, tc := range cases {
		var jsonOut bytes.Buffer
		if err := printRun(&output{stdout: &jsonOut}, "t9", tc.out); err != nil {
			t.Fatalf("print json: %v", err)
		}
		if jsonOut.String() != tc.want {
			t.Fatalf("json = %q, want %q", jsonOut.String(), tc.want)
		}
	}

	o, buf := humanOutput()
	if err := printRun(o, "t9", completed); err != nil {
		t.Fatalf("print human: %v", err)
	}
	if !strings.Contains(buf.String(), "pr:       https://github.com/o/r/pull/1") || !strings.Contains(buf.String(), "artifact: summary    /p") {
		t.Fatalf("human = %q, want pr: and artifact: lines", buf.String())
	}
}

// TestClassifyTypedErrors covers the CLI's own typed errors: each maps to
// its own error code and exit code.
func TestClassifyTypedErrors(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantExit int
		wantCode string
	}{
		{name: "doctor checks failed", err: errChecksFailed, wantExit: exitFailed, wantCode: "checks_failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exit, detail := classify(tc.err)
			if exit != tc.wantExit || detail.Code != tc.wantCode {
				t.Fatalf("classify = (%d, %q), want (%d, %q)", exit, detail.Code, tc.wantExit, tc.wantCode)
			}
		})
	}
}

// TestOutcomeError covers how run reports each terminal state: Completed is
// no error, Failed exits 1, and a cancel or a timeout exits 4.
func TestOutcomeError(t *testing.T) {
	cases := []struct {
		name     string
		out      controller.Outcome
		wantExit int
		wantCode string
	}{
		{name: "failed", out: controller.Outcome{State: controller.StateFailed, ExitCode: 1, Error: "agent exited 1"}, wantExit: exitFailed, wantCode: "task_failed"},
		{name: "daemon shutdown", out: controller.Outcome{State: controller.StateFailed, Error: "interrupted by daemon shutdown"}, wantExit: exitFailed, wantCode: "task_failed"},
		{name: "cancelled", out: controller.Outcome{State: controller.StateCancelled, Error: "cancelled"}, wantExit: exitStopped, wantCode: "task_cancelled"},
		{name: "timed out", out: controller.Outcome{State: controller.StateFailed, Error: controller.ReasonTimeout}, wantExit: exitStopped, wantCode: "task_timed_out"},
		{name: "unknown state", out: controller.Outcome{State: "Weird"}, wantExit: exitFailed, wantCode: "task_failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exit, detail := classify(outcomeError(tc.out))
			if exit != tc.wantExit || detail.Code != tc.wantCode || !strings.Contains(detail.Message, "state="+tc.out.State) {
				t.Fatalf("classify = (%d, %+v), want (%d, %q)", exit, detail, tc.wantExit, tc.wantCode)
			}
		})
	}
	if err := outcomeError(controller.Outcome{State: controller.StateCompleted}); err != nil {
		t.Fatalf("completed: err = %v, want nil", err)
	}
}

// TestIndexRunFailure covers a run whose store cannot be written: indexRun
// returns an error, and once run wraps it the CLI exits 5 with index_failed,
// so a caller can tell it apart from an error worth retrying.
func TestIndexRunFailure(t *testing.T) {
	out := controller.Outcome{State: controller.StateCompleted, PRURL: "https://github.com/o/r/pull/1"}
	repoRow := store.Repo{Name: "r", Owner: "o", Repo: "r", DefaultBranch: "main"}
	if err := indexRun(t.TempDir(), repoRow, "t9", "mock", out); err != nil {
		t.Fatalf("index into a writable data dir: %v", err)
	}

	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err := indexRun(notADir, repoRow, "t9", "mock", out)
	if err == nil {
		t.Fatal("index into a data dir that is a file: want an error")
	}
	exit, detail := classify(indexFailed("t9", err))
	if exit != exitInternal || detail.Code != "index_failed" || !strings.Contains(detail.Message, "task t9 ran but could not be recorded in the store; do not run it again") {
		t.Fatalf("classify = (%d, %+v), want (5, index_failed)", exit, detail)
	}
}

// TestSplitHuman covers the reserved --human flag: only the exact spelling
// counts, other spellings stay in the args, and args after "--" stay as given.
func TestSplitHuman(t *testing.T) {
	cases := []struct {
		name      string
		args      []string
		wantHuman bool
		wantRest  []string
	}{
		{name: "absent", args: []string{"ls"}, wantRest: []string{"ls"}},
		{name: "before the command", args: []string{"--human", "ls"}, wantHuman: true, wantRest: []string{"ls"}},
		{name: "after the command", args: []string{"ls", "--human"}, wantHuman: true, wantRest: []string{"ls"}},
		{name: "single dash kept", args: []string{"ls", "-human"}, wantRest: []string{"ls", "-human"}},
		{name: "value kept", args: []string{"ls", "--human=true"}, wantRest: []string{"ls", "--human=true"}},
		{name: "kept after --", args: []string{"ls", "--", "--human"}, wantRest: []string{"ls", "--", "--human"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			human, rest := splitHuman(tc.args)
			if human != tc.wantHuman || strings.Join(rest, " ") != strings.Join(tc.wantRest, " ") {
				t.Fatalf("splitHuman(%q) = (%v, %q), want (%v, %q)", tc.args, human, rest, tc.wantHuman, tc.wantRest)
			}
		})
	}
}

// TestOtherHumanSpellingsAreUnknownFlags covers spellings of --human other
// than the exact one: each reaches the command's flag parser and exits 2.
func TestOtherHumanSpellingsAreUnknownFlags(t *testing.T) {
	for _, flag := range []string{"-human", "--human=true", "--human=false"} {
		t.Run(flag, func(t *testing.T) {
			code, stdout, stderr := runCLI("ls", flag)
			var body api.ErrorBody
			if err := json.Unmarshal([]byte(stderr), &body); err != nil {
				t.Fatalf("stderr is not a JSON error body: %v (%q)", err, stderr)
			}
			if code != exitBadInput || stdout != "" || body.Error.Code != "bad_input" {
				t.Fatalf("exit %d, stdout %q, error %+v, want exit %d, no stdout, code bad_input", code, stdout, body.Error, exitBadInput)
			}
		})
	}
}

// TestFlagOnlyCommandsRejectArgs covers every command that takes flags only:
// a leftover positional argument is bad input (exit 2), and the command does
// nothing, so run never starts a task.
func TestFlagOnlyCommandsRejectArgs(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.sock")
	cases := map[string][]string{
		"run":        {"run", "--task", "x", "--repo-url", "file:///nowhere", "stray"},
		"submit":     {"submit", "--socket", missing, "--repo", "a", "--task", "x", "stray"},
		"serve":      {"serve", "--config", "/nonexistent/config.yaml", "stray"},
		"repos list": {"repos", "list", "--socket", missing, "stray"},
		"repos add":  {"repos", "add", "--name", "a", "--owner", "o", "--repo", "r", "stray"},
		"creds list": {"creds", "list", "stray"},
		"ls":         {"ls", "--socket", missing, "stray"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			code, stdout, stderr := runCLI(args...)
			if code != exitBadInput {
				t.Fatalf("exit code = %d, want %d (stderr %q)", code, exitBadInput, stderr)
			}
			if stdout != "" || !strings.Contains(stderr, `unexpected argument \"stray\"`) {
				t.Fatalf("stdout = %q, stderr = %q, want no output and an unexpected-argument error", stdout, stderr)
			}
		})
	}
}

// TestNamedFileErrorsAreInput covers files the caller names on the command
// line: one that cannot be read is bad input (exit 2) on that flag's field.
func TestNamedFileErrorsAreInput(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(configPath, []byte("repos:\n  - {name: a, owner: o, repo: r, token_ref: gh-token-a}\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cases := []struct {
		name      string
		args      []string
		wantField string
	}{
		{name: "run github token file", args: []string{"run", "--task", "x", "--repo-url", "file:///nowhere", "--github-token-file", missing}, wantField: "github-token-file"},
		{name: "run model token file", args: []string{"run", "--task", "x", "--repo-url", "file:///nowhere", "--agent", "mock", "--model-token-file", missing}, wantField: "model-token-file"},
		{name: "repos doctor unit file", args: []string{"repos", "doctor", "--config", configPath, "--unit-file", missing}, wantField: "unit-file"},
		{name: "creds list config", args: []string{"creds", "list", "--config", missing}, wantField: "config"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, _, stderr := runCLI(tc.args...)
			if code != exitBadInput {
				t.Fatalf("exit code = %d, want %d (stderr %q)", code, exitBadInput, stderr)
			}
			var body api.ErrorBody
			if err := json.Unmarshal([]byte(stderr), &body); err != nil {
				t.Fatalf("stderr is not a JSON error body: %v (%q)", err, stderr)
			}
			if body.Error.Code != "bad_input" || body.Error.Field != tc.wantField {
				t.Fatalf("error = %+v, want code bad_input on field %q", body.Error, tc.wantField)
			}
		})
	}
}

// TestRunBadAuthWritesNothing covers a run with an --auth value the agent
// does not support: it exits 2 on field auth before it creates the work or
// data dir.
func TestRunBadAuthWritesNothing(t *testing.T) {
	root := t.TempDir()
	workDir := filepath.Join(root, "work")
	dataDir := filepath.Join(root, "data")
	code, _, stderr := runCLI("run", "--task", "x", "--repo-url", "file:///nowhere", "--agent", "claude",
		"--auth", "bogus", "--work-dir", workDir, "--data-dir", dataDir)
	assertInputError(t, code, stderr, "auth")
	for _, d := range []string{workDir, dataDir} {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Fatalf("%s exists after a bad --auth (stat err %v)", d, err)
		}
	}
}

// TestRunBadWorkDirWritesNothing covers a run whose --work-dir is a file or
// sits under a file: it exits 2 on field work-dir before it creates the data
// dir. A missing --work-dir is created and is not an input error.
func TestRunBadWorkDirWritesNothing(t *testing.T) {
	aFile := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(aFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, workDir := range map[string]string{"file": aFile, "under a file": filepath.Join(aFile, "work")} {
		t.Run(name, func(t *testing.T) {
			dataDir := filepath.Join(t.TempDir(), "data")
			code, _, stderr := runCLI("run", "--task", "x", "--repo-url", "file:///nowhere", "--agent", "mock",
				"--work-dir", workDir, "--data-dir", dataDir)
			assertInputError(t, code, stderr, "work-dir")
			if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
				t.Fatalf("data dir exists after a bad --work-dir (stat err %v)", err)
			}
		})
	}

	t.Run("missing is created", func(t *testing.T) {
		workDir := filepath.Join(t.TempDir(), "missing")
		_, _, stderr := runCLI("run", "--task", "x", "--repo-url", "file:///nowhere", "--agent", "mock",
			"--work-dir", workDir, "--data-dir", filepath.Join(t.TempDir(), "data"))
		var body api.ErrorBody
		if err := json.Unmarshal([]byte(stderr), &body); err != nil {
			t.Fatalf("stderr is not a JSON error body: %v (%q)", err, stderr)
		}
		if body.Error.Field == "work-dir" {
			t.Fatalf("error = %+v, want no work-dir error for a missing dir", body.Error)
		}
		if info, err := os.Stat(workDir); err != nil || !info.IsDir() {
			t.Fatalf("work dir not created (stat err %v)", err)
		}
	})
}

// TestNamedFileErrorsWriteNothing covers commands that write: when a file
// the caller named cannot be read, the command exits 2 on that field and
// writes nothing.
func TestNamedFileErrorsWriteNothing(t *testing.T) {
	stubSystemctl(t)
	missing := filepath.Join(t.TempDir(), "missing")

	t.Run("creds set unit file", func(t *testing.T) {
		credDir := t.TempDir()
		secret := filepath.Join(t.TempDir(), "secret")
		if err := os.WriteFile(secret, []byte("s3cret\n"), 0o600); err != nil {
			t.Fatalf("write secret: %v", err)
		}
		code, _, stderr := runCLI("creds", "set", "--from-file", secret, "--credentials-dir", credDir,
			"--unit-file", missing, "--socket", filepath.Join(t.TempDir(), "missing.sock"), "new-ref")
		assertInputError(t, code, stderr, "unit-file")
		if _, err := os.Stat(filepath.Join(credDir, "new-ref")); !os.IsNotExist(err) {
			t.Fatalf("credential file exists after a bad --unit-file (stat err %v)", err)
		}
	})

	t.Run("creds set from-file is a directory", func(t *testing.T) {
		credDir := t.TempDir()
		code, _, stderr := runCLI("creds", "set", "--from-file", t.TempDir(), "--credentials-dir", credDir,
			"--unit-file", writeUnitFixture(t), "--socket", filepath.Join(t.TempDir(), "missing.sock"), "new-ref")
		assertInputError(t, code, stderr, "from-file")
		if _, err := os.Stat(filepath.Join(credDir, "new-ref")); !os.IsNotExist(err) {
			t.Fatalf("credential file exists after a bad --from-file (stat err %v)", err)
		}
	})

	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatalf("write secret: %v", err)
	}
	for name, credDir := range map[string]string{"missing": missing, "a file": secret} {
		t.Run("creds set credentials dir "+name, func(t *testing.T) {
			code, _, stderr := runCLI("creds", "set", "--from-file", secret, "--credentials-dir", credDir,
				"--unit-file", writeUnitFixture(t), "--socket", filepath.Join(t.TempDir(), "missing.sock"), "new-ref")
			assertInputError(t, code, stderr, "credentials-dir")
		})
	}

	t.Run("repos remove without --yes and no terminal", func(t *testing.T) {
		config := filepath.Join(t.TempDir(), "config.yaml")
		const configYAML = "repos:\n  - {name: a, owner: o, repo: r, token_ref: gh-token-a}\n"
		if err := os.WriteFile(config, []byte(configYAML), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatalf("os.Pipe: %v", err)
		}
		w.WriteString("y\n")
		w.Close()
		stdin := os.Stdin
		os.Stdin = r
		defer func() { os.Stdin = stdin }()

		code, stdout, stderr := runCLI("repos", "remove", "--config", config, "a")
		assertInputError(t, code, stderr, "yes")
		if stdout != "" {
			t.Fatalf("stdout = %q, want nothing", stdout)
		}
		if got, _ := os.ReadFile(config); string(got) != configYAML {
			t.Fatalf("config changed to %q", got)
		}
	})

	t.Run("repos remove config", func(t *testing.T) {
		code, _, stderr := runCLI("repos", "remove", "--yes", "--config", missing, "a")
		assertInputError(t, code, stderr, "config")
		if _, err := os.Stat(missing + ".bak"); !os.IsNotExist(err) {
			t.Fatalf("backup file exists after a bad --config (stat err %v)", err)
		}
	})
}

// assertInputError fails t unless the CLI exited 2 with a bad_input JSON
// error on wantField.
func assertInputError(t *testing.T, code int, stderr, wantField string) {
	t.Helper()
	if code != exitBadInput {
		t.Fatalf("exit code = %d, want %d (stderr %q)", code, exitBadInput, stderr)
	}
	var body api.ErrorBody
	if err := json.Unmarshal([]byte(stderr), &body); err != nil {
		t.Fatalf("stderr is not a JSON error body: %v (%q)", err, stderr)
	}
	if body.Error.Code != "bad_input" || body.Error.Field != wantField {
		t.Fatalf("error = %+v, want code bad_input on field %q", body.Error, wantField)
	}
}

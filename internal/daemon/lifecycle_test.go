package daemon

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/iQonAi/agent-task/internal/agent"
	"github.com/iQonAi/agent-task/internal/api"
	"github.com/iQonAi/agent-task/internal/client"
	"github.com/iQonAi/agent-task/internal/config"
	"github.com/iQonAi/agent-task/internal/controller"
	"github.com/iQonAi/agent-task/internal/pool"
	"github.com/iQonAi/agent-task/internal/store"
)

// lifecycleDaemon serves the real API, backed by the real submitter and
// pool p, on a temp socket. It returns the submitter and a client for the
// socket.
func lifecycleDaemon(t *testing.T, st *store.Store, p *pool.Pool) (*submitter, *client.Client) {
	t.Helper()
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	cfg := &config.Config{
		DataDir: t.TempDir(),
		Limits:  config.Limits{MaxConcurrent: 1, TaskTimeout: "30m"},
		Repos:   []config.Repo{{Name: "agent-task", Owner: "iQonAi", Repo: "agent-task", DefaultBranch: "main", TokenRef: "gh"}},
	}
	sub := &submitter{cfg: cfg, store: st, pool: p, secrets: mockAccount(t, st)}

	sock := filepath.Join(t.TempDir(), "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{Handler: api.NewServer(st, sub, sub.secrets).Handler()}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return sub, client.New(sock)
}

// TestTaskWalksToEachFinalState runs a task through the real submitter, pool
// and API for each final state. Each task starts queued, moves to running,
// and ends in its final state, and the status route shows every step. The
// run function ends each task the way the daemon's does: the task's text
// picks success or failure, and a cancel or a deadline goes through
// controller.ContextOutcome.
func TestTaskWalksToEachFinalState(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()

	step := make(chan struct{})
	running := make(chan string)
	finished := make(chan string)
	run := func(ctx context.Context, req controller.Request) (controller.Outcome, error) {
		<-step
		_ = st.UpdateTaskState(req.TaskID, store.StateRunning, "")
		running <- req.TaskID
		<-step
		var state, reason string
		switch req.Title {
		case "succeed":
			state = store.StateSucceeded
		case "fail":
			state, reason = store.StateFailed, "agent exited 1"
		case "time out":
			deadline, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
			defer cancel()
			<-deadline.Done()
			state, reason, _ = controller.ContextOutcome(deadline)
		case "cancel":
			<-ctx.Done()
			state, reason, _ = controller.ContextOutcome(ctx)
		}
		_ = st.UpdateTaskState(req.TaskID, state, reason)
		finished <- req.TaskID
		return controller.Outcome{State: state, Error: reason}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := pool.New(ctx, run, 1, 4)
	defer func() { cancel(); p.WaitTimeout(5 * time.Second) }()
	sub, c := lifecycleDaemon(t, st, p)

	cases := []struct {
		text, wantState, wantReason string
	}{
		{"succeed", store.StateSucceeded, ""},
		{"fail", store.StateFailed, "agent exited 1"},
		{"time out", store.StateTimedOut, controller.ReasonTimeout},
		{"cancel", store.StateCancelled, "cancelled"},
	}
	for _, tc := range cases {
		t.Run(tc.text, func(t *testing.T) {
			task, err := c.Submit("agent-task", "mock", tc.text, 0)
			if err != nil || task.State != store.StateQueued {
				t.Fatalf("run = (%+v, %v), want a queued task", task, err)
			}
			assertStatus(t, c, task.ID, store.StateQueued, "")

			step <- struct{}{}
			<-running
			assertStatus(t, c, task.ID, store.StateRunning, "")

			if tc.text == "cancel" {
				got, err := sub.Cancel(task.ID)
				if err != nil || got.State != store.StateRunning {
					t.Fatalf("cancel = (%+v, %v), want the running task", got, err)
				}
			}
			step <- struct{}{}
			<-finished
			assertStatus(t, c, task.ID, tc.wantState, tc.wantReason)

			if _, err := c.Cancel(task.ID); !isStatus(err, http.StatusConflict) {
				t.Fatalf("cancel after the end: err = %v, want a 409", err)
			}
		})
	}

	if _, err := c.Task("nope"); !isStatus(err, http.StatusNotFound) {
		t.Fatalf("status of an unknown task: err = %v, want a 404", err)
	}
	if _, err := c.Cancel("nope"); !isStatus(err, http.StatusNotFound) {
		t.Fatalf("cancel of an unknown task: err = %v, want a 404", err)
	}
}

// TestStartFailureIsAFailedTask forces a start failure, a pool that is
// shutting down, and checks that run gets the saved task back with no
// error, and status shows it failed with the reason.
func TestStartFailureIsAFailedTask(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	p := pool.New(stopped, nil, 1, 0)
	p.Wait()
	_, c := lifecycleDaemon(t, st, p)

	task, err := c.Submit("agent-task", "mock", "x", 0)
	if err != nil {
		t.Fatalf("run returned an error for a start failure: %v", err)
	}
	if task.State != store.StateFailed || task.FailureReason != pool.ErrShuttingDown.Error() {
		t.Fatalf("run returned %+v, want failed with reason %q", task, pool.ErrShuttingDown)
	}
	assertStatus(t, c, task.ID, store.StateFailed, pool.ErrShuttingDown.Error())

	events, err := c.Events(task.ID)
	if err != nil || len(events) != 2 || events[1].Message != "queued->failed: "+pool.ErrShuttingDown.Error() {
		t.Fatalf("events = (%+v, %v), want queued then queued->failed with the reason", events, err)
	}
}

// assertStatus fails t unless the status route shows task id in wantState
// with wantReason.
func assertStatus(t *testing.T, c *client.Client, id, wantState, wantReason string) {
	t.Helper()
	got, err := c.Task(id)
	if err != nil {
		t.Fatalf("status %s: %v", id, err)
	}
	if got.State != wantState || got.FailureReason != wantReason {
		t.Fatalf("status %s = %+v, want state %q and reason %q", id, got, wantState, wantReason)
	}
}

// isStatus reports whether err is a daemon answer with the given HTTP status.
func isStatus(err error, status int) bool {
	var de *client.Error
	return errors.As(err, &de) && de.Status == status
}

// TestStartFailureNotSavedIsAnError forces a start failure and makes the
// store refuse the failed state. run must then get an error (HTTP 500)
// instead of a task that would stay queued forever.
func TestStartFailureNotSavedIsAnError(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	raw, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`CREATE TRIGGER refuse_failed BEFORE UPDATE OF state ON tasks
		WHEN NEW.state = 'failed' BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	p := pool.New(stopped, nil, 1, 0)
	p.Wait()
	_, c := lifecycleDaemon(t, st, p)

	task, err := c.Submit("agent-task", "mock", "x", 0)
	if !isStatus(err, http.StatusInternalServerError) {
		t.Fatalf("run = (%+v, %v), want a 500", task, err)
	}
}

// TestCancelBeforeEnqueue covers a cancel that lands after the task is saved
// but before it reaches the pool. Submit holds s.mu across that gap, so the
// race cannot be timed from a test; this drives the two halves in the order
// the race would run them. Cancel must report the task cancelled, not 409,
// and enqueue must then leave it off the pool.
func TestCancelBeforeEnqueue(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	ran := make(chan string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	p := pool.New(ctx, func(_ context.Context, req controller.Request) (controller.Outcome, error) {
		ran <- req.TaskID
		<-ctx.Done()
		return controller.Outcome{}, nil
	}, 1, 4)
	defer func() { cancel(); p.WaitTimeout(5 * time.Second) }()
	sub, _ := lifecycleDaemon(t, st, p)

	if err := st.UpsertRepo(store.Repo{Name: "agent-task", Owner: "iQonAi", Repo: "agent-task", DefaultBranch: "main", TokenRef: "gh"}); err != nil {
		t.Fatalf("seed repo: %v", err)
	}
	repoID, err := sub.repoID("agent-task")
	if err != nil {
		t.Fatalf("repo id: %v", err)
	}
	if err := st.CreateTask(store.NewTask{ID: "t-gap", RepoID: repoID, Source: "task", Agent: "mock"}); err != nil {
		t.Fatalf("create: %v", err)
	}

	got, err := sub.Cancel("t-gap")
	if err != nil || got.State != store.StateCancelled || got.FailureReason != "cancelled before start" {
		t.Fatalf("cancel = (%+v, %v), want cancelled before start", got, err)
	}

	acct, err := st.GetAccount(mockAccountName)
	if err != nil {
		t.Fatalf("get account: %v", err)
	}
	if err := sub.enqueue("t-gap", api.SubmitRequest{Repo: "agent-task", Agent: "mock", Task: "x"}, &sub.cfg.Repos[0], agent.Mock(), acct); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if found, _ := p.Cancel("t-gap"); found {
		t.Fatal("a cancelled task reached the pool")
	}
	select {
	case id := <-ran:
		t.Fatalf("task %s ran after it was cancelled", id)
	default:
	}
	if task, _ := st.GetTask("t-gap"); task.State != store.StateCancelled {
		t.Fatalf("state = %q, want cancelled", task.State)
	}
}

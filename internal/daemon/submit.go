package daemon

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/iQonAi/agent-task/internal/agent"
	"github.com/iQonAi/agent-task/internal/api"
	"github.com/iQonAi/agent-task/internal/config"
	"github.com/iQonAi/agent-task/internal/controller"
	"github.com/iQonAi/agent-task/internal/creds"
	"github.com/iQonAi/agent-task/internal/pool"
	"github.com/iQonAi/agent-task/internal/prompt"
	"github.com/iQonAi/agent-task/internal/store"
)

// submitter checks an API submission, saves it as a queued task, and
// enqueues it on the pool, resolving secrets host-side via LoadCredential
// (D3). It implements api.Submitter. mu makes enqueueing a task and
// cancelling one take turns, so a cancel that lands before the task reaches
// the pool still stops it.
type submitter struct {
	cfg   *config.Config
	store *store.Store
	pool  *pool.Pool
	mu    sync.Mutex
}

// Submit checks the request and saves it as a queued task. A bad request is
// an *api.ValidationError and saves nothing. Once the task is saved, a
// failure to queue or start it is recorded on the task as failed with a
// failure reason, and Submit still returns the task. If that failed state
// cannot be saved, Submit returns the error.
func (s *submitter) Submit(sr api.SubmitRequest) (store.Task, error) {
	if sr.Task == "" && sr.Issue == 0 {
		return store.Task{}, &api.ValidationError{Field: "task", Message: "one of task or issue is required"}
	}
	if sr.Task != "" && sr.Issue != 0 {
		return store.Task{}, &api.ValidationError{Field: "task", Message: "task and issue are mutually exclusive"}
	}

	var rc *config.Repo
	for i := range s.cfg.Repos {
		if s.cfg.Repos[i].Name == sr.Repo {
			rc = &s.cfg.Repos[i]
			break
		}
	}
	if rc == nil {
		return store.Task{}, &api.ValidationError{Field: "repo", Message: fmt.Sprintf("unknown repo %q", sr.Repo)}
	}

	ag, err := agent.Lookup(sr.Agent)
	if err != nil {
		return store.Task{}, &api.ValidationError{Field: "agent", Message: err.Error()}
	}
	ac, ok := s.cfg.Agents[sr.Agent]
	if !ok {
		return store.Task{}, &api.ValidationError{Field: "agent", Message: fmt.Sprintf("agent %q not configured", sr.Agent)}
	}

	if err := s.store.UpsertRepo(store.Repo{
		Name: rc.Name, Owner: rc.Owner, Repo: rc.Repo,
		DefaultBranch: rc.DefaultBranch, TokenRef: rc.TokenRef,
	}); err != nil {
		return store.Task{}, err
	}
	repoID, err := s.repoID(rc.Name)
	if err != nil {
		return store.Task{}, err
	}

	// UnixNano alone can collide (clock steps, parallel submits); a random
	// suffix makes the id unique. Hex keeps it inside the container-name
	// charset ([a-z0-9-], see runner's name validation).
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return store.Task{}, fmt.Errorf("task id suffix: %w", err)
	}
	taskID := fmt.Sprintf("t%d-%x", time.Now().UnixNano(), suffix)
	source := "task"
	if sr.Issue > 0 {
		source = "issue"
	}
	if err := s.store.CreateTask(store.NewTask{
		ID: taskID, RepoID: repoID, Source: source, Agent: sr.Agent,
	}); err != nil {
		return store.Task{}, err
	}
	_ = s.store.InsertEvent(taskID, store.EventState, store.StateQueued)

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.enqueue(taskID, sr, rc, ag, ac); err != nil {
		if uerr := s.store.UpdateTaskState(taskID, store.StateFailed, err.Error()); uerr != nil {
			return store.Task{}, fmt.Errorf("task %s could not start (%v) and could not be marked failed: %w", taskID, err, uerr)
		}
		_ = s.store.InsertEvent(taskID, store.EventState, "queued->failed: "+err.Error())
	}
	return s.store.GetTask(taskID)
}

// enqueue resolves the task's secrets, creates its work dir, and puts it on
// the pool. It does nothing for a task that was cancelled before it got
// here. An error means the task will never run. The caller holds s.mu.
func (s *submitter) enqueue(taskID string, sr api.SubmitRequest, rc *config.Repo, ag agent.Agent, ac config.AgentConfig) error {
	task, err := s.store.GetTask(taskID)
	if err != nil {
		return err
	}
	if task.State == store.StateCancelled {
		return nil
	}

	// Resolve secrets from LoadCredential (host-only). Absent = empty (anon clone
	// / no model auth), which the downstream steps surface as a clear failure.
	ghToken, _, err := creds.Get(rc.TokenRef)
	if err != nil {
		return err
	}
	modelToken, _, err := creds.Get(ac.TokenRef)
	if err != nil {
		return err
	}

	// Per-task scratch under the shared work root (agentbox-accessible; the root
	// is setgid to a shared group so both the daemon uid and the container uid
	// reach it). 2770 + setgid propagates the group to podman-written files, so
	// the daemon can read back what agentbox wrote. Falls back to data_dir/work
	// for local/test runs where the two uids are the same.
	workRoot := s.cfg.WorkDir
	if workRoot == "" {
		workRoot = filepath.Join(s.cfg.DataDir, "work")
	}
	workDir := filepath.Join(workRoot, taskID)
	for _, d := range []string{workDir, filepath.Join(workDir, "out")} {
		if err := os.MkdirAll(d, 0o770); err != nil {
			return err
		}
		if err := os.Chmod(d, os.ModeSetgid|0o770); err != nil {
			return err
		}
	}

	timeout, _ := time.ParseDuration(s.cfg.Limits.TaskTimeout)
	return s.pool.Submit(controller.Request{
		TaskID:   taskID,
		Title:    sr.Task,
		RepoName: rc.Name,
		RepoURL:  fmt.Sprintf("https://github.com/%s/%s.git", rc.Owner, rc.Repo),
		Owner:    rc.Owner, Repo: rc.Repo, DefaultBranch: rc.DefaultBranch,
		IssueNumber: sr.Issue, GitHubToken: ghToken,
		Prompt: prompt.Input{Task: sr.Task},
		Agent:  ag, AuthMethod: agent.AuthMethod(ac.Auth), AuthValue: modelToken,
		WorkDir: workDir,
		Limits:  controller.Limits{CPUs: "2", MemoryMB: 2048, PidsLimit: 256, Timeout: timeout},
	})
}

// Cancel stops a queued or running task and returns it. A running task ends
// cancelled once its pipeline stops; a queued task is cancelled at once. A
// task that already ended is an *api.ConflictError. A queued task that has
// not reached the pool yet is cancelled too; enqueue then skips it.
func (s *submitter) Cancel(taskID string) (store.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	task, err := s.store.GetTask(taskID)
	if err != nil {
		return store.Task{}, err
	}
	if store.Terminal(task.State) {
		return store.Task{}, &api.ConflictError{Message: fmt.Sprintf("task %q already ended (state %s)", taskID, task.State)}
	}
	found, queued := s.pool.Cancel(taskID)
	if !found && task.State != store.StateQueued {
		return store.Task{}, &api.ConflictError{Message: fmt.Sprintf("task %q is not queued or running", taskID)}
	}
	_ = s.store.InsertEvent(taskID, store.EventSecurity, "cancel requested")
	if queued || !found {
		// The task never started (the pool skips it), so nothing else will
		// record its terminal state — do it here (§7.1: cancel before start).
		_ = s.store.UpdateTaskState(taskID, store.StateCancelled, "cancelled before start")
		_ = s.store.InsertEvent(taskID, store.EventState, "queued->cancelled: cancelled before start")
	}
	return s.store.GetTask(taskID)
}

func (s *submitter) repoID(name string) (int64, error) {
	repos, err := s.store.ListRepos()
	if err != nil {
		return 0, err
	}
	for _, r := range repos {
		if r.Name == name {
			return r.ID, nil
		}
	}
	return 0, fmt.Errorf("repo %q not found after upsert", name)
}

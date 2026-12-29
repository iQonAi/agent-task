package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iQonAi/agent-task/internal/agent"
	"github.com/iQonAi/agent-task/internal/api"
	"github.com/iQonAi/agent-task/internal/config"
	"github.com/iQonAi/agent-task/internal/controller"
	"github.com/iQonAi/agent-task/internal/creds"
	"github.com/iQonAi/agent-task/internal/pool"
	"github.com/iQonAi/agent-task/internal/store"
)

const (
	mockAccountName = "mock-key"
	mockSecret      = "fake-mock-secret-v1"
)

// newSecrets returns a fresh secrets dir in a temp dir.
func newSecrets(t *testing.T) *creds.Dir {
	t.Helper()
	d, err := creds.NewDir(filepath.Join(t.TempDir(), "secrets"))
	if err != nil {
		t.Fatalf("secrets dir: %v", err)
	}
	return d
}

// addAccount enables agentName in st if needed, saves account with auth and
// secret, and attaches it to the agent.
func addAccount(t *testing.T, st *store.Store, secrets *creds.Dir, agentName, account, auth, secret string) {
	t.Helper()
	if err := st.AddAgent(agentName); err != nil {
		if _, gerr := st.GetAgent(agentName); gerr != nil {
			t.Fatalf("add agent %s: %v", agentName, err)
		}
	}
	if err := secrets.Write(account, []byte(secret)); err != nil {
		t.Fatalf("write secret: %v", err)
	}
	if err := st.PutAccount(store.Account{Name: account, Auth: auth, SecretFile: account}, false); err != nil {
		t.Fatalf("put account: %v", err)
	}
	if err := st.Attach(agentName, account); err != nil {
		t.Fatalf("attach: %v", err)
	}
}

// mockAccount enables the mock agent in st with one api_key account that
// holds mockSecret, and returns the secrets dir that holds it.
func mockAccount(t *testing.T, st *store.Store) *creds.Dir {
	t.Helper()
	secrets := newSecrets(t)
	addAccount(t, st, secrets, "mock", mockAccountName, store.AuthAPIKey, mockSecret)
	return secrets
}

// TestClaudeCodeAndPiRunWithStoreAccounts submits a task for each real
// adapter and checks that, when the task starts running, it gets the adapter,
// the auth method and the secret of the account attached in the store.
func TestClaudeCodeAndPiRunWithStoreAccounts(t *testing.T) {
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()

	var s *submitter
	got := make(chan controller.Request, 2)
	p := pool.New(context.Background(), func(_ context.Context, req controller.Request) (controller.Outcome, error) {
		req, err := s.withAccountSecret(req)
		if err != nil {
			t.Errorf("account secret: %v", err)
		}
		got <- req
		return controller.Outcome{}, nil
	}, 1, 4)
	secrets := newSecrets(t)
	addAccount(t, st, secrets, "claude-code", "claude-sub", store.AuthSubscription, "fake-oauth-token")
	addAccount(t, st, secrets, "pi", "anthropic-key", store.AuthAPIKey, "fake-api-key")
	cfg := &config.Config{
		DataDir: t.TempDir(),
		Limits:  config.Limits{MaxConcurrent: 1, TaskTimeout: "30m"},
		Repos:   []config.Repo{{Name: "agent-task", Owner: "iQonAi", Repo: "agent-task", DefaultBranch: "main", TokenRef: "gh"}},
	}
	s = &submitter{cfg: cfg, store: st, pool: p, secrets: secrets}

	cases := []struct {
		agent  string
		method agent.AuthMethod
		secret string
	}{
		{"claude-code", agent.AuthSubscription, "fake-oauth-token"},
		{"pi", agent.AuthAPIKey, "fake-api-key"},
	}
	for _, tc := range cases {
		t.Run(tc.agent, func(t *testing.T) {
			task, err := s.Submit(api.SubmitRequest{Repo: "agent-task", Agent: tc.agent, Task: "x"})
			if err != nil || task.State != store.StateQueued {
				t.Fatalf("submit = (%+v, %v), want a queued task", task, err)
			}
			req := <-got
			if req.Agent.Name() != tc.agent || req.AuthMethod != tc.method || req.AuthValue != tc.secret {
				t.Fatalf("request agent=%s method=%s secret-match=%v, want agent=%s method=%s and the account secret",
					req.Agent.Name(), req.AuthMethod, req.AuthValue == tc.secret, tc.agent, tc.method)
			}
		})
	}
}

// TestAccountChangeKeepsTaskRunning starts one task and queues a second,
// then adds an account and replaces the mock account's secret through the
// daemon API. The same daemon serves every call, so nothing restarts. The
// running task keeps running with the secret it started with and ends
// succeeded; the queued task reads the secret when it starts, so it gets the
// new one. A task still queued when its account is removed fails at start,
// with a reason that holds no secret.
func TestAccountChangeKeepsTaskRunning(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()

	var sub *submitter
	started := make(chan controller.Request, 2)
	release := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	p := pool.New(ctx, func(runCtx context.Context, req controller.Request) (controller.Outcome, error) {
		req, err := sub.withAccountSecret(req)
		if err != nil {
			_ = st.UpdateTaskState(req.TaskID, store.StateFailed, err.Error())
			return controller.Outcome{}, err
		}
		_ = st.UpdateTaskState(req.TaskID, store.StateRunning, "")
		started <- req
		select {
		case <-release:
		case <-runCtx.Done():
			return controller.Outcome{}, runCtx.Err()
		}
		_ = st.UpdateTaskState(req.TaskID, store.StateSucceeded, "")
		return controller.Outcome{State: store.StateSucceeded}, nil
	}, 1, 4)
	defer func() { cancel(); p.WaitTimeout(5 * time.Second) }()
	sub, c := lifecycleDaemon(t, st, p)

	first, err := c.Submit("agent-task", "mock", "long task", 0)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	req := <-started
	if req.AuthValue != mockSecret {
		t.Fatal("first task did not get the account secret")
	}
	second, err := c.Submit("agent-task", "mock", "queued task", 0)
	if err != nil || second.State != store.StateQueued {
		t.Fatalf("submit second = (%+v, %v), want queued", second, err)
	}

	if _, err := c.AddAccount(api.AddAccountRequest{Name: "spare", Auth: store.AuthAPIKey, Secret: "fake-spare-secret"}); err != nil {
		t.Fatalf("add account while a task runs: %v", err)
	}
	if _, err := c.AddAccount(api.AddAccountRequest{Name: mockAccountName, Auth: store.AuthAPIKey, Secret: "fake-mock-secret-v2", Replace: true}); err != nil {
		t.Fatalf("replace account while a task runs: %v", err)
	}
	assertStatus(t, c, first.ID, store.StateRunning, "")

	release <- struct{}{}
	waitState(t, st, first.ID, store.StateSucceeded)
	req = <-started
	if req.TaskID != second.ID || req.AuthValue != "fake-mock-secret-v2" {
		t.Fatal("the queued task did not get the replaced secret when it started")
	}
	third, err := c.Submit("agent-task", "mock", "queued before removal", 0)
	if err != nil || third.State != store.StateQueued {
		t.Fatalf("submit third = (%+v, %v), want queued", third, err)
	}
	if _, err := c.RemoveAccount(mockAccountName); err != nil {
		t.Fatalf("remove account: %v", err)
	}
	release <- struct{}{}
	waitState(t, st, second.ID, store.StateSucceeded)
	waitState(t, st, third.ID, store.StateFailed)
	if task, _ := st.GetTask(third.ID); strings.Contains(task.FailureReason, "fake-mock-secret") {
		t.Fatal("failure reason holds a secret")
	}
}

// waitState waits up to 5s for task id to reach state.
func waitState(t *testing.T, st *store.Store, id, state string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if task, err := st.GetTask(id); err == nil && task.State == state {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	task, _ := st.GetTask(id)
	t.Fatalf("task %s state = %q, want %q", id, task.State, state)
}

// TestImportConfigAgents imports legacy agents: entries. claude becomes
// claude-code with its LoadCredential secret as an attached account, and an
// unknown agent is skipped. While an entry has no secret the import is not
// marked done and the next start tries again; once every entry imports, it
// is marked done and a later start changes nothing, even after the agent is
// removed.
func TestImportConfigAgents(t *testing.T) {
	credDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(credDir, "claude-oauth-token"), []byte("fake-oauth-token\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", credDir)
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	secrets := newSecrets(t)
	agents := map[string]config.AgentConfig{
		"claude": {Auth: "subscription", TokenRef: "claude-oauth-token"},
		"pi":     {Auth: "api_key", TokenRef: "pi-key"},
	}

	if err := importConfigAgents(st, secrets, agents); err != nil {
		t.Fatalf("import: %v", err)
	}
	cc, err := st.GetAgent("claude-code")
	if err != nil || len(cc.Accounts) != 1 || cc.Accounts[0] != (store.AccountRef{Name: "claude-oauth-token", Auth: "subscription"}) {
		t.Fatalf("claude-code = (%+v, %v), want one subscription account claude-oauth-token", cc, err)
	}
	if secret, err := secrets.Read("claude-oauth-token"); err != nil || secret != "fake-oauth-token" {
		t.Fatalf("imported secret read err = %v, match = %v", err, secret == "fake-oauth-token")
	}
	if pi, err := st.GetAgent("pi"); err != nil || len(pi.Accounts) != 0 {
		t.Fatalf("pi = (%+v, %v), want enabled with no account", pi, err)
	}
	if done, err := st.Imported(configAgentsImport); err != nil || done {
		t.Fatalf("imported = (%v, %v), want not done while pi has no secret", done, err)
	}

	if err := os.WriteFile(filepath.Join(credDir, "pi-key"), []byte("fake-pi-key"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := importConfigAgents(st, secrets, agents); err != nil {
		t.Fatalf("second import: %v", err)
	}
	if pi, err := st.GetAgent("pi"); err != nil || len(pi.Accounts) != 1 {
		t.Fatalf("pi after retry = (%+v, %v), want one account", pi, err)
	}
	if done, err := st.Imported(configAgentsImport); err != nil || !done {
		t.Fatalf("imported = (%v, %v), want done", done, err)
	}

	if err := st.RemoveAgent("claude-code"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if err := importConfigAgents(st, secrets, agents); err != nil {
		t.Fatalf("third import: %v", err)
	}
	if _, err := st.GetAgent("claude-code"); err == nil {
		t.Fatal("an import after done brought back a removed agent")
	}
}

// TestImportConfigAgentsSkipsWithoutCredentialsDirectory checks that with
// CREDENTIALS_DIRECTORY unset the import changes nothing and is not marked
// done, so it runs on the first start under systemd.
func TestImportConfigAgentsSkipsWithoutCredentialsDirectory(t *testing.T) {
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	agents := map[string]config.AgentConfig{"claude": {Auth: "subscription", TokenRef: "claude-oauth-token"}}
	if err := importConfigAgents(st, newSecrets(t), agents); err != nil {
		t.Fatalf("import: %v", err)
	}
	if all, err := st.ListAgents(); err != nil || len(all) != 0 {
		t.Fatalf("agents = (%+v, %v), want none", all, err)
	}
	if done, err := st.Imported(configAgentsImport); err != nil || done {
		t.Fatalf("imported = (%v, %v), want not done", done, err)
	}
}

// TestImportConfigAgentsUnknownAgentCountsAsDone imports one good entry and
// one entry for an unknown agent. The unknown entry can never import, so the
// import is still marked done, and a second start does not bring back the
// good agent after it is removed.
func TestImportConfigAgentsUnknownAgentCountsAsDone(t *testing.T) {
	credDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(credDir, "claude-oauth-token"), []byte("fake-oauth-token"), 0o400); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", credDir)
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	secrets := newSecrets(t)
	agents := map[string]config.AgentConfig{
		"claude": {Auth: "subscription", TokenRef: "claude-oauth-token"},
		"ghost":  {Auth: "api_key", TokenRef: "ghost-key"},
	}

	if err := importConfigAgents(st, secrets, agents); err != nil {
		t.Fatalf("import: %v", err)
	}
	if done, err := st.Imported(configAgentsImport); err != nil || !done {
		t.Fatalf("imported = (%v, %v), want done", done, err)
	}
	if all, err := st.ListAgents(); err != nil || len(all) != 1 || all[0].Name != "claude-code" {
		t.Fatalf("agents = (%+v, %v), want claude-code only", all, err)
	}

	if err := st.RemoveAgent("claude-code"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if err := importConfigAgents(st, secrets, agents); err != nil {
		t.Fatalf("second import: %v", err)
	}
	if _, err := st.GetAgent("claude-code"); err == nil {
		t.Fatal("a second start brought back a removed agent")
	}
}

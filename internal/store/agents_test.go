package store

import (
	"errors"
	"path/filepath"
	"testing"
)

// openAgentsStore opens a fresh store for the agent and account tests.
func openAgentsStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// TestAgentsAndAccounts covers add, attach, list, replace, detach and the
// errors for a name that exists or is unknown.
func TestAgentsAndAccounts(t *testing.T) {
	s := openAgentsStore(t)

	if err := s.AddAgent("pi"); err != nil {
		t.Fatalf("add agent: %v", err)
	}
	if err := s.AddAgent("pi"); !errors.Is(err, ErrExists) {
		t.Fatalf("add agent again: err = %v, want ErrExists", err)
	}
	if err := s.PutAccount(Account{Name: "key", Auth: AuthAPIKey, SecretFile: "key"}, false); err != nil {
		t.Fatalf("put account: %v", err)
	}
	if err := s.PutAccount(Account{Name: "key", Auth: AuthAPIKey, SecretFile: "key"}, false); !errors.Is(err, ErrExists) {
		t.Fatalf("put account again: err = %v, want ErrExists", err)
	}
	if err := s.Attach("pi", "key"); err != nil {
		t.Fatalf("attach: %v", err)
	}
	if err := s.Attach("pi", "key"); err != nil {
		t.Fatalf("attach again: %v", err)
	}

	a, err := s.GetAgent("pi")
	if err != nil || len(a.Accounts) != 1 || a.Accounts[0] != (AccountRef{Name: "key", Auth: AuthAPIKey}) {
		t.Fatalf("agent = (%+v, %v), want one api_key account", a, err)
	}
	acct, err := s.GetAccount("key")
	if err != nil || len(acct.Agents) != 1 || acct.Agents[0] != "pi" || acct.SecretFile != "key" {
		t.Fatalf("account = (%+v, %v), want attached to pi", acct, err)
	}

	if err := s.PutAccount(Account{Name: "key", Auth: AuthSubscription, SecretFile: "key"}, true); err != nil {
		t.Fatalf("replace account: %v", err)
	}
	if acct, _ := s.GetAccount("key"); acct.Auth != AuthSubscription || len(acct.Agents) != 1 {
		t.Fatalf("replaced account = %+v, want subscription and still attached", acct)
	}

	if err := s.Detach("pi", "key"); err != nil {
		t.Fatalf("detach: %v", err)
	}
	if err := s.Detach("pi", "key"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("detach again: err = %v, want ErrNotFound", err)
	}
	if _, err := s.GetAgent("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get unknown agent: err = %v, want ErrNotFound", err)
	}
	if _, err := s.GetAccount("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get unknown account: err = %v, want ErrNotFound", err)
	}
	if err := s.RemoveAgent("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("remove unknown agent: err = %v, want ErrNotFound", err)
	}
	if err := s.RemoveAccount("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("remove unknown account: err = %v, want ErrNotFound", err)
	}
}

// TestRemoveDetaches checks that removing an agent keeps its accounts, and
// removing an account detaches it from its agents.
func TestRemoveDetaches(t *testing.T) {
	s := openAgentsStore(t)
	for _, agent := range []string{"pi", "claude-code"} {
		if err := s.AddAgent(agent); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PutAccount(Account{Name: "key", Auth: AuthAPIKey, SecretFile: "key"}, false); err != nil {
		t.Fatal(err)
	}
	for _, agent := range []string{"pi", "claude-code"} {
		if err := s.Attach(agent, "key"); err != nil {
			t.Fatal(err)
		}
	}

	if err := s.RemoveAgent("pi"); err != nil {
		t.Fatalf("remove agent: %v", err)
	}
	acct, err := s.GetAccount("key")
	if err != nil || len(acct.Agents) != 1 || acct.Agents[0] != "claude-code" {
		t.Fatalf("account after agent removal = (%+v, %v), want attached to claude-code only", acct, err)
	}

	if err := s.RemoveAccount("key"); err != nil {
		t.Fatalf("remove account: %v", err)
	}
	a, err := s.GetAgent("claude-code")
	if err != nil || len(a.Accounts) != 0 {
		t.Fatalf("agent after account removal = (%+v, %v), want no accounts", a, err)
	}
	agents, err := s.ListAgents()
	if err != nil || len(agents) != 1 {
		t.Fatalf("agents = (%+v, %v), want claude-code only", agents, err)
	}
}

func TestValidateAccountName(t *testing.T) {
	for _, ok := range []string{"claude-oauth-token", "key1", "A.b_c"} {
		if err := ValidateAccountName(ok); err != nil {
			t.Errorf("ValidateAccountName(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", "..", ".hidden", "a/b", "-x", "a b"} {
		if err := ValidateAccountName(bad); err == nil {
			t.Errorf("ValidateAccountName(%q) = nil, want an error", bad)
		}
	}
}

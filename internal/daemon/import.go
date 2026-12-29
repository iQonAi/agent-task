package daemon

import (
	"errors"
	"log/slog"
	"os"
	"sort"

	"github.com/iQonAi/agent-task/internal/agent"
	"github.com/iQonAi/agent-task/internal/config"
	"github.com/iQonAi/agent-task/internal/creds"
	"github.com/iQonAi/agent-task/internal/store"
)

const configAgentsImport = "config-agents"

// importConfigAgents copies the agents: entries of config.yaml into the
// store, once. Each entry becomes an enabled agent, with "claude" renamed to
// "claude-code", and one attached account named after its token_ref. The
// account secret is the LoadCredential secret of that name, copied into
// secrets. An entry that can never import (an unknown agent, a token_ref
// that is not a valid account name, or an auth the agent does not support)
// is skipped with a warning and counts as done. An entry whose secret could
// not be copied yet (a missing or empty LoadCredential file) is skipped with
// a warning and keeps the import open, so the next start tries again. The
// import is marked done when no entry keeps it open. Outside systemd, when CREDENTIALS_DIRECTORY is unset, it does
// nothing. Once marked done, the store is the source of truth and later
// starts change nothing.
func importConfigAgents(st *store.Store, secrets *creds.Dir, agents map[string]config.AgentConfig) error {
	if os.Getenv("CREDENTIALS_DIRECTORY") == "" {
		return nil
	}
	done, err := st.Imported(configAgentsImport)
	if err != nil || done {
		return err
	}

	keys := make([]string, 0, len(agents))
	for k := range agents {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	complete := true
	for _, key := range keys {
		ac := agents[key]
		name := key
		if name == "claude" {
			name = "claude-code"
		}
		ag, err := agent.Lookup(name)
		if err != nil {
			slog.Warn("import config agents: skipped agent", "agent", key, "error", err)
			continue
		}
		if err := st.AddAgent(name); err != nil && !errors.Is(err, store.ErrExists) {
			return err
		}
		if err := store.ValidateAccountName(ac.TokenRef); err != nil {
			slog.Warn("import config agents: skipped account", "agent", name, "error", err)
			continue
		}
		if _, err := ag.EnvVar(agent.AuthMethod(ac.Auth)); err != nil {
			slog.Warn("import config agents: skipped account", "agent", name, "account", ac.TokenRef, "error", err)
			continue
		}
		if err := importAccount(st, secrets, ac); err != nil {
			slog.Warn("import config agents: skipped account", "agent", name, "account", ac.TokenRef, "error", err)
			complete = false
			continue
		}
		if err := st.Attach(name, ac.TokenRef); err != nil {
			return err
		}
		slog.Info("import config agents: imported", "agent", name, "account", ac.TokenRef)
	}
	if !complete {
		slog.Warn("import config agents: not every entry was imported; the next start tries again")
		return nil
	}
	return st.MarkImported(configAgentsImport)
}

// importAccount saves the account named ac.TokenRef with its LoadCredential
// secret, unless the store already has an account of that name.
func importAccount(st *store.Store, secrets *creds.Dir, ac config.AgentConfig) error {
	if _, err := st.GetAccount(ac.TokenRef); err == nil {
		return nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	secret, ok, err := creds.Get(ac.TokenRef)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("no LoadCredential secret of this name; add the account with: agent-task accounts add")
	}
	if err := secrets.Write(ac.TokenRef, []byte(secret)); err != nil {
		return err
	}
	return st.PutAccount(store.Account{Name: ac.TokenRef, Auth: ac.Auth, SecretFile: ac.TokenRef}, false)
}

package store

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"time"
)

var ErrNotFound = errors.New("not found")

var ErrExists = errors.New("already exists")

const (
	AuthSubscription = "subscription"
	AuthAPIKey       = "api_key"
)

// AccountRef names an account attached to an agent and says how it
// authenticates.
type AccountRef struct {
	Name string `json:"name"`
	Auth string `json:"auth"`
}

// Agent is an enabled built-in agent adapter and the accounts attached to it.
type Agent struct {
	Name      string       `json:"name"`
	Accounts  []AccountRef `json:"accounts"`
	CreatedAt time.Time    `json:"created_at"`
}

// Account is an account with a model provider. SecretFile names the file in
// the private secrets directory that holds its secret; it never leaves the
// daemon. Agents lists the agents the account is attached to.
type Account struct {
	Name       string    `json:"name"`
	Auth       string    `json:"auth"`
	SecretFile string    `json:"-"`
	Agents     []string  `json:"agents"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

var accountNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

// ValidateAccountName checks that name is a usable account name. An account
// name is also its secret file name, so it must be a plain file name: letters,
// digits, '.', '_' and '-', starting with a letter or digit, at most 63
// characters.
func ValidateAccountName(name string) error {
	if !accountNameRE.MatchString(name) {
		return fmt.Errorf("invalid account name %q: use letters, digits, '.', '_' or '-', starting with a letter or digit, at most 63 characters", name)
	}
	return nil
}

// ValidateAuth checks that auth is a known auth method.
func ValidateAuth(auth string) error {
	if auth != AuthSubscription && auth != AuthAPIKey {
		return fmt.Errorf("auth must be %s or %s, got %q", AuthSubscription, AuthAPIKey, auth)
	}
	return nil
}

// AddAgent enables the agent name. It returns an error wrapping ErrExists
// when the agent is already enabled.
func (s *Store) AddAgent(name string) error {
	res, err := s.db.Exec(`INSERT INTO agents (name, created_at) VALUES (?, ?) ON CONFLICT(name) DO NOTHING`, name, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("add agent %q: %w", name, err)
	}
	return affectedOne(res, fmt.Errorf("agent %q: %w", name, ErrExists))
}

// RemoveAgent disables the agent name and detaches its accounts. The
// accounts stay. It returns an error wrapping ErrNotFound for an unknown
// agent.
func (s *Store) RemoveAgent(name string) error {
	res, err := s.db.Exec(`DELETE FROM agents WHERE name = ?`, name)
	if err != nil {
		return fmt.Errorf("remove agent %q: %w", name, err)
	}
	return affectedOne(res, fmt.Errorf("agent %q: %w", name, ErrNotFound))
}

// GetAgent returns the enabled agent name with its attached accounts, or an
// error wrapping ErrNotFound.
func (s *Store) GetAgent(name string) (Agent, error) {
	a := Agent{Name: name, Accounts: []AccountRef{}}
	err := s.db.QueryRow(`SELECT created_at FROM agents WHERE name = ?`, name).Scan(&a.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Agent{}, fmt.Errorf("agent %q: %w", name, ErrNotFound)
	}
	if err != nil {
		return Agent{}, fmt.Errorf("get agent %q: %w", name, err)
	}
	rows, err := s.db.Query(`
		SELECT a.name, a.auth FROM agent_accounts l
		JOIN accounts a ON a.name = l.account
		WHERE l.agent = ? ORDER BY a.name`, name)
	if err != nil {
		return Agent{}, fmt.Errorf("query accounts of agent %q: %w", name, err)
	}
	defer rows.Close()
	for rows.Next() {
		var ref AccountRef
		if err := rows.Scan(&ref.Name, &ref.Auth); err != nil {
			return Agent{}, fmt.Errorf("scan account of agent %q: %w", name, err)
		}
		a.Accounts = append(a.Accounts, ref)
	}
	if err := rows.Err(); err != nil {
		return Agent{}, fmt.Errorf("iterate accounts of agent %q: %w", name, err)
	}
	return a, nil
}

// ListAgents returns every enabled agent with its accounts, ordered by name.
func (s *Store) ListAgents() ([]Agent, error) {
	names, err := s.names(`SELECT name FROM agents ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list agents: %w", err)
	}
	agents := []Agent{}
	for _, name := range names {
		a, err := s.GetAgent(name)
		if err != nil {
			return nil, err
		}
		agents = append(agents, a)
	}
	return agents, nil
}

// PutAccount saves a. With replace false it returns an error wrapping
// ErrExists when the account already exists; with replace true it updates the
// auth method and secret file of an existing account and keeps its agents.
func (s *Store) PutAccount(a Account, replace bool) error {
	now := time.Now().UTC()
	conflict := `DO NOTHING`
	if replace {
		conflict = `DO UPDATE SET auth = excluded.auth, secret_file = excluded.secret_file, updated_at = excluded.updated_at`
	}
	res, err := s.db.Exec(`INSERT INTO accounts (name, auth, secret_file, created_at, updated_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(name) `+conflict, a.Name, a.Auth, a.SecretFile, now, now)
	if err != nil {
		return fmt.Errorf("put account %q: %w", a.Name, err)
	}
	return affectedOne(res, fmt.Errorf("account %q: %w", a.Name, ErrExists))
}

// GetAccount returns the account name with the agents it is attached to, or
// an error wrapping ErrNotFound.
func (s *Store) GetAccount(name string) (Account, error) {
	var a Account
	err := s.db.QueryRow(`SELECT name, auth, secret_file, created_at, updated_at FROM accounts WHERE name = ?`, name).
		Scan(&a.Name, &a.Auth, &a.SecretFile, &a.CreatedAt, &a.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Account{}, fmt.Errorf("account %q: %w", name, ErrNotFound)
	}
	if err != nil {
		return Account{}, fmt.Errorf("get account %q: %w", name, err)
	}
	a.Agents, err = s.names(`SELECT agent FROM agent_accounts WHERE account = ? ORDER BY agent`, name)
	if err != nil {
		return Account{}, fmt.Errorf("agents of account %q: %w", name, err)
	}
	return a, nil
}

// ListAccounts returns every account, ordered by name.
func (s *Store) ListAccounts() ([]Account, error) {
	names, err := s.names(`SELECT name FROM accounts ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list accounts: %w", err)
	}
	accounts := []Account{}
	for _, name := range names {
		a, err := s.GetAccount(name)
		if err != nil {
			return nil, err
		}
		accounts = append(accounts, a)
	}
	return accounts, nil
}

// RemoveAccount deletes the account name and detaches it from every agent.
// It returns an error wrapping ErrNotFound for an unknown account.
func (s *Store) RemoveAccount(name string) error {
	res, err := s.db.Exec(`DELETE FROM accounts WHERE name = ?`, name)
	if err != nil {
		return fmt.Errorf("remove account %q: %w", name, err)
	}
	return affectedOne(res, fmt.Errorf("account %q: %w", name, ErrNotFound))
}

// Attach links account to agent. Both must exist. Attaching a linked pair
// again changes nothing.
func (s *Store) Attach(agent, account string) error {
	if _, err := s.db.Exec(`INSERT INTO agent_accounts (agent, account) VALUES (?, ?) ON CONFLICT DO NOTHING`, agent, account); err != nil {
		return fmt.Errorf("attach account %q to agent %q: %w", account, agent, err)
	}
	return nil
}

// Detach removes the link between account and agent. It returns an error
// wrapping ErrNotFound when they are not linked.
func (s *Store) Detach(agent, account string) error {
	res, err := s.db.Exec(`DELETE FROM agent_accounts WHERE agent = ? AND account = ?`, agent, account)
	if err != nil {
		return fmt.Errorf("detach account %q from agent %q: %w", account, agent, err)
	}
	return affectedOne(res, fmt.Errorf("account %q is not attached to agent %q: %w", account, agent, ErrNotFound))
}

// Imported reports whether the one-time import name already ran.
func (s *Store) Imported(name string) (bool, error) {
	var exists bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM imports WHERE name = ?)`, name).Scan(&exists); err != nil {
		return false, fmt.Errorf("check import %q: %w", name, err)
	}
	return exists, nil
}

// MarkImported records that the one-time import name ran.
func (s *Store) MarkImported(name string) error {
	if _, err := s.db.Exec(`INSERT INTO imports (name, applied_at) VALUES (?, ?) ON CONFLICT DO NOTHING`, name, time.Now().UTC()); err != nil {
		return fmt.Errorf("mark import %q: %w", name, err)
	}
	return nil
}

// affectedOne returns nil when res changed at least one row, noneMatch when
// it changed none, and an error when the row count cannot be read.
func affectedOne(res sql.Result, noneMatch error) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected: %w", err)
	}
	if n == 0 {
		return noneMatch
	}
	return nil
}

// names runs a query that selects one text column and returns its values.
func (s *Store) names(query string, args ...any) ([]string, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

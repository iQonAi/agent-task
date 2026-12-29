package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/iQonAi/agent-task/internal/agent"
	"github.com/iQonAi/agent-task/internal/store"
)

var errNoSecrets = errors.New("account changes are not available on this server")

// AddAgentRequest is the body of POST /v1/agents.
type AddAgentRequest struct {
	Name string `json:"name"`
}

// AttachRequest is the body of POST /v1/agents/{name}/accounts.
type AttachRequest struct {
	Account string `json:"account"`
}

// AddAccountRequest is the body of POST /v1/accounts. Secret is the only
// field that carries a secret; no answer ever echoes it. Replace lets the
// request change an account that already exists.
type AddAccountRequest struct {
	Name    string `json:"name"`
	Auth    string `json:"auth"`
	Secret  string `json:"secret"`
	Replace bool   `json:"replace,omitempty"`
}

// AccountTest is the answer of POST /v1/accounts/{name}/test. OK is true
// when every check passed.
type AccountTest struct {
	Name   string         `json:"name"`
	OK     bool           `json:"ok"`
	Checks []AccountCheck `json:"checks"`
}

// AccountCheck is the result of one account check. Check is secret_file,
// attached, or agent_auth.
type AccountCheck struct {
	Check   string `json:"check"`
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

func (s *Server) handleAgents(w http.ResponseWriter, r *http.Request) {
	agents, err := s.store.ListAgents()
	if err != nil {
		writeError(w, errorStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, agents)
}

func (s *Server) handleAgent(w http.ResponseWriter, r *http.Request) {
	a, err := s.store.GetAgent(r.PathValue("name"))
	if err != nil {
		writeError(w, errorStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

// handleAddAgent enables a built-in agent adapter.
func (s *Server) handleAddAgent(w http.ResponseWriter, r *http.Request) {
	var req AddAgentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if _, err := agent.Lookup(req.Name); err != nil {
		writeError(w, http.StatusBadRequest, &ValidationError{Field: "name", Message: err.Error()})
		return
	}
	if err := s.store.AddAgent(req.Name); err != nil {
		writeError(w, errorStatus(err), err)
		return
	}
	s.writeAgent(w, http.StatusCreated, req.Name)
}

func (s *Server) handleRemoveAgent(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	a, err := s.store.GetAgent(name)
	if err != nil {
		writeError(w, errorStatus(err), err)
		return
	}
	if err := s.store.RemoveAgent(name); err != nil {
		writeError(w, errorStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

// handleAttach attaches an account to an agent. The agent must support the
// account's auth method.
func (s *Server) handleAttach(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var req AttachRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if _, err := s.store.GetAgent(name); err != nil {
		writeError(w, errorStatus(err), err)
		return
	}
	acct, err := s.store.GetAccount(req.Account)
	if err != nil {
		writeError(w, errorStatus(err), err)
		return
	}
	if err := supportsAuth(name, acct.Auth); err != nil {
		writeError(w, http.StatusBadRequest, &ValidationError{Field: "account", Message: err.Error()})
		return
	}
	if err := s.store.Attach(name, acct.Name); err != nil {
		writeError(w, errorStatus(err), err)
		return
	}
	s.writeAgent(w, http.StatusOK, name)
}

func (s *Server) handleDetach(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := s.store.Detach(name, r.PathValue("account")); err != nil {
		writeError(w, errorStatus(err), err)
		return
	}
	s.writeAgent(w, http.StatusOK, name)
}

// writeAgent answers with the agent name as the store now holds it.
func (s *Server) writeAgent(w http.ResponseWriter, status int, name string) {
	a, err := s.store.GetAgent(name)
	if err != nil {
		writeError(w, errorStatus(err), err)
		return
	}
	writeJSON(w, status, a)
}

func (s *Server) handleAccounts(w http.ResponseWriter, r *http.Request) {
	accounts, err := s.store.ListAccounts()
	if err != nil {
		writeError(w, errorStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, accounts)
}

// handleAddAccount saves an account and writes its secret to the private
// secrets directory. It holds accountsMu from the existence check to the
// save, and removes the secret file again when a new account cannot be
// saved. Each task reads its account secret when it starts running, so a
// task that starts running after this answer, queued tasks included, uses
// the new secret; a task already running keeps the secret it started with.
func (s *Server) handleAddAccount(w http.ResponseWriter, r *http.Request) {
	if s.secrets == nil {
		writeError(w, http.StatusServiceUnavailable, errNoSecrets)
		return
	}
	var req AddAccountRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, errors.New("request body is not a valid account request"))
		return
	}
	if err := store.ValidateAccountName(req.Name); err != nil {
		writeError(w, http.StatusBadRequest, &ValidationError{Field: "name", Message: err.Error()})
		return
	}
	if err := store.ValidateAuth(req.Auth); err != nil {
		writeError(w, http.StatusBadRequest, &ValidationError{Field: "auth", Message: err.Error()})
		return
	}
	secret := strings.TrimSpace(req.Secret)
	if secret == "" {
		writeError(w, http.StatusBadRequest, &ValidationError{Field: "secret", Message: "secret is empty"})
		return
	}

	s.accountsMu.Lock()
	defer s.accountsMu.Unlock()
	status := http.StatusCreated
	existing, err := s.store.GetAccount(req.Name)
	switch {
	case err == nil && !req.Replace:
		writeError(w, http.StatusConflict, &ConflictError{Message: fmt.Sprintf("account %q already exists; pass replace to change it", req.Name)})
		return
	case err == nil:
		status = http.StatusOK
		for _, agentName := range existing.Agents {
			if err := supportsAuth(agentName, req.Auth); err != nil {
				writeError(w, http.StatusBadRequest, &ValidationError{Field: "auth", Message: err.Error()})
				return
			}
		}
	case !errors.Is(err, store.ErrNotFound):
		writeError(w, errorStatus(err), err)
		return
	}

	if err := s.secrets.Write(req.Name, []byte(secret)); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := s.store.PutAccount(store.Account{Name: req.Name, Auth: req.Auth, SecretFile: req.Name}, req.Replace); err != nil {
		if status == http.StatusCreated {
			if rerr := s.secrets.Remove(req.Name); rerr != nil {
				err = fmt.Errorf("%w (and removing its secret file failed: %v)", err, rerr)
			}
		}
		writeError(w, errorStatus(err), err)
		return
	}
	acct, err := s.store.GetAccount(req.Name)
	if err != nil {
		writeError(w, errorStatus(err), err)
		return
	}
	writeJSON(w, status, acct)
}

// handleRemoveAccount deletes an account, detaches it from every agent, and
// deletes its secret file. It answers with the account as it was.
func (s *Server) handleRemoveAccount(w http.ResponseWriter, r *http.Request) {
	if s.secrets == nil {
		writeError(w, http.StatusServiceUnavailable, errNoSecrets)
		return
	}
	s.accountsMu.Lock()
	defer s.accountsMu.Unlock()
	acct, err := s.store.GetAccount(r.PathValue("name"))
	if err != nil {
		writeError(w, errorStatus(err), err)
		return
	}
	if err := s.store.RemoveAccount(acct.Name); err != nil {
		writeError(w, errorStatus(err), err)
		return
	}
	if err := s.secrets.Remove(acct.SecretFile); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, acct)
}

// handleTestAccount checks that a task could use the account: its secret
// file is present, private and not empty, it is attached to an agent, and
// each attached agent supports its auth method. It does not call the
// provider.
func (s *Server) handleTestAccount(w http.ResponseWriter, r *http.Request) {
	if s.secrets == nil {
		writeError(w, http.StatusServiceUnavailable, errNoSecrets)
		return
	}
	acct, err := s.store.GetAccount(r.PathValue("name"))
	if err != nil {
		writeError(w, errorStatus(err), err)
		return
	}
	result := AccountTest{Name: acct.Name, OK: true, Checks: []AccountCheck{}}
	add := func(check string, err error, okMessage string) {
		c := AccountCheck{Check: check, OK: err == nil, Message: okMessage}
		if err != nil {
			c.Message = err.Error()
			result.OK = false
		}
		result.Checks = append(result.Checks, c)
	}
	add("secret_file", s.secrets.Check(acct.SecretFile), "secret file is present, private and not empty")
	if len(acct.Agents) == 0 {
		add("attached", fmt.Errorf("account %q is not attached to any agent; attach it with agents attach", acct.Name), "")
	}
	for _, agentName := range acct.Agents {
		add("agent_auth", supportsAuth(agentName, acct.Auth), fmt.Sprintf("agent %q supports auth %s", agentName, acct.Auth))
	}
	writeJSON(w, http.StatusOK, result)
}

// supportsAuth returns an error unless the built-in agent agentName can
// authenticate with auth.
func supportsAuth(agentName, auth string) error {
	ag, err := agent.Lookup(agentName)
	if err != nil {
		return err
	}
	if _, err := ag.EnvVar(agent.AuthMethod(auth)); err != nil {
		return fmt.Errorf("agent %q cannot use auth %s: %v", agentName, auth, err)
	}
	return nil
}

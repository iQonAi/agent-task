package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/iQonAi/agent-task/internal/api"
	"github.com/iQonAi/agent-task/internal/store"
)

const requestTimeout = 10 * time.Second

// thin http client bound to one socket
type Client struct {
	http   *http.Client
	socket string
}

func New(socketPath string) *Client {
	return &Client{
		socket: socketPath,
		http: &http.Client{
			Timeout: requestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
			Transport: &http.Transport{
				// ignore what ever the host URL names and always dial the socket
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
				},
			},
		},
	}
}

func (c *Client) Repos() ([]store.Repo, error) {
	var repos []store.Repo
	err := c.get("/v1/repos", &repos)
	return repos, err
}

func (c *Client) Tasks() ([]store.Task, error) {
	var tasks []store.Task
	err := c.get("/v1/tasks", &tasks)
	return tasks, err
}

// Submit saves a task on the daemon and returns it. A task the daemon could
// not queue or start comes back in the failed state with a failure reason.
func (c *Client) Submit(repo, agent, task string, issue int) (store.Task, error) {
	body := map[string]any{"repo": repo, "agent": agent}
	if task != "" {
		body["task"] = task
	}
	if issue > 0 {
		body["issue"] = issue
	}
	var out store.Task
	err := c.post("/v1/tasks", body, &out)
	return out, err
}

// Cancel asks the daemon to cancel a queued or running task and returns the
// task.
func (c *Client) Cancel(taskID string) (store.Task, error) {
	var out store.Task
	err := c.post("/v1/tasks/"+url.PathEscape(taskID)+"/cancel", nil, &out)
	return out, err
}

// Task returns one task.
func (c *Client) Task(taskID string) (store.Task, error) {
	var out store.Task
	err := c.get("/v1/tasks/"+url.PathEscape(taskID), &out)
	return out, err
}

// Events returns a task's audit events, oldest first.
func (c *Client) Events(taskID string) ([]store.Event, error) {
	var out []store.Event
	err := c.get("/v1/tasks/"+url.PathEscape(taskID)+"/events", &out)
	return out, err
}

// Agents returns the enabled agents with their attached accounts.
func (c *Client) Agents() ([]store.Agent, error) {
	var out []store.Agent
	err := c.get("/v1/agents", &out)
	return out, err
}

// Agent returns one enabled agent.
func (c *Client) Agent(name string) (store.Agent, error) {
	var out store.Agent
	err := c.get("/v1/agents/"+url.PathEscape(name), &out)
	return out, err
}

// AddAgent enables the built-in agent name and returns it.
func (c *Client) AddAgent(name string) (store.Agent, error) {
	var out store.Agent
	err := c.post("/v1/agents", api.AddAgentRequest{Name: name}, &out)
	return out, err
}

// RemoveAgent disables the agent name and returns it as it was.
func (c *Client) RemoveAgent(name string) (store.Agent, error) {
	var out store.Agent
	err := c.do(http.MethodDelete, "/v1/agents/"+url.PathEscape(name), nil, &out)
	return out, err
}

// Attach attaches account to agent and returns the agent.
func (c *Client) Attach(agent, account string) (store.Agent, error) {
	var out store.Agent
	err := c.post("/v1/agents/"+url.PathEscape(agent)+"/accounts", api.AttachRequest{Account: account}, &out)
	return out, err
}

// Detach detaches account from agent and returns the agent.
func (c *Client) Detach(agent, account string) (store.Agent, error) {
	var out store.Agent
	err := c.do(http.MethodDelete, "/v1/agents/"+url.PathEscape(agent)+"/accounts/"+url.PathEscape(account), nil, &out)
	return out, err
}

// Accounts returns every account. No account carries its secret.
func (c *Client) Accounts() ([]store.Account, error) {
	var out []store.Account
	err := c.get("/v1/accounts", &out)
	return out, err
}

// AddAccount sends req to the daemon, which writes the secret, and returns
// the saved account without its secret.
func (c *Client) AddAccount(req api.AddAccountRequest) (store.Account, error) {
	var out store.Account
	err := c.post("/v1/accounts", req, &out)
	return out, err
}

// RemoveAccount deletes the account name and its secret and returns the
// account as it was.
func (c *Client) RemoveAccount(name string) (store.Account, error) {
	var out store.Account
	err := c.do(http.MethodDelete, "/v1/accounts/"+url.PathEscape(name), nil, &out)
	return out, err
}

// TestAccount runs the daemon's checks on the account name.
func (c *Client) TestAccount(name string) (api.AccountTest, error) {
	var out api.AccountTest
	err := c.post("/v1/accounts/"+url.PathEscape(name)+"/test", nil, &out)
	return out, err
}

// Error is an error answer (a non-2xx status) from the daemon, decoded from
// its JSON error body.
type Error struct {
	Status int
	api.ErrorDetail
}

func (e *Error) Error() string {
	return fmt.Sprintf("daemon returned %d (%s): %s", e.Status, e.Code, e.Message)
}

// UnreachableError means the client could not connect to the daemon socket.
type UnreachableError struct {
	Socket string
	Err    error
}

func (e *UnreachableError) Error() string {
	if errors.Is(e.Err, fs.ErrPermission) {
		return fmt.Sprintf("connect to daemon at %s: permission denied on the socket; check that your user is in the socket's group: %v", e.Socket, e.Err)
	}
	return fmt.Sprintf("connect to daemon at %s (is agent-taskd running?): %v", e.Socket, e.Err)
}

func (e *UnreachableError) Unwrap() error { return e.Err }

func (c *Client) get(path string, out any) error {
	return c.do(http.MethodGet, path, nil, out)
}

func (c *Client) post(path string, body, out any) error {
	return c.do(http.MethodPost, path, body, out)
}

// do sends one request and decodes a 2xx JSON answer into out (when out is
// not nil). A failed connect returns *UnreachableError; a non-2xx answer
// returns *Error.
func (c *Client) do(method, path string, body, out any) error {
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
	}
	req, err := http.NewRequest(method, "http://unix"+path, &buf)
	if err != nil {
		return fmt.Errorf("build %s %s request: %w", method, path, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		var opErr *net.OpError
		if errors.As(err, &opErr) && opErr.Op == "dial" {
			return &UnreachableError{Socket: c.socket, Err: err}
		}
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return decodeError(resp)
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return fmt.Errorf("decode %s response: %w", path, err)
		}
	}
	return nil
}

// decodeError turns a non-2xx answer into *Error. A body that is not an
// api.ErrorBody gives the code for the status and the status text as the
// message.
func decodeError(resp *http.Response) *Error {
	e := &Error{Status: resp.StatusCode, ErrorDetail: api.ErrorDetail{Code: api.CodeForStatus(resp.StatusCode)}}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		e.Message = fmt.Sprintf("%s (read error body: %v)", resp.Status, err)
		return e
	}
	var body api.ErrorBody
	if json.Unmarshal(raw, &body) == nil && body.Error.Code != "" {
		e.ErrorDetail = body.Error
		return e
	}
	e.Message = resp.Status
	return e
}

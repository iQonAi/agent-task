package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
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

// Submit enqueues a task on the daemon and returns the new task id.
func (c *Client) Submit(repo, agent, task string, issue int) (string, error) {
	body := map[string]any{"repo": repo, "agent": agent}
	if task != "" {
		body["task"] = task
	}
	if issue > 0 {
		body["issue"] = issue
	}
	var resp struct {
		TaskID string `json:"task_id"`
	}
	if err := c.post("/v1/tasks", body, &resp); err != nil {
		return "", err
	}
	return resp.TaskID, nil
}

// Cancel asks the daemon to cancel a running task.
func (c *Client) Cancel(taskID string) error {
	return c.post("/v1/tasks/"+url.PathEscape(taskID)+"/cancel", nil, nil)
}

// Status returns a task and its audit events.
func (c *Client) Status(taskID string) (task store.Task, events []store.Event, err error) {
	var out struct {
		Task   store.Task    `json:"task"`
		Events []store.Event `json:"events"`
	}
	err = c.get("/v1/tasks/"+url.PathEscape(taskID), &out)
	return out.Task, out.Events, err
}

// Error is an error answer (a non-2xx status) from the daemon, decoded from
// its JSON error body.
type Error struct {
	Status  int
	Code    string
	Message string
	Field   string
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

// decodeError turns a non-2xx answer into *Error. An older daemon's
// {"error":"<message>"} body gives that message. Any other body (for example
// a plain-text 404 from the router) becomes the message as text. In both
// cases the code is taken from the status.
func decodeError(resp *http.Response) *Error {
	e := &Error{Status: resp.StatusCode, Code: api.CodeForStatus(resp.StatusCode)}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		e.Message = fmt.Sprintf("%s (read error body: %v)", resp.Status, err)
		return e
	}
	var body api.ErrorBody
	if json.Unmarshal(raw, &body) == nil && body.Error.Code != "" {
		e.Code, e.Message, e.Field = body.Error.Code, body.Error.Message, body.Error.Field
		return e
	}
	var legacy struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &legacy) == nil && legacy.Error != "" {
		e.Message = legacy.Error
		return e
	}
	e.Message = strings.TrimSpace(string(raw))
	if e.Message == "" {
		e.Message = resp.Status
	}
	return e
}

# Agent-Task

Self-hosted platform for running coding agents (Claude Code, Pi) in isolated,
disposable containers. One task = one branch = one container; agents are
treated as untrusted code; a GitHub pull request is the only human approval
gate.

A single Go binary, `agent-task`, is both the always-on daemon (`serve`) and
the CLI you talk to it with, over a Unix socket. Design and planning live in
Notion and Linear.

> **Status:** single-user, self-hosted, under active development. Command
> flags and the socket protocol may still change between milestones.

## How it works

1. You run a task: a GitHub issue number or free-form text, against a repo
   registered in `config.yaml`. The daemon saves it and hands it back at once;
   the work happens in the background.
2. The daemon fetches the repo, creates a feature branch
   (`agent/<agent>/<slug>-<shortid>`), and copies a snapshot of the source
   into a disposable rootless-Podman container — the container never sees the
   real `.git` or a GitHub token.
3. The agent (Claude Code or Pi) runs non-interactively inside the container
   and commits its changes locally.
4. The host extracts the commits as a `git bundle`, applies them onto the
   feature branch, pushes with a repo-scoped token, and opens a PR.
5. You review and merge the PR — agents never merge or push directly.

## Requirements

- **Go** 1.26+ (to build `agent-task`)
- **Linux** with rootless Podman configured (subuid/subgid ranges, unprivileged
  user namespaces) — see `docs/runbook/0001-agent-task-vm.md` for a worked
  example of provisioning a host
- The **agent base image** built from `images/base/Dockerfile` (Node/TS + Bun,
  Go, Python 3, and the agent CLIs) — see `images/README.md`
- A GitHub **personal access token** (repo-scoped) if you want issue fetch,
  push, and PR creation
- A model credential for whichever agent you run: a Claude subscription token
  (from `claude setup-token`) or an Anthropic API key for Claude Code; an
  Anthropic API key for Pi. You add it with `agent-task accounts add` (see
  [Agents and accounts](#agents-and-accounts))

## Install

Build the binary from source:

```bash
git clone https://github.com/iQonAi/agent-task.git
cd agent-task
go build -o agent-task ./cmd/agent-task
sudo install -m 0755 agent-task /usr/local/bin/agent-task
```

Run the test suite:

```bash
go test ./...
```

Build the agent base image (rootless, as the container-runner user — see
`images/README.md` for the full command and the smoke-test gate it runs):

```bash
cd images/base
sudo -u agentbox env HOME=/home/agentbox XDG_RUNTIME_DIR=/run/user/999 \
  podman build --dns 9.9.9.9 -t agent-task-base:dev .
```

The `sudo -u agentbox env …` prefix matters: the image must land in the
container-runner user's rootless storage, or the daemon's podman cannot see
it and tasks fail at container create. On a dev machine where you run podman
as yourself, a plain `podman build` is fine.

### Running the daemon as a systemd service

`deploy/systemd/agent-taskd.service` is the reference unit: a Unix-socket-only
daemon (no TCP), repo GitHub tokens delivered via `LoadCredential`, state in
`/var/lib/agent-task`. Account secrets (model tokens and keys) live in
`/var/lib/agent-task/secrets`, which only the service user can read (directory
`0700`, files `0600`). It expects:

- the binary at `/usr/local/bin/agent-task`
- a config at `/etc/agent-task/config.yaml`
- credential files under `/etc/agent-task/credentials/` matching each repo
  `token_ref` in the config (repo-scoped GitHub tokens)
- an `agent-taskd` service user and an `agentwork` group shared with the
  container-runner user

```bash
sudo mkdir -p /etc/agent-task/credentials
sudo cp config.example.yaml /etc/agent-task/config.yaml   # then edit it
sudo cp deploy/systemd/agent-taskd.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now agent-taskd
```

See `docs/runbook/0001-agent-task-vm.md` for the full host setup (Podman, the
egress deny-list, credential provisioning).

## Configuration

`config.yaml` registers the repos the daemon is allowed to act on (the
registry doubles as the security allowlist — a task can only target a repo
listed here). Agents and accounts are not in the config; you add them with the
CLI (see [Agents and accounts](#agents-and-accounts)). Copy
`config.example.yaml` and edit:

```yaml
socket_path: /run/agent-task/agent-task.sock
data_dir: /var/lib/agent-task

limits:
  max_concurrent: 2
  task_timeout: 30m

repos:
  - name: agent-task
    owner: iQonAi
    repo: agent-task
    default_branch: main
    token_ref: gh-token-agent-task     # LoadCredential secret name, not the token itself

image: localhost/agent-task-base:dev
podman: podman                    # dev; production uses the cross-user wrapper:
                                  #   "sudo -u agentbox /usr/local/sbin/agentbox-podman"
                                  # (the sudoers NOPASSWD rule matches only that path)
```

An older config can still hold an `agents:` block (each entry names an `auth`
and a LoadCredential `token_ref`). On its first start with the new store, the
daemon imports each entry once: `claude` becomes `claude-code`, and the
LoadCredential secret becomes an attached account named after its
`token_ref`. After that the daemon ignores the block, and you can delete it.

## Agents and accounts

An **agent** is a built-in coding-agent adapter that the daemon can run:
`claude-code` (Claude Code) or `pi` (Pi). An **account** is one credential
with a model provider: a subscription token or an API key. A task runs with
the one account attached to its agent. All of these commands talk to the
daemon, which applies each change at once. The daemon does not restart, so
running tasks keep running. A task looks up its agent's account and reads the
secret when it starts running, not when it is queued. So a task that is still
in the queue uses the account as it is when it starts: a replaced secret is
used, and a removed or detached account makes the task fail at start. A task
that is already running keeps the secret it started with.

```bash
# enable a built-in agent
agent-task agents add claude-code

# save an account; the secret comes from a file, or from stdin with -
agent-task accounts add --auth subscription --token-file ~/.claude-token claude-sub
printf '%s' "$KEY" | agent-task accounts add --auth api_key --token-file - anthropic-key

# let the agent use the account, then check it
agent-task agents attach claude-code claude-sub
agent-task accounts test claude-sub

# list and inspect (names and auth methods only, never secrets)
agent-task agents list
agent-task agents get claude-code
agent-task accounts list

# change a secret, or undo
agent-task accounts add --auth subscription --replace --token-file ~/.claude-token claude-sub
agent-task agents detach claude-code claude-sub
agent-task accounts remove claude-sub
agent-task agents remove claude-code
```

- No flag takes a secret as its value, so a secret never shows in shell
  history or the process list. `--token-file PATH` reads a file, and
  `--token-file -` reads stdin. The CLI reads stdin only for `-`.
- A missing or empty secret exits `2`. With `--guided` or `--human` on a real
  terminal, a missing `--token-file` gives a hidden prompt instead.
- No command prints a secret. The daemon writes each secret to its private
  secrets directory and reads it when a task starts running.
- Claude Code takes `subscription` or `api_key`; Pi takes `api_key` only.
  `attach` refuses an account whose auth method the agent cannot use.
- `run` does not take an account yet, so an agent with more than one attached
  account is bad input for `run`; detach all but one.
- `accounts test` checks that the secret file is present, private and not
  empty, and that each attached agent can use the account's auth method. It
  does not call the provider. It exits `1` when a check fails.

## Usage

### Via the daemon (`serve` + CLI)

Start the daemon (reads `/etc/agent-task/config.yaml` by default, or
`--config PATH`):

```bash
agent-task serve --config /etc/agent-task/config.yaml
```

From another shell on the same host (the daemon listens on a Unix socket only —
no TCP; for remote use, SSH to the host over Tailscale and run the CLI there,
per the runbook), run and track tasks:

```bash
# list repos registered in the config
agent-task repos

# queue a task against a GitHub issue
agent-task run --repo agent-task --agent claude-code --issue 40
# -> prints the task at once: {"id":"...","state":"queued",...}

# or queue free-form work instead of an issue
agent-task run --repo agent-task --agent claude-code --task "Add a --verbose flag to ls"

# list tasks
agent-task ls

# show a task's state, and why it failed if it did
agent-task status <task-id>

# show a task's audit events (state changes, phases, container and PR actions)
agent-task events <task-id>

# cancel a queued or running task
agent-task cancel <task-id>
```

`run` checks the agent and the repo, saves the task, and prints it. The
daemon then queues and runs it in the background. If the daemon cannot queue
or start the task (for example, the queue is full), the task ends `failed`
and its `failure_reason` says why; `run` itself does not fail.

A task is in one of these states: `queued` (saved, waiting for a worker),
`running`, or one of the final states `succeeded`, `failed`, `cancelled` and
`timed_out` (it ran longer than `limits.task_timeout`). A task that did not
succeed has a `failure_reason`. `cancel` prints the task; cancelling a task
that has already ended is an error with code `conflict`.

Every command prints JSON on stdout by default, so a script or agent can
parse it; add `--human` anywhere on the command line (before any `--`) for
readable text. Only the exact spelling `--human` counts; `-human` or
`--human=true` reach the command and fail as an unknown flag (exit 2). The
flag is reserved: no command uses the name for anything else. A failed
command prints `{"error":{"code":"...","message":"...","field":"..."}}` on
stderr (`field` is optional); with `--human` it prints one
`agent-task: ...` line instead. The exit code says what happened:

| Exit | Meaning | Error codes |
| ---- | ------- | ----------- |
| `0` | worked | |
| `1` | `status` or `run`: the task failed; `repos doctor` or `accounts test`: a check failed (stdout lists which) | `task_failed`, `checks_failed` |
| `2` | bad input: a bad flag or argument, an unknown task ID, or the daemon rejected the request (3xx or 4xx) | `bad_input`, `not_found`, `conflict`, `method_not_allowed` |
| `3` | the daemon socket could not be reached, or the user has no permission on it | `daemon_unreachable` |
| `4` | `status` or `run`: the task was cancelled or timed out | `task_cancelled`, `task_timed_out` |
| `5` | internal error, including a daemon 5xx answer. `unavailable`: the daemon cannot take requests. `internal`: a bug or a host problem | `unavailable`, `internal` |

`status` and `run` print the task JSON on stdout for exits 0, 1 and 4. A
queued, running or succeeded task exits 0.

`creds set` is for repo GitHub tokens only, and it restarts the daemon. It
exits 0 when it writes the credential but skips the daemon restart (tasks are
running, or the check was inconclusive). Its JSON then has
`"restart":{"status":"skipped","reason":"..."}`; rerun with `--force` or
restart the daemon by hand.

The client commands (`repos`, `agents`, `accounts`, `ls`, `run`, `status`,
`events`, `cancel`)
accept `--socket PATH` to point at a non-default socket (default:
`/run/agent-task/agent-task.sock`); `serve` takes its socket from the
config's `socket_path`.

Run `agent-task` with no arguments for the full command summary.

## Repository layout

`cmd/agent-task` holds the binary's entry point. The packages live under
`internal/` (`internal/controller`, `internal/runner`, `internal/agent`,
`internal/github`, `internal/store`, …).

## Further reading

- `docs/runbook/0001-agent-task-vm.md` — operator runbook for provisioning a host
- `docs/runbook/0002-add-a-repo.md` — how to add a repository and its credentials
- `images/README.md` — agent base image contents and build/update process

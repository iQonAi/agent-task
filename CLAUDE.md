# agent-task

## Project: Agent-Task

Self-hosted platform for running coding agents in isolated, disposable execution
environments. One task = one branch = one container; agents are treated as
untrusted code; pull requests are the only human approval gate. Single-user V1.

Design and planning live in Notion and Linear (Linear team `IQONAI`, project
`iQonAi: agent-task`); runbooks live in `docs/runbook/`.

Status: milestones M0–M5 and the M6 Pi adapter have shipped.

Key approved decisions:

- **Language:** Go (single static binary `agent-task`, `serve` runs the daemon).
- **Architecture:** always-on daemon + thin CLI over a Unix socket (no TCP).
- **Isolation:** Podman on its default runtime (gVisor is planned, not used yet); the untrusted container shares **no git
  repo and no GitHub token** with the host — source is copied in, commits come out
  as a `git bundle` the host applies onto an `agent/*` feature branch.
- **GitHub:** token is host-only; host pushes the branch and opens the PR.
- **Runtime stack in the agent image:** Node/TS + Bun, Go, Python 3.
- **Agents:** Claude Code, then Pi (Codex deferred).
- **Persistence:** SQLite.

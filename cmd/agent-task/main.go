package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/iQonAi/agent-task/internal/agent"
	"github.com/iQonAi/agent-task/internal/client"
	"github.com/iQonAi/agent-task/internal/config"
	"github.com/iQonAi/agent-task/internal/controller"
	"github.com/iQonAi/agent-task/internal/creds"
	"github.com/iQonAi/agent-task/internal/daemon"
	"github.com/iQonAi/agent-task/internal/github"
	"github.com/iQonAi/agent-task/internal/prompt"
	"github.com/iQonAi/agent-task/internal/repo"
	"github.com/iQonAi/agent-task/internal/runner"
	"github.com/iQonAi/agent-task/internal/store"
	"github.com/iQonAi/agent-task/internal/unitfile"
)

const defaultConfigPath = "/etc/agent-task/config.yaml"

// defaultCredentialsDir is the host-side source directory for systemd
// LoadCredential (D3): a file here becomes available inside the daemon's
// runtime CREDENTIALS_DIRECTORY once the unit is (re)started.
const defaultCredentialsDir = "/etc/agent-task/credentials"

// defaultUnitPath is the installed systemd unit that systemd actually loads
// (README.md, docs/runbook/0001-agent-task-vm.md): the operator copies
// deploy/systemd/agent-taskd.service here on install/upgrade. This command
// edits the installed copy, never the repo's versioned reference copy.
const defaultUnitPath = "/etc/systemd/system/agent-taskd.service"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run executes one CLI call and returns its exit code. args excludes the
// program name. The default output is JSON; see splitHuman for --human.
func run(args []string, stdout, stderr io.Writer) int {
	o := &output{stdout: stdout, stderr: stderr}
	human, rest, err := splitHuman(args)
	if err != nil {
		return o.fail(err)
	}
	o.human = human
	if len(rest) == 0 {
		if o.human {
			usage(stderr)
		}
		return o.fail(badInput("", "missing command (run agent-task --human for usage)"))
	}

	switch rest[0] {
	case "serve":
		err = runServe(o, rest[1:])
	case "repos":
		err = runRepos(o, rest[1:])
	case "creds":
		err = runCreds(o, rest[1:])
	case "ls":
		err = runLs(o, rest[1:])
	case "run":
		err = runRun(o, rest[1:])
	case "submit":
		err = runSubmit(o, rest[1:])
	case "cancel":
		err = runCancel(o, rest[1:])
	case "status":
		err = runStatus(o, rest[1:])
	default:
		if o.human {
			usage(stderr)
		}
		err = badInput("", "unknown command %q", rest[0])
	}

	if err == nil || errors.Is(err, flag.ErrHelp) {
		return exitOK
	}
	return o.fail(err)
}

// splitHuman takes the reserved --human flag out of args, anywhere before a
// "--" argument, and returns the remaining args. --human and -human mean
// true; --human=true and --human=false set it explicitly. Args after "--"
// are kept as given.
func splitHuman(args []string) (human bool, rest []string, err error) {
	for i, a := range args {
		if a == "--" {
			return human, append(rest, args[i:]...), nil
		}
		name, value, hasValue := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(a, "-"), "-"), "=")
		if !strings.HasPrefix(a, "-") || name != "human" {
			rest = append(rest, a)
			continue
		}
		switch {
		case !hasValue, value == "true":
			human = true
		case value == "false":
			human = false
		default:
			return false, nil, badInput("human", "--human takes true or false, got %q", value)
		}
	}
	return human, rest, nil
}

// usage writes the command summary to w.
func usage(w io.Writer) {
	fmt.Fprint(w, `agent-task - coding agent orchestrator

Output is JSON by default; add --human anywhere (before any --) for readable
text. --human is reserved: no command uses it for anything else.
Exit codes: 0 worked, 2 bad input, 3 daemon not reachable, 5 internal error.

usage:
	agent-task serve [--config PATH]	start the daemon (Unix socket)
	agent-task repos [list] [--socket PATH]	list registered repositories
	agent-task repos add (--url URL | --owner O --repo R) --name NAME [--default-branch B] [--token-ref REF] [--dry-run]	register a repo in config.yaml
	agent-task repos remove NAME [--yes]	remove a repo from config.yaml
	agent-task repos doctor [NAME]	check credential file, unit wiring, and live GitHub access per repo
	agent-task creds set REF [--from-file PATH] [--force]	write a credential and wire it into the systemd unit
	agent-task creds list [--config PATH]	show configured credential refs and their status
	agent-task ls [--socket PATH]	list tasks
	agent-task run --task TEXT --repo-url URL [--agent claude]	run an agent task locally (M3)
	agent-task submit --repo NAME --agent NAME (--task TEXT | --issue N)	queue a task on the daemon
	agent-task cancel ID [--socket PATH]	cancel a running task
	agent-task status ID [--socket PATH]	show a task's state + events
`)
}

// loadConfig loads the config.yaml the caller named with --config. A file
// that cannot be read or parsed is an input error on the config field.
func loadConfig(path string) (*config.Config, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return nil, badInput("config", "%v", err)
	}
	return cfg, nil
}

// readUnitText reads the systemd unit the caller named with --unit-file,
// plus its drop-ins. A unit that cannot be read is an input error on the
// unit-file field.
func readUnitText(path string) (string, error) {
	text, err := unitfile.EffectiveText(path)
	if err != nil {
		return "", badInput("unit-file", "%v", err)
	}
	return text, nil
}

// githubRefRE matches a GitHub repo URL in https:// or git@ (SSH) form, for
// `repos add --url`.
var githubRefRE = regexp.MustCompile(`^(?:https://github\.com/|git@github\.com:)([^/]+)/([^/]+?)(\.git)?/?$`)

// parseGitHubRef parses a GitHub repo URL into its owner and repo name.
func parseGitHubRef(s string) (owner, repo string, err error) {
	m := githubRefRE.FindStringSubmatch(s)
	if m == nil {
		return "", "", fmt.Errorf("not a recognized GitHub URL: %q", s)
	}
	return m[1], m[2], nil
}

// runSubmit queues a task on the daemon over the socket.
func runSubmit(o *output, args []string) error {
	fs := newFlagSet("submit")
	socket := fs.String("socket", config.DefaultSocketPath, "daemon socket path")
	repoName := fs.String("repo", "", "registered repo name")
	agentName := fs.String("agent", "claude", "agent adapter: claude|pi|mock")
	taskText := fs.String("task", "", "free-form task text")
	issueNum := fs.Int("issue", 0, "GitHub issue number")
	if err := o.parseFlagsOnly(fs, args); err != nil {
		return err
	}
	if *repoName == "" {
		return badInput("repo", "--repo is required")
	}
	if (*taskText == "") == (*issueNum == 0) {
		return badInput("task", "exactly one of --task or --issue is required")
	}
	id, err := client.New(*socket).Submit(*repoName, *agentName, *taskText, *issueNum)
	if err != nil {
		return err
	}
	return o.emit(map[string]string{"task_id": id}, func(w io.Writer) error {
		_, err := fmt.Fprintln(w, id)
		return err
	})
}

// runCancel cancels a running task by id.
func runCancel(o *output, args []string) error {
	fs := newFlagSet("cancel")
	socket := fs.String("socket", config.DefaultSocketPath, "daemon socket path")
	if err := o.parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return badInput("id", "usage: agent-task cancel <id>")
	}
	id := fs.Arg(0)
	if err := client.New(*socket).Cancel(id); err != nil {
		return err
	}
	return o.emit(map[string]string{"task_id": id, "status": "cancelling"}, func(w io.Writer) error {
		_, err := fmt.Fprintln(w, "cancelling", id)
		return err
	})
}

// statusResult is the output of the status command.
type statusResult struct {
	Task   store.Task    `json:"task"`
	Events []store.Event `json:"events"`
}

// runStatus shows a task's state and audit events.
func runStatus(o *output, args []string) error {
	fs := newFlagSet("status")
	socket := fs.String("socket", config.DefaultSocketPath, "daemon socket path")
	if err := o.parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return badInput("id", "usage: agent-task status <id>")
	}
	task, events, err := client.New(*socket).Status(fs.Arg(0))
	if err != nil {
		return err
	}
	if events == nil {
		events = []store.Event{}
	}
	return o.emit(statusResult{Task: task, Events: events}, func(w io.Writer) error {
		fmt.Fprintf(w, "id:     %s\nstate:  %s\nsource: %s\n\nevents:\n", task.ID, task.State, task.Source)
		for _, e := range events {
			fmt.Fprintf(w, "  %s  %-8s %s\n", e.TS.Format(time.RFC3339), e.Type, e.Message)
		}
		return nil
	})
}

// runResult is the output of the run command.
type runResult struct {
	TaskID    string        `json:"task_id"`
	State     string        `json:"state"`
	Error     string        `json:"error,omitempty"`
	Commits   int           `json:"commits"`
	ExitCode  int           `json:"exit_code"`
	Branch    string        `json:"branch"`
	Worktree  string        `json:"worktree"`
	PRURL     string        `json:"pr_url,omitempty"`
	Artifacts []runArtifact `json:"artifacts"`
}

// runArtifact is one artifact file in a runResult.
type runArtifact struct {
	Kind string `json:"kind"`
	Path string `json:"path"`
}

// newRunResult builds the run command's output from a controller outcome.
func newRunResult(taskID string, out controller.Outcome) runResult {
	r := runResult{
		TaskID: taskID, State: out.State, Error: out.Error, Commits: out.Commits,
		ExitCode: out.ExitCode, Branch: out.Branch, Worktree: out.Worktree, PRURL: out.PRURL,
		Artifacts: []runArtifact{},
	}
	for _, a := range out.Artifacts {
		r.Artifacts = append(r.Artifacts, runArtifact{Kind: a.Kind, Path: a.Path})
	}
	return r
}

// writeRunResult writes r as the readable text of the run command.
func writeRunResult(w io.Writer, r runResult) error {
	fmt.Fprintf(w, "state:    %s\n", r.State)
	fmt.Fprintf(w, "commits:  %d\n", r.Commits)
	fmt.Fprintf(w, "exit:     %d\n", r.ExitCode)
	fmt.Fprintf(w, "branch:   %s\n", r.Branch)
	fmt.Fprintf(w, "worktree: %s\n", r.Worktree)
	if r.PRURL != "" {
		fmt.Fprintf(w, "pr:       %s\n", r.PRURL)
	}
	for _, a := range r.Artifacts {
		fmt.Fprintf(w, "artifact: %-10s %s\n", a.Kind, a.Path)
	}
	return nil
}

// runRun executes a single agent task end-to-end (M3). Standalone, in-process;
// the daemon/worker-pool path is M5.
func runRun(o *output, args []string) error {
	fs := newFlagSet("run")
	configPath := fs.String("config", defaultConfigPath, "path to config.yaml")
	repoName := fs.String("repo", "", "registered repo name (from config); or use --repo-url")
	repoURL := fs.String("repo-url", "", "source repo URL (file:// or https://); overrides the registry")
	defaultBranch := fs.String("default-branch", "", "default branch (default: registry value or 'main')")
	taskText := fs.String("task", "", "free-form task text (or use --issue)")
	issueNum := fs.Int("issue", 0, "GitHub issue number to render into the prompt (needs --repo + token)")
	agentName := fs.String("agent", "claude", "agent adapter: claude|pi|mock")
	authStr := fs.String("auth", "subscription", "auth method: subscription|api_key")
	tokenFile := fs.String("model-token-file", "", "file holding the model token; else inherit the agent's env var")
	ghTokenFile := fs.String("github-token-file", "", "file holding the repo-scoped GitHub token; else inherit GH_TOKEN")
	image := fs.String("image", "localhost/agent-task-base:dev", "agent base image")
	podman := fs.String("podman", "podman", "podman command, e.g. 'sudo -u agentbox /usr/local/sbin/agentbox-podman'")
	dataDir := fs.String("data-dir", "", "mirror cache dir (default: config data_dir)")
	workDir := fs.String("work-dir", "", "scratch dir for this run (default: a fresh temp dir)")
	if err := o.parseFlagsOnly(fs, args); err != nil {
		return err
	}

	if *taskText == "" && *issueNum == 0 {
		return badInput("task", "one of --task or --issue is required")
	}
	if *taskText != "" && *issueNum != 0 {
		return badInput("task", "--task and --issue are mutually exclusive")
	}
	if *repoURL == "" && *repoName == "" {
		return badInput("repo", "one of --repo or --repo-url is required")
	}

	rName, rURL, rBranch := *repoName, *repoURL, *defaultBranch
	rOwner, rRepo, rTokenRef := "", "", ""
	if *repoName != "" && *repoURL == "" {
		cfg, err := loadConfig(*configPath)
		if err != nil {
			return err
		}
		var found *config.Repo
		for i := range cfg.Repos {
			if cfg.Repos[i].Name == *repoName {
				found = &cfg.Repos[i]
				break
			}
		}
		if found == nil {
			return badInput("repo", "repo %q is not in the registry", *repoName)
		}
		rURL = fmt.Sprintf("https://github.com/%s/%s.git", found.Owner, found.Repo)
		rOwner, rRepo, rTokenRef = found.Owner, found.Repo, found.TokenRef
		if rBranch == "" {
			rBranch = found.DefaultBranch
		}
	}
	if rName == "" {
		rName = "task-repo"
	}
	if rBranch == "" {
		rBranch = "main"
	}

	// The repo-scoped GitHub token (D3): from a file, else inherit GH_TOKEN. Used
	// host-only for the private clone, push, PR, and issue fetch.
	ghToken := os.Getenv("GH_TOKEN")
	if *ghTokenFile != "" {
		b, err := os.ReadFile(*ghTokenFile)
		if err != nil {
			return badInput("github-token-file", "read github token: %v", err)
		}
		ghToken = strings.TrimSpace(string(b))
	}
	if *issueNum > 0 && (ghToken == "" || rOwner == "") {
		return badInput("issue", "--issue needs a GitHub token (--github-token-file/GH_TOKEN) and --repo")
	}

	ag, err := agent.Lookup(*agentName)
	if err != nil {
		return badInput("agent", "%v", err)
	}

	var authValue string
	if *tokenFile != "" {
		b, err := os.ReadFile(*tokenFile)
		if err != nil {
			return badInput("model-token-file", "read model token: %v", err)
		}
		authValue = strings.TrimSpace(string(b))
	} else if envVar, verr := ag.EnvVar(agent.AuthMethod(*authStr)); verr == nil {
		// No token file: inherit from the agent's env var (e.g. the operator
		// exported CLAUDE_CODE_OAUTH_TOKEN), as the flag help promises.
		authValue = os.Getenv(envVar)
	}

	wd := *workDir
	if wd == "" {
		if wd, err = os.MkdirTemp("", "agent-run-"); err != nil {
			return err
		}
	}
	// The container runs as agentbox (a different uid), so it must read the
	// source/prompt and write the out dir. M3 uses world-accessible scratch
	// dirs; M5 replaces this with a shared group (see the runbook).
	for _, d := range []string{wd, filepath.Join(wd, "out")} {
		if err := os.MkdirAll(d, 0o777); err != nil {
			return err
		}
		if err := os.Chmod(d, 0o777); err != nil {
			return err
		}
	}
	dd := *dataDir
	if dd == "" {
		if cfg, err := config.Load(*configPath); err == nil {
			dd = cfg.DataDir
		} else {
			dd = wd
		}
	}

	deps := controller.Deps{
		Repo:   repo.NewManager(dd),
		Runner: runner.NewPodmanRunner(strings.Fields(*podman), nil),
		Image:  *image,
	}
	req := controller.Request{
		TaskID:        fmt.Sprintf("t%d", time.Now().UnixNano()),
		Title:         *taskText, // "" for --issue; the controller uses the issue title
		RepoName:      rName,
		RepoURL:       rURL,
		Owner:         rOwner,
		Repo:          rRepo,
		DefaultBranch: rBranch,
		IssueNumber:   *issueNum,
		GitHubToken:   ghToken,
		Prompt:        prompt.Input{Task: *taskText},
		Agent:         ag,
		AuthMethod:    agent.AuthMethod(*authStr),
		AuthValue:     authValue,
		WorkDir:       wd,
		Limits:        controller.Limits{CPUs: "2", MemoryMB: 2048, PidsLimit: 256, Timeout: 30 * time.Minute},
	}

	// The deadline covers the whole task, matching the daemon path: a wedged
	// git/gh call is bounded too, not just the container run.
	runCtx, cancelRun := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancelRun()
	out, err := controller.Run(runCtx, deps, req)
	if err != nil {
		return err
	}

	result := newRunResult(req.TaskID, out)
	if err := o.emit(result, func(w io.Writer) error { return writeRunResult(w, result) }); err != nil {
		return err
	}

	// Index the run in the store (issue #11: artifacts captured and indexed).
	// Same DB the daemon opens; the standalone run and `ls` share it.
	st, err := store.Open(filepath.Join(dd, "agent-task.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.UpsertRepo(store.Repo{
		Name: rName, Owner: rOwner, Repo: rRepo,
		DefaultBranch: rBranch, TokenRef: rTokenRef,
	}); err != nil {
		return err
	}
	repos, err := st.ListRepos()
	if err != nil {
		return err
	}
	var repoID int64
	for _, r := range repos {
		if r.Name == rName {
			repoID = r.ID
			break
		}
	}
	if err := st.CreateTask(store.NewTask{
		ID: req.TaskID, RepoID: repoID, Source: "manual", Agent: *agentName,
		Branch: out.Branch, HostWorktree: out.Worktree,
	}); err != nil {
		return err
	}
	if err := st.UpdateTaskState(req.TaskID, out.State); err != nil {
		return err
	}
	for _, a := range out.Artifacts {
		if err := st.InsertArtifact(req.TaskID, a.Kind, a.Path); err != nil {
			return err
		}
	}
	if out.PRURL != "" {
		if err := st.SetTaskPRURL(req.TaskID, out.PRURL); err != nil {
			return err
		}
	}

	if out.State != controller.StateCompleted {
		return &taskNotCompletedError{State: out.State, ExitCode: out.ExitCode, Reason: out.Error}
	}
	return nil
}

// taskNotCompletedError is returned by run when the task ended in a state
// other than Completed. Reason is why it failed, when known.
type taskNotCompletedError struct {
	State    string
	ExitCode int
	Reason   string
}

func (e *taskNotCompletedError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("task did not complete (state=%s, exit=%d): %s", e.State, e.ExitCode, e.Reason)
	}
	return fmt.Sprintf("task did not complete (state=%s, exit=%d)", e.State, e.ExitCode)
}

// runServe parses the serve flags and runs the daemon until SIGINT/SIGTERM.
func runServe(o *output, args []string) error {
	// the global flag package can't express subcommands, so each one get its
	// own FlagSet parsing the args after teh subcommand name
	fs := newFlagSet("serve")
	configPath := fs.String("config", defaultConfigPath, "path to config.yaml")
	if err := o.parseFlagsOnly(fs, args); err != nil {
		return err
	}

	// structured logs to stderr; systemd captures them into the journal
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))

	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}

	// Cancels ctx on the first SIGINT/SIGTERM. A second signal falls through to
	// the default handler, so a wedged daemon can still be killed.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	return daemon.Run(ctx, cfg)
}

// runRepos dispatches to the repos subcommands. Bare `repos` (no args, or a
// flag meant for list) stays an alias for `repos list`, matching the
// pre-subcommand behavior exactly.
func runRepos(o *output, args []string) error {
	if len(args) == 0 {
		return runReposList(o, args)
	}
	switch args[0] {
	case "list":
		return runReposList(o, args[1:])
	case "add":
		return runReposAdd(o, args[1:])
	case "remove":
		return runReposRemove(o, args[1:])
	case "doctor":
		return runReposDoctor(o, args[1:])
	default:
		if strings.HasPrefix(args[0], "-") {
			return runReposList(o, args)
		}
		return badInput("", "unknown repos subcommand %q (want list|add|remove|doctor)", args[0])
	}
}

// runReposList lists registered repositories, read from the daemon over the
// socket.
func runReposList(o *output, args []string) error {
	fs := newFlagSet("repos list")
	socket := fs.String("socket", config.DefaultSocketPath, "daemon socket path")
	if err := o.parseFlagsOnly(fs, args); err != nil {
		return err
	}

	repos, err := client.New(*socket).Repos()
	if err != nil {
		return err
	}
	if repos == nil {
		repos = []store.Repo{}
	}

	return o.emit(repos, func(w io.Writer) error {
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tOWNER\tREPO\tBRANCH\tTOKEN_REF")
		for _, r := range repos {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
				r.Name, r.Owner, r.Repo, r.DefaultBranch, r.TokenRef)
		}
		return tw.Flush()
	})
}

// reposAddResult is the output of the repos add command.
type reposAddResult struct {
	Name            string `json:"name"`
	Owner           string `json:"owner"`
	Repo            string `json:"repo"`
	DefaultBranch   string `json:"default_branch"`
	TokenRef        string `json:"token_ref"`
	Config          string `json:"config"`
	DryRun          bool   `json:"dry_run"`
	RestartRequired bool   `json:"restart_required"`
}

// runReposAdd registers a new repo in config.yaml. This is a one-shot CLI
// edit, not a daemon RPC: the daemon only seeds the
// registry at startup, so a restart is needed for the change to take effect.
func runReposAdd(o *output, args []string) error {
	fs := newFlagSet("repos add")
	configPath := fs.String("config", defaultConfigPath, "path to config.yaml")
	url := fs.String("url", "", "GitHub repo URL (https:// or git@), an alternative to --owner/--repo")
	owner := fs.String("owner", "", "GitHub repo owner")
	repoName := fs.String("repo", "", "GitHub repo name")
	name := fs.String("name", "", "short name for this repo in the registry (required)")
	defaultBranch := fs.String("default-branch", "main", "default branch")
	tokenRef := fs.String("token-ref", "", "LoadCredential secret name (default: gh-token-<name>)")
	dryRun := fs.Bool("dry-run", false, "validate and print the change without writing config.yaml")
	if err := o.parseFlagsOnly(fs, args); err != nil {
		return err
	}

	if *name == "" {
		return badInput("name", "--name is required")
	}

	ownerName, r := *owner, *repoName
	if *url != "" {
		if ownerName != "" || r != "" {
			return badInput("url", "--url and --owner/--repo are mutually exclusive")
		}
		var err error
		ownerName, r, err = parseGitHubRef(*url)
		if err != nil {
			return badInput("url", "%v", err)
		}
	}
	if ownerName == "" || r == "" {
		return badInput("url", "one of --url or --owner/--repo is required")
	}

	ref := *tokenRef
	if ref == "" {
		ref = "gh-token-" + *name
	}

	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	for _, existing := range cfg.Repos {
		if existing.Name == *name {
			return badInput("name", "repo %q already exists in %s", *name, *configPath)
		}
	}

	entry := config.Repo{
		Name:          *name,
		Owner:         ownerName,
		Repo:          r,
		DefaultBranch: *defaultBranch,
		TokenRef:      ref,
	}

	result := reposAddResult{
		Name: entry.Name, Owner: entry.Owner, Repo: entry.Repo, DefaultBranch: entry.DefaultBranch,
		TokenRef: entry.TokenRef, Config: *configPath, DryRun: *dryRun, RestartRequired: !*dryRun,
	}
	if *dryRun {
		return o.emit(result, func(w io.Writer) error {
			_, err := fmt.Fprintf(w, "dry-run: would add repo %q (%s/%s, branch=%s, token_ref=%s) to %s\n",
				entry.Name, entry.Owner, entry.Repo, entry.DefaultBranch, entry.TokenRef, *configPath)
			return err
		})
	}

	if err := config.AddRepo(*configPath, entry); err != nil {
		return err
	}
	return o.emit(result, func(w io.Writer) error {
		fmt.Fprintf(w, "added repo %q to %s (backup at %s.bak)\n", entry.Name, *configPath, *configPath)
		_, err := fmt.Fprintln(w, "restart the daemon for this change to take effect")
		return err
	})
}

// runReposRemove removes a repo from config.yaml. It does not touch
// credential files or the systemd unit, and the daemon needs a restart to
// pick up the change.
func runReposRemove(o *output, args []string) error {
	fs := newFlagSet("repos remove")
	configPath := fs.String("config", defaultConfigPath, "path to config.yaml")
	yes := fs.Bool("yes", false, "skip the confirmation prompt")
	if err := o.parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return badInput("name", "usage: agent-task repos remove <name>")
	}
	name := fs.Arg(0)
	if _, err := loadConfig(*configPath); err != nil {
		return err
	}
	result := reposRemoveResult{Name: name, Config: *configPath}

	if !*yes {
		ok, err := confirm(o.stderr, fmt.Sprintf("remove repo %q from %s? [y/N] ", name, *configPath))
		if err != nil {
			return err
		}
		if !ok {
			return o.emit(result, func(w io.Writer) error {
				_, err := fmt.Fprintln(w, "aborted")
				return err
			})
		}
	}

	found, err := config.RemoveRepo(*configPath, name)
	if err != nil {
		return err
	}
	if !found {
		return badInput("name", "repo %q not found in %s", name, *configPath)
	}

	result.Removed, result.RestartRequired = true, true
	return o.emit(result, func(w io.Writer) error {
		fmt.Fprintf(w, "removed repo %q from %s (backup at %s.bak)\n", name, *configPath, *configPath)
		fmt.Fprintln(w, "this does not touch credential files or the systemd unit")
		_, err := fmt.Fprintln(w, "restart the daemon for this change to take effect")
		return err
	})
}

// reposRemoveResult is the output of the repos remove command. Removed is
// false when the operator declined the confirmation prompt.
type reposRemoveResult struct {
	Name            string `json:"name"`
	Config          string `json:"config"`
	Removed         bool   `json:"removed"`
	RestartRequired bool   `json:"restart_required"`
}

// repoAccessChecker is the subset of *github.Client that repos doctor's
// live-GitHub check needs; tests substitute a fake so the check never
// shells out to gh.
type repoAccessChecker interface {
	CheckAccess(ctx context.Context) error
}

// runReposDoctor validates each registered repo's (or, with a name, just
// that one's) credential file, systemd unit wiring, and live GitHub access.
// It is a one-shot CLI diagnostic, not a daemon RPC: it reads config.yaml,
// the credentials directory, and the installed unit file directly.
func runReposDoctor(o *output, args []string) error {
	fs := newFlagSet("repos doctor")
	configPath := fs.String("config", defaultConfigPath, "path to config.yaml")
	credentialsDir := fs.String("credentials-dir", defaultCredentialsDir, "directory credential files are written to")
	unitPath := fs.String("unit-file", defaultUnitPath, "systemd unit file to check LoadCredential lines in")
	if err := o.parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return badInput("name", "usage: agent-task repos doctor [name]")
	}

	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}

	repos := cfg.Repos
	if fs.NArg() == 1 {
		name := fs.Arg(0)
		var found *config.Repo
		for i := range cfg.Repos {
			if cfg.Repos[i].Name == name {
				found = &cfg.Repos[i]
				break
			}
		}
		if found == nil {
			return badInput("name", "repo %q is not in the registry", name)
		}
		repos = []config.Repo{*found}
	}

	unitText, err := readUnitText(*unitPath)
	if err != nil {
		return err
	}

	ctx := context.Background()
	newChecker := func(owner, repoName, token string) repoAccessChecker {
		return github.New(owner, repoName, token)
	}

	result := doctorResult{OK: true, Repos: []doctorRepo{}}
	for _, r := range repos {
		ok, checks := doctorCheckRepo(ctx, r, *credentialsDir, unitText, newChecker)
		result.Repos = append(result.Repos, doctorRepo{Name: r.Name, Owner: r.Owner, Repo: r.Repo, OK: ok, Checks: checks})
		if !ok {
			result.OK = false
		}
	}

	if err := o.emit(result, func(w io.Writer) error {
		for _, r := range result.Repos {
			fmt.Fprintf(w, "%s (%s/%s):\n", r.Name, r.Owner, r.Repo)
			for _, c := range r.Checks {
				fmt.Fprintln(w, c.line())
			}
		}
		return nil
	}); err != nil {
		return err
	}

	if !result.OK {
		return errChecksFailed
	}
	return nil
}

// errChecksFailed is returned by repos doctor when any check failed. The
// failed checks are in the command's output.
var errChecksFailed = errors.New("repos doctor: one or more checks failed")

// doctorResult is the output of the repos doctor command.
type doctorResult struct {
	OK    bool         `json:"ok"`
	Repos []doctorRepo `json:"repos"`
}

// doctorRepo is the doctor result for one repo.
type doctorRepo struct {
	Name   string        `json:"name"`
	Owner  string        `json:"owner"`
	Repo   string        `json:"repo"`
	OK     bool          `json:"ok"`
	Checks []doctorCheck `json:"checks"`
}

// doctorCheck is the result of one doctor check on one repo. Check is one of
// credential_file, unit_line, or github_access.
type doctorCheck struct {
	Check   string `json:"check"`
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

// line returns c as one indented line of readable text.
func (c doctorCheck) line() string {
	if c.OK {
		return "  [ok]   " + c.Message
	}
	return "  [FAIL] " + c.Message
}

// doctorCheckRepo runs the three independent checks for one repo --
// credential file presence, systemd unit LoadCredential line, live GitHub
// access -- and reports all three regardless of earlier failures (except
// that the GitHub check is skipped, and counted as failed, when there is no
// credential file to read a token from). newChecker builds the live-GitHub
// checker from the repo's owner/repo/token; production passes a
// github.New-backed constructor, tests substitute a fake so nothing here
// shells out to gh.
func doctorCheckRepo(ctx context.Context, r config.Repo, credentialsDir, unitText string, newChecker func(owner, repoName, token string) repoAccessChecker) (allOK bool, checks []doctorCheck) {
	allOK = true
	add := func(check string, ok bool, format string, args ...any) {
		if !ok {
			allOK = false
		}
		checks = append(checks, doctorCheck{Check: check, OK: ok, Message: fmt.Sprintf(format, args...)})
	}

	credPath := filepath.Join(credentialsDir, r.TokenRef)
	_, statErr := os.Stat(credPath)
	credOK := statErr == nil
	if credOK {
		add("credential_file", true, "credential file exists: %s", credPath)
	} else {
		add("credential_file", false, "credential file missing: %s — fix: agent-task creds set %s", credPath, r.TokenRef)
	}

	if unitfile.HasLine(unitText, r.TokenRef) {
		add("unit_line", true, "systemd unit has a LoadCredential line for %q", r.TokenRef)
	} else {
		add("unit_line", false, "systemd unit missing a LoadCredential line for %q — fix: agent-task creds set %s",
			r.TokenRef, r.TokenRef)
	}

	if !credOK {
		add("github_access", false,
			"live GitHub access: skipped, no credential file to read a token from — fix: agent-task creds set %s", r.TokenRef)
		return allOK, checks
	}

	data, err := os.ReadFile(credPath)
	if err != nil {
		add("github_access", false, "live GitHub access: could not read credential file %s: %v", credPath, err)
		return allOK, checks
	}
	token := strings.TrimSpace(string(data))

	checker := newChecker(r.Owner, r.Repo, token)
	if err := checker.CheckAccess(ctx); err != nil {
		add("github_access", false,
			"live GitHub access to %s/%s: %v — repo unreachable with this token: could be a wrong/renamed repo OR a token pending org-owner approval; see docs/runbook/0001-agent-task-vm.md's pending-approval note, and verify the repo name/owner in config.yaml",
			r.Owner, r.Repo, err)
	} else {
		add("github_access", true, "live GitHub access to %s/%s", r.Owner, r.Repo)
	}
	return allOK, checks
}

// confirm writes prompt to w and reads a y/n answer from stdin.
func confirm(w io.Writer, prompt string) (bool, error) {
	fmt.Fprint(w, prompt)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && err != io.EOF {
		return false, err
	}
	line = strings.ToLower(strings.TrimSpace(line))
	return line == "y" || line == "yes", nil
}

// runCreds dispatches to the creds subcommands.
func runCreds(o *output, args []string) error {
	if len(args) == 0 {
		return badInput("", "usage: agent-task creds set <ref> | agent-task creds list")
	}
	switch args[0] {
	case "set":
		return runCredsSet(o, args[1:])
	case "list":
		return runCredsList(o, args[1:])
	default:
		return badInput("", "unknown creds subcommand %q (want set|list)", args[0])
	}
}

// credsSetResult is the output of the creds set command. Restart is nil when
// nothing changed, so no restart was needed.
type credsSetResult struct {
	Ref         string         `json:"ref"`
	Path        string         `json:"path"`
	FileChanged bool           `json:"file_changed"`
	UnitChanged bool           `json:"unit_changed"`
	Restart     *restartResult `json:"restart,omitempty"`
}

// writeCredsSetResult writes r as the readable text of the creds set command.
func writeCredsSetResult(w io.Writer, r credsSetResult, unitPath string) error {
	fmt.Fprintf(w, "wrote credential %q to %s\n", r.Ref, r.Path)
	if r.UnitChanged {
		fmt.Fprintf(w, "added LoadCredential line for %q to %s\n", r.Ref, unitPath)
	}
	if r.Restart == nil {
		_, err := fmt.Fprintln(w, "no change: credential and unit were already up to date")
		return err
	}
	return writeRestartResult(w, *r.Restart)
}

// runCredsSet writes a secret to the credentials directory and wires it into
// the systemd unit's LoadCredential lines. The secret is read from stdin (the
// default) or --from-file; there is no flag or positional argument for the
// value itself, so it is never visible in the shell history or process list.
func runCredsSet(o *output, args []string) error {
	fs := newFlagSet("creds set")
	fromFile := fs.String("from-file", "", "read the secret from this file instead of stdin")
	credentialsDir := fs.String("credentials-dir", defaultCredentialsDir, "directory to write the credential file into")
	unitPath := fs.String("unit-file", defaultUnitPath, "systemd unit file to add the LoadCredential line to")
	socket := fs.String("socket", config.DefaultSocketPath, "daemon socket path (for the in-flight task check)")
	force := fs.Bool("force", false, "restart the daemon even if tasks are running")
	if err := o.parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return badInput("ref", "usage: agent-task creds set <ref> [--from-file PATH]")
	}
	ref := fs.Arg(0)
	if err := creds.ValidateRef(ref); err != nil {
		return badInput("ref", "%v", err)
	}
	if _, err := readUnitText(*unitPath); err != nil {
		return err
	}

	var src io.Reader = os.Stdin
	if *fromFile != "" {
		f, err := os.Open(*fromFile)
		if err != nil {
			return badInput("from-file", "open --from-file: %v", err)
		}
		defer f.Close()
		src = f
	}
	data, err := io.ReadAll(src)
	if err != nil && *fromFile != "" {
		return badInput("from-file", "read --from-file: %v", err)
	}
	if err != nil {
		return fmt.Errorf("read secret: %w", err)
	}
	data = trimTrailingNewline(data)
	if len(data) == 0 {
		return badInput("secret", "secret is empty")
	}

	credPath := filepath.Join(*credentialsDir, ref)
	fileChanged, err := writeCredentialFile(credPath, data)
	if err != nil {
		return err
	}

	unitChanged, err := unitfile.EnsureLoadCredential(*unitPath, ref, credPath)
	if err != nil {
		return err
	}

	result := credsSetResult{Ref: ref, Path: credPath, FileChanged: fileChanged, UnitChanged: unitChanged}
	var restartErr error
	if fileChanged || unitChanged {
		var restart restartResult
		restart, restartErr = maybeRestart(*socket, unitChanged, *force)
		result.Restart = &restart
	}

	if err := o.emit(result, func(w io.Writer) error { return writeCredsSetResult(w, result, *unitPath) }); err != nil {
		return err
	}
	return restartErr
}

// trimTrailingNewline strips a single trailing newline (and, if CRLF, the
// preceding carriage return) the way creds.Get trims what it reads back, but
// otherwise returns data unchanged.
func trimTrailingNewline(data []byte) []byte {
	if n := len(data); n > 0 && data[n-1] == '\n' {
		data = data[:n-1]
		if n := len(data); n > 0 && data[n-1] == '\r' {
			data = data[:n-1]
		}
	}
	return data
}

// writeCredentialFile writes data to path, reporting whether the content
// changed (false if an identical file already existed there). The caller
// uses this to decide whether a daemon restart is needed. The file ends up
// at mode 0600 either way: os.WriteFile only applies a mode when it creates
// the file, so an existing file with a looser mode (e.g. from before this
// command existed) needs an explicit chmod to be brought back into line.
func writeCredentialFile(path string, data []byte) (changed bool, err error) {
	existing, err := os.ReadFile(path)
	same := err == nil && bytes.Equal(existing, data)
	if err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("read existing credential at %s: %w", path, err)
	}
	if !same {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return false, fmt.Errorf("write credential to %s: %w", path, err)
		}
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return false, fmt.Errorf("chmod credential at %s: %w", path, err)
	}
	return !same, nil
}

// taskLister is the subset of *client.Client that the in-flight check needs;
// tests substitute a fake to simulate running tasks or an unreachable daemon.
type taskLister interface {
	Tasks() ([]store.Task, error)
}

// inFlightTaskIDs returns the IDs of non-terminal (Created or Running)
// tasks, plus the raw error from Tasks() (nil on success). It does not
// decide what an error means -- restartBlockReason does that, since
// "daemon not listening at all" and "daemon up but not responding" call for
// different handling.
func inFlightTaskIDs(c taskLister) ([]string, error) {
	tasks, err := c.Tasks()
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, t := range tasks {
		if t.State == store.StateCreated || t.State == store.StateRunning {
			ids = append(ids, t.ID)
		}
	}
	return ids, nil
}

// daemonUnreachable reports whether err indicates nothing is listening on
// the daemon socket at all: a dial failure (connection refused, or the
// socket path doesn't exist -- both surface as a *net.OpError with
// Op "dial"). Per issue #57's design note, that case has nothing running,
// so a restart is safe. Any other error -- including a timeout, which can
// mean the daemon accepted the connection but is hung -- is not treated as
// safe.
func daemonUnreachable(err error) bool {
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

// restartBlockReason returns why the self-service restart must not proceed
// without --force, or "" if it may proceed. tasksErr is the error (if any)
// from listing the daemon's tasks.
func restartBlockReason(running []string, tasksErr error) string {
	switch {
	case tasksErr != nil && daemonUnreachable(tasksErr):
		return "" // nothing listening at all: nothing running, safe
	case tasksErr != nil:
		return fmt.Sprintf("could not confirm the daemon has no in-flight tasks: %v", tasksErr)
	case len(running) > 0:
		return fmt.Sprintf("%d task(s) still running (%s)", len(running), strings.Join(running, ", "))
	default:
		return ""
	}
}

// errRestartSkipped signals that creds set wrote the credential
// successfully but declined to restart the daemon -- in-flight tasks, or an
// inconclusive in-flight check, blocked it without --force. The credential
// write is not a failure; classify maps this to exit 2, since rerunning with
// --force is the fix.
var errRestartSkipped = errors.New("credential written, but the daemon restart was skipped (the output says why); rerun with --force or restart manually")

// restartResult says what creds set did about restarting the daemon. Status
// is restarted, skipped (blocked without --force), or manual (systemctl
// failed, so the operator must run Command). Output holds what systemctl
// printed, if anything.
type restartResult struct {
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Command string `json:"command,omitempty"`
	Output  string `json:"output,omitempty"`
}

// writeRestartResult writes r as readable text.
func writeRestartResult(w io.Writer, r restartResult) error {
	switch r.Status {
	case "restarted":
		fmt.Fprintln(w, "restarted agent-taskd")
	case "skipped":
		fmt.Fprintf(w, "%s; not restarting\n", r.Reason)
		fmt.Fprintf(w, "rerun with --force to restart anyway, or restart manually later: %s\n", r.Command)
	default:
		fmt.Fprintf(w, "%s:\n", r.Reason)
		fmt.Fprintf(w, "  %s\n", r.Command)
		if r.Output != "" {
			fmt.Fprintf(w, "(systemctl said: %s)\n", r.Output)
		}
	}
	return nil
}

// maybeRestart implements the self-service restart from issue #57's design
// note: it runs `systemctl restart agent-taskd` itself, as the operator's
// own action, rather than only printing a reminder. It checks the daemon's
// own task list first so it doesn't kill an in-flight task; if the check is
// blocked or inconclusive, it returns a skipped result with
// errRestartSkipped and requires --force. UX choice: when
// nothing is running it just restarts and informs the operator, with no
// extra confirmation prompt -- running `creds set` is already the
// operator's own explicit action. unitChanged controls whether it reloads
// the unit first: `systemctl restart` alone does not reparse a unit file
// that changed on disk, but a daemon-reload on every run (including a
// no-op) would be unnecessary. If systemctl itself fails (no systemd, or no
// permission -- expected in dev/test environments), it returns a manual
// result naming the command to run, with no error: the credential write
// already succeeded, which is the important part.
func maybeRestart(socketPath string, unitChanged, force bool) (restartResult, error) {
	const restartCmd = "sudo systemctl restart agent-taskd"
	running, tasksErr := inFlightTaskIDs(client.New(socketPath))
	if reason := restartBlockReason(running, tasksErr); reason != "" && !force {
		return restartResult{Status: "skipped", Reason: reason, Command: restartCmd}, errRestartSkipped
	}

	if unitChanged {
		if out, err := exec.Command("systemctl", "daemon-reload").CombinedOutput(); err != nil {
			return restartResult{
				Status:  "manual",
				Reason:  "could not reload the systemd unit automatically; reload and restart manually for this change to take effect",
				Command: "sudo systemctl daemon-reload && " + restartCmd,
				Output:  strings.TrimSpace(string(out)),
			}, nil
		}
	}

	if out, err := exec.Command("systemctl", "restart", "agent-taskd").CombinedOutput(); err != nil {
		return restartResult{
			Status:  "manual",
			Reason:  "could not restart agent-taskd automatically; restart it manually for this change to take effect",
			Command: restartCmd,
			Output:  strings.TrimSpace(string(out)),
		}, nil
	}

	return restartResult{Status: "restarted"}, nil
}

// runCredsList shows configured credential refs (names only, never values),
// cross-referenced against the credentials directory and the systemd unit's
// LoadCredential lines.
func runCredsList(o *output, args []string) error {
	fs := newFlagSet("creds list")
	configPath := fs.String("config", defaultConfigPath, "path to config.yaml")
	credentialsDir := fs.String("credentials-dir", defaultCredentialsDir, "directory credential files are written to")
	unitPath := fs.String("unit-file", defaultUnitPath, "systemd unit file to check LoadCredential lines in")
	if err := o.parseFlagsOnly(fs, args); err != nil {
		return err
	}

	cfg, err := loadConfig(*configPath)
	if err != nil {
		return err
	}

	unitText, err := readUnitText(*unitPath)
	if err != nil {
		return err
	}

	list := []credsListEntry{}
	for _, ref := range configTokenRefs(cfg) {
		list = append(list, credsListEntry{Ref: ref, Status: credStatus(*credentialsDir, unitText, ref)})
	}
	return o.emit(list, func(w io.Writer) error {
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "REF\tSTATUS")
		for _, e := range list {
			fmt.Fprintf(tw, "%s\t%s\n", e.Ref, e.Status)
		}
		return tw.Flush()
	})
}

// credsListEntry is one row of the creds list output.
type credsListEntry struct {
	Ref    string `json:"ref"`
	Status string `json:"status"`
}

// configTokenRefs collects every token_ref named in config.yaml's repos and
// agents, deduplicated, repos first (in their config order) then agents
// (sorted by name for deterministic output).
func configTokenRefs(cfg *config.Config) []string {
	seen := make(map[string]bool)
	var refs []string
	for _, r := range cfg.Repos {
		if r.TokenRef != "" && !seen[r.TokenRef] {
			seen[r.TokenRef] = true
			refs = append(refs, r.TokenRef)
		}
	}
	agentNames := make([]string, 0, len(cfg.Agents))
	for name := range cfg.Agents {
		agentNames = append(agentNames, name)
	}
	sort.Strings(agentNames)
	for _, name := range agentNames {
		ref := cfg.Agents[name].TokenRef
		if ref != "" && !seen[ref] {
			seen[ref] = true
			refs = append(refs, ref)
		}
	}
	return refs
}

// credStatus reports ref's wiring status: "ok" if both the credential file
// and the unit's LoadCredential line exist, "missing file" if the file does
// not, else "missing unit line".
func credStatus(credentialsDir, unitText, ref string) string {
	_, err := os.Stat(filepath.Join(credentialsDir, ref))
	hasFile := err == nil
	hasLine := unitfile.HasLine(unitText, ref)

	switch {
	case hasFile && hasLine:
		return "ok"
	case !hasFile:
		return "missing file"
	default:
		return "missing unit line"
	}
}

// runLs lists the daemon's tasks.
func runLs(o *output, args []string) error {
	fs := newFlagSet("ls")
	socket := fs.String("socket", config.DefaultSocketPath, "daemon socket path")
	if err := o.parseFlagsOnly(fs, args); err != nil {
		return err
	}

	tasks, err := client.New(*socket).Tasks()
	if err != nil {
		return err
	}
	if tasks == nil {
		tasks = []store.Task{}
	}
	return o.emit(tasks, func(w io.Writer) error {
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tREPO_ID\tSOURCE\tSTATE\tCREATED")
		for _, t := range tasks {
			fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s\n", t.ID, t.RepoID, t.Source, t.State, t.CreatedAt.Format(time.RFC3339))
		}
		return tw.Flush()
	})
}

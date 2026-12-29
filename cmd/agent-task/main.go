package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/iQonAi/agent-task/internal/client"
	"github.com/iQonAi/agent-task/internal/config"
	"github.com/iQonAi/agent-task/internal/creds"
	"github.com/iQonAi/agent-task/internal/daemon"
	"github.com/iQonAi/agent-task/internal/github"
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
	human, rest := splitHuman(args)
	o.human = human
	if len(rest) == 0 {
		if o.human {
			usage(stderr)
		}
		return o.fail(badInput("", "missing command (run agent-task --human for usage)"))
	}

	var err error
	switch rest[0] {
	case "serve":
		err = runServe(o, rest[1:])
	case "repos":
		err = runRepos(o, rest[1:])
	case "creds":
		err = runCreds(o, rest[1:])
	case "agents":
		err = runAgents(o, rest[1:])
	case "accounts":
		err = runAccounts(o, rest[1:])
	case "ls":
		err = runLs(o, rest[1:])
	case "run":
		err = runRun(o, rest[1:])
	case "cancel":
		err = runCancel(o, rest[1:])
	case "status":
		err = runStatus(o, rest[1:])
	case "events":
		err = runEvents(o, rest[1:])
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
// "--" argument, and returns the remaining args. Only the exact spelling
// --human counts; args after "--" are kept as given.
func splitHuman(args []string) (human bool, rest []string) {
	for i, a := range args {
		if a == "--" {
			return human, append(rest, args[i:]...)
		}
		if a == "--human" {
			human = true
			continue
		}
		rest = append(rest, a)
	}
	return human, rest
}

// usage writes the command summary to w.
func usage(w io.Writer) {
	fmt.Fprint(w, `agent-task - coding agent orchestrator

Output is JSON by default; add --human anywhere (before any --) for readable
text. --human is reserved: no command uses it for anything else.
Agent and account changes take effect at once; the daemon does not restart.
Exit codes: 0 worked, 1 task or check failed, 2 bad input or unknown task, 3 daemon unreachable, 4 cancelled or timed out, 5 internal error.

usage:
	agent-task serve [--config PATH]	start the daemon (Unix socket)
	agent-task repos [list] [--socket PATH]	list registered repositories
	agent-task repos add (--url URL | --owner O --repo R) --name NAME [--default-branch B] [--token-ref REF] [--dry-run]	register a repo in config.yaml
	agent-task repos remove NAME [--yes]	remove a repo from config.yaml
	agent-task repos doctor [NAME]	check credential file, unit wiring, and live GitHub access per repo
	agent-task creds set REF [--from-file PATH] [--force]	write a repo GitHub token and wire it into the systemd unit
	agent-task creds list [--config PATH]	show the repo token refs and their status
	agent-task agents list	list enabled agents and their accounts
	agent-task agents get NAME	show one enabled agent
	agent-task agents add NAME	enable a built-in agent (claude-code, pi)
	agent-task agents remove NAME	disable an agent; its accounts stay
	agent-task agents attach NAME ACCOUNT	let an agent use an account
	agent-task agents detach NAME ACCOUNT	stop an agent using an account
	agent-task accounts list	list accounts (never their secrets)
	agent-task accounts add --auth subscription|api_key --token-file PATH|- [--replace] [--guided] NAME	save an account; flags come before NAME; - reads the secret from stdin
	agent-task accounts remove NAME	delete an account and its secret
	agent-task accounts test NAME	check that a task can use an account
	agent-task ls [--socket PATH]	list tasks
	agent-task run --repo NAME [--agent claude-code] (--task TEXT | --issue N) [--socket PATH]	queue a task on the daemon and print it
	agent-task status ID [--socket PATH]	show a task's state
	agent-task events ID [--socket PATH]	show a task's audit events
	agent-task cancel ID [--socket PATH]	cancel a queued or running task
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

// runRun saves a task on the daemon and prints it at once; the task runs in
// the background. A task the daemon could not queue or start comes back
// failed, and run exits as status does for it.
func runRun(o *output, args []string) error {
	fs := newFlagSet("run")
	socket := fs.String("socket", config.DefaultSocketPath, "daemon socket path")
	repoName := fs.String("repo", "", "registered repo name")
	agentName := fs.String("agent", "claude-code", "enabled agent: claude-code|pi")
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
	task, err := client.New(*socket).Submit(*repoName, *agentName, *taskText, *issueNum)
	if err != nil {
		return err
	}
	if err := o.emit(task, func(w io.Writer) error { return writeTask(w, task) }); err != nil {
		return err
	}
	return outcomeError(task)
}

// runCancel cancels a queued or running task by id and prints the task.
func runCancel(o *output, args []string) error {
	fs := newFlagSet("cancel")
	socket := fs.String("socket", config.DefaultSocketPath, "daemon socket path")
	if err := o.parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		return badInput("id", "usage: agent-task cancel <id>")
	}
	task, err := client.New(*socket).Cancel(fs.Arg(0))
	if err != nil {
		return err
	}
	return o.emit(task, func(w io.Writer) error { return writeTask(w, task) })
}

// runStatus prints a task. Its exit code says how the task ended; see
// outcomeError.
func runStatus(o *output, args []string) error {
	fs := newFlagSet("status")
	socket := fs.String("socket", config.DefaultSocketPath, "daemon socket path")
	if err := o.parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		return badInput("id", "usage: agent-task status <id>")
	}
	task, err := client.New(*socket).Task(fs.Arg(0))
	if err != nil {
		return err
	}
	if err := o.emit(task, func(w io.Writer) error { return writeTask(w, task) }); err != nil {
		return err
	}
	return outcomeError(task)
}

// runEvents prints a task's audit events, oldest first.
func runEvents(o *output, args []string) error {
	fs := newFlagSet("events")
	socket := fs.String("socket", config.DefaultSocketPath, "daemon socket path")
	if err := o.parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		return badInput("id", "usage: agent-task events <id>")
	}
	events, err := client.New(*socket).Events(fs.Arg(0))
	if err != nil {
		return err
	}
	return o.emit(events, func(w io.Writer) error {
		for _, e := range events {
			fmt.Fprintf(w, "%s  %-8s %s\n", e.TS.Format(time.RFC3339), e.Type, e.Message)
		}
		return nil
	})
}

// writeTask writes the readable form of a task to w.
func writeTask(w io.Writer, t store.Task) error {
	fmt.Fprintf(w, "id:     %s\nstate:  %s\nsource: %s\n", t.ID, t.State, t.Source)
	if t.FailureReason != "" {
		fmt.Fprintf(w, "reason: %s\n", t.FailureReason)
	}
	return nil
}

// outcomeError returns nil for a queued, running or succeeded task. A task
// that was cancelled or timed out returns an exitError with exit 4; any
// other end returns one with exit 1, task_failed.
func outcomeError(t store.Task) error {
	switch t.State {
	case store.StateQueued, store.StateRunning, store.StateSucceeded:
		return nil
	}
	msg := fmt.Sprintf("task %s did not succeed (state=%s)", t.ID, t.State)
	if t.FailureReason != "" {
		msg += ": " + t.FailureReason
	}
	e := &exitError{exit: exitFailed, code: "task_failed", err: errors.New(msg)}
	switch t.State {
	case store.StateCancelled:
		e.exit, e.code = exitStopped, "task_cancelled"
	case store.StateTimedOut:
		e.exit, e.code = exitStopped, "task_timed_out"
	}
	return e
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
		if info, err := os.Stdin.Stat(); err != nil || info.Mode()&os.ModeCharDevice == 0 {
			return badInput("yes", "stdin is not a terminal, so the removal cannot be confirmed; pass --yes")
		}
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
var errChecksFailed = &exitError{exit: exitFailed, code: "checks_failed", err: errors.New("repos doctor: one or more checks failed")}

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
	if info, err := os.Stat(*credentialsDir); err != nil {
		return badInput("credentials-dir", "%v", err)
	} else if !info.IsDir() {
		return badInput("credentials-dir", "%s is not a directory", *credentialsDir)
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
	if fileChanged || unitChanged {
		restart := maybeRestart(*socket, unitChanged, *force)
		result.Restart = &restart
	}
	return o.emit(result, func(w io.Writer) error { return writeCredsSetResult(w, result, *unitPath) })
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

// inFlightTaskIDs returns the IDs of non-terminal (queued or running)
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
		if t.State == store.StateQueued || t.State == store.StateRunning {
			ids = append(ids, t.ID)
		}
	}
	return ids, nil
}

// restartBlockReason returns why the self-service restart must not proceed
// without --force, or "" if it may proceed. Only a socket that cannot be
// reached at all counts as safe; a permission error on it blocks. tasksErr is the error (if any)
// from listing the daemon's tasks.
func restartBlockReason(running []string, tasksErr error) string {
	switch {
	case errors.As(tasksErr, new(*client.UnreachableError)) && errors.Is(tasksErr, fs.ErrPermission):
		return fmt.Sprintf("permission denied on the daemon socket, so the daemon may still be running: %v", tasksErr)
	case errors.As(tasksErr, new(*client.UnreachableError)):
		return "" // nothing listening at all: nothing running, safe
	case tasksErr != nil:
		return fmt.Sprintf("could not confirm the daemon has no in-flight tasks: %v", tasksErr)
	case len(running) > 0:
		return fmt.Sprintf("%d task(s) still running (%s)", len(running), strings.Join(running, ", "))
	default:
		return ""
	}
}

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
		fmt.Fprintf(w, "daemon restart skipped: %s\n", r.Reason)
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
// blocked or inconclusive, it returns a skipped result, and a restart then
// needs --force. UX choice: when
// nothing is running it just restarts and informs the operator, with no
// extra confirmation prompt -- running `creds set` is already the
// operator's own explicit action. unitChanged controls whether it reloads
// the unit first: `systemctl restart` alone does not reparse a unit file
// that changed on disk, but a daemon-reload on every run (including a
// no-op) would be unnecessary. If systemctl itself fails (no systemd, or no
// permission -- expected in dev/test environments), it returns a manual
// result naming the command to run. No outcome is an error: the credential
// write already succeeded, which is the important part.
func maybeRestart(socketPath string, unitChanged, force bool) restartResult {
	const restartCmd = "sudo systemctl restart agent-taskd"
	running, tasksErr := inFlightTaskIDs(client.New(socketPath))
	if reason := restartBlockReason(running, tasksErr); reason != "" && !force {
		return restartResult{Status: "skipped", Reason: reason, Command: restartCmd}
	}

	if unitChanged {
		if out, err := exec.Command("systemctl", "daemon-reload").CombinedOutput(); err != nil {
			return restartResult{
				Status:  "manual",
				Reason:  "could not reload the systemd unit automatically; reload and restart manually for this change to take effect",
				Command: "sudo systemctl daemon-reload && " + restartCmd,
				Output:  strings.TrimSpace(string(out)),
			}
		}
	}

	if out, err := exec.Command("systemctl", "restart", "agent-taskd").CombinedOutput(); err != nil {
		return restartResult{
			Status:  "manual",
			Reason:  "could not restart agent-taskd automatically; restart it manually for this change to take effect",
			Command: restartCmd,
			Output:  strings.TrimSpace(string(out)),
		}
	}

	return restartResult{Status: "restarted"}
}

// runCredsList shows the repo token refs (names only, never values),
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

// configTokenRefs collects every token_ref named in config.yaml's repos,
// deduplicated, in config order. Agent model secrets live in the account
// store, so the legacy agents: refs are left out.
func configTokenRefs(cfg *config.Config) []string {
	seen := make(map[string]bool)
	var refs []string
	for _, r := range cfg.Repos {
		if r.TokenRef != "" && !seen[r.TokenRef] {
			seen[r.TokenRef] = true
			refs = append(refs, r.TokenRef)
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
	return o.emit(tasks, func(w io.Writer) error {
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tREPO_ID\tSOURCE\tSTATE\tCREATED")
		for _, t := range tasks {
			fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s\n", t.ID, t.RepoID, t.Source, t.State, t.CreatedAt.Format(time.RFC3339))
		}
		return tw.Flush()
	})
}

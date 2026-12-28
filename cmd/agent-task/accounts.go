package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/iQonAi/agent-task/internal/api"
	"github.com/iQonAi/agent-task/internal/client"
	"github.com/iQonAi/agent-task/internal/config"
	"github.com/iQonAi/agent-task/internal/store"
)

// runAgents dispatches to the agents subcommands. Each one is a daemon call,
// so a change takes effect at once, with no daemon restart.
func runAgents(o *output, args []string) error {
	if len(args) == 0 {
		return badInput("", "usage: agent-task agents list|get|add|remove|attach|detach")
	}
	switch args[0] {
	case "list":
		return runAgentsList(o, args[1:])
	case "get":
		return runAgentCall(o, "agents get", args[1:], []string{"name"}, func(c *client.Client, a []string) (store.Agent, error) {
			return c.Agent(a[0])
		})
	case "add":
		return runAgentCall(o, "agents add", args[1:], []string{"name"}, func(c *client.Client, a []string) (store.Agent, error) {
			return c.AddAgent(a[0])
		})
	case "remove":
		return runAgentCall(o, "agents remove", args[1:], []string{"name"}, func(c *client.Client, a []string) (store.Agent, error) {
			return c.RemoveAgent(a[0])
		})
	case "attach":
		return runAgentCall(o, "agents attach", args[1:], []string{"name", "account"}, func(c *client.Client, a []string) (store.Agent, error) {
			return c.Attach(a[0], a[1])
		})
	case "detach":
		return runAgentCall(o, "agents detach", args[1:], []string{"name", "account"}, func(c *client.Client, a []string) (store.Agent, error) {
			return c.Detach(a[0], a[1])
		})
	default:
		return badInput("", "unknown agents subcommand %q (want list|get|add|remove|attach|detach)", args[0])
	}
}

// runAgentsList prints the enabled agents and their accounts.
func runAgentsList(o *output, args []string) error {
	fs := newFlagSet("agents list")
	socket := fs.String("socket", config.DefaultSocketPath, "daemon socket path")
	if err := o.parseFlagsOnly(fs, args); err != nil {
		return err
	}
	agents, err := client.New(*socket).Agents()
	if err != nil {
		return err
	}
	return o.emit(agents, func(w io.Writer) error {
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tACCOUNTS")
		for _, a := range agents {
			fmt.Fprintf(tw, "%s\t%s\n", a.Name, accountRefs(a.Accounts))
		}
		return tw.Flush()
	})
}

// runAgentCall parses a --socket flag and the positional arguments named in
// positional, calls call with them, and prints the agent it returns.
func runAgentCall(o *output, name string, args, positional []string, call func(*client.Client, []string) (store.Agent, error)) error {
	fs := newFlagSet(name)
	socket := fs.String("socket", config.DefaultSocketPath, "daemon socket path")
	vals, err := parsePositional(o, fs, args, name, positional)
	if err != nil {
		return err
	}
	a, err := call(client.New(*socket), vals)
	if err != nil {
		return err
	}
	return o.emit(a, func(w io.Writer) error {
		_, err := fmt.Fprintf(w, "agent:    %s\naccounts: %s\n", a.Name, accountRefs(a.Accounts))
		return err
	})
}

// accountRefs returns refs as readable text, such as "a (api_key), b
// (subscription)", or "-" when there are none.
func accountRefs(refs []store.AccountRef) string {
	if len(refs) == 0 {
		return "-"
	}
	parts := make([]string, len(refs))
	for i, r := range refs {
		parts[i] = fmt.Sprintf("%s (%s)", r.Name, r.Auth)
	}
	return strings.Join(parts, ", ")
}

// parsePositional parses fs and returns exactly one non-empty argument for
// each name in positional. Flags come before the arguments.
func parsePositional(o *output, fs *flag.FlagSet, args []string, command string, positional []string) ([]string, error) {
	if err := o.parseFlags(fs, args); err != nil {
		return nil, err
	}
	usage := "usage: agent-task " + command + " [flags] " + strings.ToUpper(strings.Join(positional, " "))
	if fs.NArg() != len(positional) {
		return nil, badInput(positional[0], "%s", usage)
	}
	for i, field := range positional {
		if fs.Arg(i) == "" {
			return nil, badInput(field, "%s", usage)
		}
	}
	return fs.Args(), nil
}

// runAccounts dispatches to the accounts subcommands. Each one is a daemon
// call, so a change takes effect at once, with no daemon restart.
func runAccounts(o *output, args []string) error {
	if len(args) == 0 {
		return badInput("", "usage: agent-task accounts list|add|remove|test")
	}
	switch args[0] {
	case "list":
		return runAccountsList(o, args[1:])
	case "add":
		return runAccountsAdd(o, args[1:])
	case "remove":
		return runAccountsRemove(o, args[1:])
	case "test":
		return runAccountsTest(o, args[1:])
	default:
		return badInput("", "unknown accounts subcommand %q (want list|add|remove|test)", args[0])
	}
}

// runAccountsList prints every account, never its secret.
func runAccountsList(o *output, args []string) error {
	fs := newFlagSet("accounts list")
	socket := fs.String("socket", config.DefaultSocketPath, "daemon socket path")
	if err := o.parseFlagsOnly(fs, args); err != nil {
		return err
	}
	accounts, err := client.New(*socket).Accounts()
	if err != nil {
		return err
	}
	return o.emit(accounts, func(w io.Writer) error {
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tAUTH\tAGENTS")
		for _, a := range accounts {
			fmt.Fprintf(tw, "%s\t%s\t%s\n", a.Name, a.Auth, agentNames(a.Agents))
		}
		return tw.Flush()
	})
}

// runAccountsAdd saves an account on the daemon. The secret comes from
// --token-file; see secretInput. With --replace it changes an existing
// account. With --guided or --human on a terminal, a missing --token-file
// gives a hidden prompt instead of an error.
func runAccountsAdd(o *output, args []string) error {
	fs := newFlagSet("accounts add")
	socket := fs.String("socket", config.DefaultSocketPath, "daemon socket path")
	auth := fs.String("auth", "", "auth method: subscription or api_key")
	replace := fs.Bool("replace", false, "change the account if it already exists")
	guided := fs.Bool("guided", false, "ask for a missing secret with a hidden prompt (terminal only)")
	token := addSecretFlag(fs, "token-file", "secret (token or API key)")
	vals, err := parsePositional(o, fs, args, "accounts add", []string{"name"})
	if err != nil {
		return err
	}
	if *auth == "" {
		return badInput("auth", "--auth is required: %s or %s", store.AuthSubscription, store.AuthAPIKey)
	}
	secret, err := token.read(o.stderr, *guided || o.human)
	if err != nil {
		return err
	}
	acct, err := client.New(*socket).AddAccount(api.AddAccountRequest{
		Name: vals[0], Auth: *auth, Secret: string(secret), Replace: *replace,
	})
	if err != nil {
		return err
	}
	return o.emit(acct, func(w io.Writer) error {
		_, err := fmt.Fprintf(w, "saved account %q (auth %s, agents: %s)\n", acct.Name, acct.Auth, agentNames(acct.Agents))
		return err
	})
}

// runAccountsRemove deletes an account and its secret and detaches it from
// every agent.
func runAccountsRemove(o *output, args []string) error {
	fs := newFlagSet("accounts remove")
	socket := fs.String("socket", config.DefaultSocketPath, "daemon socket path")
	vals, err := parsePositional(o, fs, args, "accounts remove", []string{"name"})
	if err != nil {
		return err
	}
	acct, err := client.New(*socket).RemoveAccount(vals[0])
	if err != nil {
		return err
	}
	return o.emit(acct, func(w io.Writer) error {
		_, err := fmt.Fprintf(w, "removed account %q (was attached to: %s)\n", acct.Name, agentNames(acct.Agents))
		return err
	})
}

var errAccountChecksFailed = &exitError{exit: exitFailed, code: "checks_failed", err: errors.New("accounts test: one or more checks failed")}

// runAccountsTest runs the daemon's checks on an account, prints them, and
// returns an exit 1 error when one failed.
func runAccountsTest(o *output, args []string) error {
	fs := newFlagSet("accounts test")
	socket := fs.String("socket", config.DefaultSocketPath, "daemon socket path")
	vals, err := parsePositional(o, fs, args, "accounts test", []string{"name"})
	if err != nil {
		return err
	}
	result, err := client.New(*socket).TestAccount(vals[0])
	if err != nil {
		return err
	}
	if err := o.emit(result, func(w io.Writer) error {
		fmt.Fprintf(w, "%s:\n", result.Name)
		for _, c := range result.Checks {
			fmt.Fprintln(w, doctorCheck{Check: c.Check, OK: c.OK, Message: c.Message}.line())
		}
		return nil
	}); err != nil {
		return err
	}
	if !result.OK {
		return errAccountChecksFailed
	}
	return nil
}

// agentNames returns names joined by commas, or "-" when there are none.
func agentNames(names []string) string {
	if len(names) == 0 {
		return "-"
	}
	return strings.Join(names, ", ")
}

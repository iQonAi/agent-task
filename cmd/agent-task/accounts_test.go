package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iQonAi/agent-task/internal/api"
	"github.com/iQonAi/agent-task/internal/creds"
	"github.com/iQonAi/agent-task/internal/store"
)

const (
	fakeSecret         = "fake-secret-do-not-print-7f3a"
	fakeReplacedSecret = "fake-secret-replaced-9c2e"
)

// accountsDaemon serves the real API with a fresh store and secrets dir on a
// temp socket and returns the socket and the secrets dir.
func accountsDaemon(t *testing.T) (string, *creds.Dir) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	secrets, err := creds.NewDir(filepath.Join(t.TempDir(), "secrets"))
	if err != nil {
		t.Fatalf("secrets dir: %v", err)
	}
	return serveSocket(t, api.NewServer(st, nil, secrets).Handler()), secrets
}

// withStdin points os.Stdin at a file that holds content for the rest of
// the test. The file is never a terminal.
func withStdin(t *testing.T, content string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stdin")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = f
	t.Cleanup(func() { os.Stdin = old; f.Close() })
}

// secretFile writes content to a temp file and returns its path.
func secretFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestAccountCommandsNeverPrintTheSecret runs every agents and accounts
// command, in JSON and in --human mode, including failing calls, and checks
// each exit code and that no stdout or stderr holds either fake secret.
func TestAccountCommandsNeverPrintTheSecret(t *testing.T) {
	for _, human := range []bool{false, true} {
		t.Run(map[bool]string{false: "json", true: "human"}[human], func(t *testing.T) {
			sock, _ := accountsDaemon(t)
			file := secretFile(t, fakeSecret+"\n")
			steps := []struct {
				args  []string
				stdin string
				want  int
			}{
				{[]string{"agents", "add", "--socket", sock, "claude-code"}, "", exitOK},
				{[]string{"agents", "add", "--socket", sock, "claude-code"}, "", exitBadInput},
				{[]string{"agents", "add", "--socket", sock, "codex"}, "", exitBadInput},
				{[]string{"accounts", "add", "--socket", sock, "--auth", "subscription", "--token-file", file, "claude-sub"}, "", exitOK},
				{[]string{"accounts", "add", "--socket", sock, "--auth", "subscription", "--token-file", file, "claude-sub"}, "", exitBadInput},
				{[]string{"accounts", "add", "--socket", sock, "--auth", "subscription", "--replace", "--token-file", "-", "claude-sub"}, fakeReplacedSecret, exitOK},
				{[]string{"accounts", "add", "--socket", sock, "--auth", "bogus", "--token-file", file, "other"}, "", exitBadInput},
				{[]string{"agents", "attach", "--socket", sock, "claude-code", "claude-sub"}, "", exitOK},
				{[]string{"agents", "add", "--socket", sock, "pi"}, "", exitOK},
				{[]string{"agents", "attach", "--socket", sock, "pi", "claude-sub"}, "", exitBadInput},
				{[]string{"agents", "list", "--socket", sock}, "", exitOK},
				{[]string{"agents", "get", "--socket", sock, "claude-code"}, "", exitOK},
				{[]string{"accounts", "list", "--socket", sock}, "", exitOK},
				{[]string{"accounts", "test", "--socket", sock, "claude-sub"}, "", exitOK},
				{[]string{"agents", "detach", "--socket", sock, "claude-code", "claude-sub"}, "", exitOK},
				{[]string{"accounts", "test", "--socket", sock, "claude-sub"}, "", exitFailed},
				{[]string{"accounts", "remove", "--socket", sock, "claude-sub"}, "", exitOK},
				{[]string{"accounts", "remove", "--socket", sock, "claude-sub"}, "", exitBadInput},
				{[]string{"agents", "remove", "--socket", sock, "claude-code"}, "", exitOK},
			}
			for _, step := range steps {
				withStdin(t, step.stdin)
				args := step.args
				if human {
					args = append([]string{"--human"}, args...)
				}
				code, stdout, stderr := runCLI(args...)
				if code != step.want {
					t.Fatalf("%v: exit %d, want %d (stdout %q, stderr %q)", step.args, code, step.want, stdout, stderr)
				}
				for _, secret := range []string{fakeSecret, fakeReplacedSecret} {
					if strings.Contains(stdout+stderr, secret) {
						t.Fatalf("%v: output holds a secret", step.args)
					}
				}
			}
		})
	}
}

// TestAccountsAddReadsTheSecret checks that the secret from a file and from
// stdin reaches the daemon's secrets dir, without its trailing newline.
func TestAccountsAddReadsTheSecret(t *testing.T) {
	sock, secrets := accountsDaemon(t)
	withStdin(t, "")
	if code, _, stderr := runCLI("accounts", "add", "--socket", sock, "--auth", "api_key", "--token-file", secretFile(t, fakeSecret+"\n"), "key"); code != exitOK {
		t.Fatalf("add from file: exit %d (%s)", code, stderr)
	}
	if got, err := secrets.Read("key"); err != nil || got != fakeSecret {
		t.Fatalf("secret from file: err %v, match %v", err, got == fakeSecret)
	}
	withStdin(t, fakeReplacedSecret+"\n")
	if code, _, stderr := runCLI("accounts", "add", "--socket", sock, "--auth", "api_key", "--replace", "--token-file", "-", "key"); code != exitOK {
		t.Fatalf("add from stdin: exit %d (%s)", code, stderr)
	}
	if got, err := secrets.Read("key"); err != nil || got != fakeReplacedSecret {
		t.Fatalf("secret from stdin: err %v, match %v", err, got == fakeReplacedSecret)
	}
}

// TestAccountsAddWithoutSecretExits2 checks that a missing or empty secret
// is bad input on the token-file field, also with --guided or --human when
// stdin is not a terminal, and that nothing is saved.
func TestAccountsAddWithoutSecretExits2(t *testing.T) {
	sock, secrets := accountsDaemon(t)
	cases := map[string][]string{
		"no flag":     {"accounts", "add", "--socket", sock, "--auth", "api_key", "key"},
		"guided":      {"accounts", "add", "--socket", sock, "--auth", "api_key", "--guided", "key"},
		"human":       {"--human", "accounts", "add", "--socket", sock, "--auth", "api_key", "key"},
		"empty file":  {"accounts", "add", "--socket", sock, "--auth", "api_key", "--token-file", secretFile(t, "\n"), "key"},
		"empty stdin": {"accounts", "add", "--socket", sock, "--auth", "api_key", "--token-file", "-", "key"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			withStdin(t, "")
			code, stdout, stderr := runCLI(args...)
			if code != exitBadInput || stdout != "" {
				t.Fatalf("exit %d, stdout %q, want exit 2 and no stdout", code, stdout)
			}
			if args[0] != "--human" {
				var body api.ErrorBody
				if err := json.Unmarshal([]byte(stderr), &body); err != nil || body.Error.Field != "token-file" {
					t.Fatalf("stderr = %q, want a bad_input error on token-file", stderr)
				}
			}
			if _, err := secrets.Read("key"); err == nil {
				t.Fatal("a secret was saved")
			}
		})
	}
}

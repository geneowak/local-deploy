package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/deploy"
	"github.com/geneowak/local-deploy/internal/remote"
	"github.com/geneowak/local-deploy/internal/ui"
)

// pinnedHost is a known_hosts line; the fake connection never checks it.
const pinnedHost = "203.0.113.10 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIJdD7y3aLq454yWBdwLWbieU1ebz9/cu7/QEXn9OIeZJ"

func TestCIProvider(t *testing.T) {
	for _, tc := range []struct {
		env  map[string]string
		want string
	}{
		{nil, ""},
		{map[string]string{"CI": "false"}, ""},
		{map[string]string{"CI": "true"}, "ci"},
		{map[string]string{"CI": "1"}, "ci"},
		{map[string]string{"CI": "true", "GITHUB_ACTIONS": "true"}, "github"},
		{map[string]string{"CI": "true", "GITLAB_CI": "true"}, "gitlab"},
	} {
		lookup := func(k string) (string, bool) { v, ok := tc.env[k]; return v, ok }
		if got := ciProvider(lookup); got != tc.want {
			t.Errorf("ciProvider(%v) = %q, want %q", tc.env, got, tc.want)
		}
	}
}

// The CI rules, checked through Main, so each case also checks its exit code.
func TestCIRules(t *testing.T) {
	dir := project(t, "spa", "production")
	ci := map[string]string{"GITHUB_ACTIONS": "true", "DEPLOY_SSH_KNOWN_HOSTS": pinnedHost}
	for _, tc := range []struct {
		name    string
		env     map[string]string
		args    []string
		code    int
		message string // in the error or its hint
	}{
		{"init needs --allow-ci", ci, []string{"init", "--force"}, exitRefused, "--allow-ci"},
		{"ssl needs --allow-ci", ci, []string{"ssl", "--force"}, exitRefused, "--allow-ci"},
		{"init runs with --allow-ci", ci, []string{"init", "--force", "--allow-ci"}, exitOK, ""},
		{"init runs outside CI", nil, []string{"init", "--force"}, exitOK, ""},
		{"destroy needs --confirm-domain", ci, []string{"destroy", "--force"}, exitRefused, "--confirm-domain=app.production.example.com"},
		{"a wrong --confirm-domain is refused", ci, []string{"destroy", "--confirm-domain=example.org"}, exitRefused, "does not match"},
		{"a wrong --confirm-domain is refused outside CI too", nil, []string{"destroy", "--confirm-domain=example.org"}, exitRefused, "does not match"},
		// It passes the rules and then finds no site on the fake host.
		{"destroy with --confirm-domain", ci, []string{"destroy", "--confirm-domain=app.production.example.com"}, exitPreflight, "run `local-deploy init` first"},
		{"cleanup needs DEPLOY_ALLOW_CI_CLEANUP", ci, []string{"cleanup", "--confirm-domain=app.production.example.com"}, exitRefused, "DEPLOY_ALLOW_CI_CLEANUP=true"},
		{"the host key must be pinned in CI", map[string]string{"CI": "true"}, []string{"status"}, exitUsage, "DEPLOY_SSH_KNOWN_HOSTS"},
		{"no prompt in CI", ci, []string{"deploy"}, exitRefused, "--force"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ta := newTestApp(t, dir, "y\n", tc.env)
			if code := ta.Main(t.Context(), tc.args); code != tc.code || !strings.Contains(ta.err.String(), tc.message) {
				t.Fatalf("%v = exit %d, want %d with %q:\n%s", tc.args, code, tc.code, tc.message, ta.err.String())
			}
		})
	}
}

// Everyone can read the logs of a public repository, so the mask must come before the address.
func TestGitHubLogHidesTheServer(t *testing.T) {
	refused := func(ip string) error {
		addr := &net.TCPAddr{IP: net.ParseIP(ip), Port: 22}
		return fmt.Errorf("dial ssh: %w", &net.OpError{Op: "dial", Net: "tcp", Addr: addr, Err: errors.New("connection refused")})
	}
	for _, tc := range []struct {
		name, host string
		ci         string // the variable that names the CI system
		dial       error
		masked     []string
	}{
		{"an address", "203.0.113.10", "GITHUB_ACTIONS", nil, []string{"203.0.113.10"}},
		{"a name, and the address in a connection error", "origin.example.net", "GITHUB_ACTIONS", refused("203.0.113.10"), []string{"origin.example.net", "203.0.113.10"}},
		{"a name that the domain shows", "production.example.com", "GITHUB_ACTIONS", nil, nil},
		{"the runner itself", "127.0.0.1", "GITHUB_ACTIONS", refused("127.0.0.1"), nil},
		{"GitLab has no such command", "203.0.113.10", "GITLAB_CI", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := project(t, "spa", "production")
			ta := newTestApp(t, dir, "", map[string]string{tc.ci: "true", "DEPLOY_SSH_KNOWN_HOSTS": pinnedHost})
			setHost(t, dir, tc.host)
			if tc.dial != nil {
				ta.Connect = func(context.Context, *config.Config, *ui.Prompter) (Conn, error) { return nil, tc.dial }
			}
			ta.Main(t.Context(), []string{"deploy", "--force"})

			log := ta.err.String()
			var masked []string
			for line := range strings.Lines(log) {
				if v, ok := strings.CutPrefix(line, "::add-mask::"); ok {
					masked = append(masked, strings.TrimSpace(v))
				}
			}
			if !slices.Equal(masked, tc.masked) {
				t.Fatalf("masked %q, want %q:\n%s", masked, tc.masked, log)
			}
			for _, v := range masked {
				if before, _, _ := strings.Cut(log, "::add-mask::"+v); strings.Contains(before, v) {
					t.Errorf("the log shows %s before it is masked:\n%s", v, log)
				}
			}
		})
	}
}

// setHost changes DEPLOY_HOST in the production env file of dir.
func setHost(t *testing.T, dir, host string) {
	t.Helper()
	name := filepath.Join(dir, ".env.deploy.production")
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	data = regexp.MustCompile(`(?m)^DEPLOY_HOST=.*$`).ReplaceAll(data, []byte("DEPLOY_HOST="+host))
	if err := os.WriteFile(name, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestExitCodes(t *testing.T) {
	dir := project(t, "spa", "production")
	for _, tc := range []struct {
		name string
		args []string
		code int
	}{
		{"unknown flag", []string{"deploy", "--nope"}, exitUsage},
		{"unknown command", []string{"deplyo"}, exitUsage},
		{"extra argument", []string{"status", "now"}, exitUsage},
		{"unknown environment", []string{"status", "-e", "staging"}, exitUsage},
		{"success", []string{"status"}, exitOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if code := newTestApp(t, dir, "", nil).Main(t.Context(), tc.args); code != tc.code {
				t.Fatalf("%v = exit %d, want %d", tc.args, code, tc.code)
			}
		})
	}

	t.Run("lock held", func(t *testing.T) {
		ta := newTestApp(t, dir, "", nil)
		ta.conn.lockErr = fmt.Errorf("lock app_production_example_com: %w", remote.ErrLockHeld)
		if code := ta.Main(t.Context(), []string{"deploy", "--force"}); code != exitLocked {
			t.Fatalf("deploy with the lock held = exit %d, want %d:\n%s", code, exitLocked, ta.err.String())
		}
	})

	// The kinds are matched through wrapping and hints.
	for err, want := range map[error]int{
		errors.New("ssh: handshake failed"):                                   exitError,
		fmt.Errorf("deploy: %w", usageError{errors.New("bad flag")}):          exitUsage,
		ui.WithHint(fmt.Errorf("x: %w", deploy.ErrPreflight), "hint"):         exitPreflight,
		fmt.Errorf("x: %w", deploy.ErrRelease):                                exitRelease,
		ui.WithHint(fmt.Errorf("live, but: %w", deploy.ErrFollowUp), "retry"): exitFollowUp,
		deploy.Refused(errors.New("no")):                                      exitRefused,
		ui.ErrAborted:                                                         exitRefused,
	} {
		if got := exitCode(err); got != want {
			t.Errorf("exitCode(%v) = %d, want %d", err, got, want)
		}
	}
}

func TestReadmeExitCodes(t *testing.T) {
	const (
		path  = "../../README.md"
		start = "<!-- exit-codes:start (generated by `go test ./internal/cli -run TestReadmeExitCodes -update`) -->\n"
		end   = "<!-- exit-codes:end -->"
	)
	if len(exitCodeDocs) != exitRefused+1 || slices.Contains(exitCodeDocs, "") {
		t.Fatal("every exit code needs a line in exitCodeDocs")
	}
	var table strings.Builder
	table.WriteString("| Code | Meaning |\n| :---: | :--- |\n")
	for code, doc := range exitCodeDocs {
		fmt.Fprintf(&table, "| %d | %s |\n", code, doc)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	readme := string(raw)
	i, j := strings.Index(readme, start), strings.Index(readme, end)
	if i < 0 || j < i {
		t.Fatal("README.md is missing the exit-codes markers")
	}
	want := readme[:i+len(start)] + table.String() + readme[j:]
	if want == readme {
		return
	}
	if *update {
		if err := os.WriteFile(path, []byte(want), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatal("README.md exit codes are out of date: run `go test ./internal/cli -run TestReadmeExitCodes -update`")
}

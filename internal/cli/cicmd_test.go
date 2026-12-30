package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/deploy"
	"github.com/geneowak/local-deploy/internal/drivers"
)

// ciProject is a deployed spa project whose env file also holds credentials and a runtime
// secret, on a fake host that has the live site.
func ciProject(t *testing.T, extra string) (dir string, conn *fakeConn) {
	t.Helper()
	dir = project(t, "spa", "production")
	envFile := filepath.Join(dir, ".env.deploy.production")
	data, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, "DEPLOY_SSH_KEY_FILE=~/.ssh/id_ed25519\nDEPLOY_PORT=2222\nAPI_TOKEN=runtime-secret\n"+extra...)
	if err := os.WriteFile(envFile, data, 0o600); err != nil {
		t.Fatal(err)
	}
	values, _ := config.ParseEnvBytes(data)
	cfg, _, err := config.Parse(values, config.Options{Defaults: driverDefaults, LookupEnv: func(string) (string, bool) { return "", false }})
	if err != nil {
		t.Fatal(err)
	}
	drv, _ := drivers.Lookup("spa")
	conn = &fakeConn{files: map[string]string{}}
	st := &deploy.State{
		AppType: drv.Name, WebServer: "nginx", DeployUser: cfg.User, Status: deploy.StatusActive, Domain: cfg.Domain,
		SanitizedDomain: cfg.SanitizedDomain, BluePort: 8090, GreenPort: 8091, ActiveSlot: deploy.Blue, ActiveImage: "x:1",
	}
	if err := deploy.SaveState(t.Context(), conn, cfg.AppDeployDir(), st); err != nil {
		t.Fatal(err)
	}
	return dir, conn
}

type execCall struct {
	cmd   string
	stdin string
}

// fakeExec answers gh and glab: replies maps a command line prefix to its output, and fail
// lists prefixes that fail.
func fakeExec(calls *[]execCall, replies map[string]string, fail ...string) func(context.Context, string, []string, []byte) ([]byte, error) {
	return func(_ context.Context, name string, args []string, stdin []byte) ([]byte, error) {
		line := name + " " + strings.Join(args, " ")
		*calls = append(*calls, execCall{line, string(stdin)})
		for _, f := range fail {
			if strings.HasPrefix(line, f) {
				return []byte("simulated: " + f), errors.New("exit status 1")
			}
		}
		for prefix, out := range replies {
			if strings.HasPrefix(line, prefix) {
				return []byte(out), nil
			}
		}
		return nil, nil
	}
}

func TestCISetup_GitHubPrivateRepoPrintsSecrets(t *testing.T) {
	dir, conn := ciProject(t, "")
	ta := newTestApp(t, dir, "", nil)
	ta.conn = conn
	var calls []execCall
	ta.Exec = fakeExec(&calls, map[string]string{"gh repo view": "PRIVATE\n"}, "gh api --silent repos/{owner}/{repo}/environments/production")

	if code := ta.Main(t.Context(), []string{"ci", "setup", "-e", "production", "--provider", "github", "--force", "--write-workflow"}); code != exitOK {
		t.Fatalf("exit %d:\n%s", code, ta.err.String())
	}
	out, stderr := ta.out.String(), ta.err.String()

	// Repository scope, with its caveats, since the private repository has no environment.
	if !strings.Contains(stderr, "_PRODUCTION suffix") || !strings.Contains(stderr, "write access") {
		t.Fatalf("stderr lacks the scope explanation or the caveats:\n%s", stderr)
	}
	// The CI config keeps settings and build args, and drops credentials and runtime secrets.
	cfgPart := between(out, "=== DEPLOY_CONFIG_PRODUCTION ===\n", "\n===")
	if !strings.Contains(cfgPart, "DEPLOY_DOMAIN=app.production.example.com") || !strings.Contains(cfgPart, "DEPLOY_PORT=2222") ||
		!strings.Contains(cfgPart, "VITE_API_URL=") || strings.Contains(cfgPart, "SSH_KEY") || strings.Contains(cfgPart, "API_TOKEN") {
		t.Fatalf("CI config:\n%s", cfgPart)
	}
	if !strings.Contains(stderr, "It leaves out API_TOKEN, DEPLOY_SSH_KEY_FILE") {
		t.Fatalf("stderr does not name the dropped keys:\n%s", stderr)
	}
	key := between(out, "=== DEPLOY_SSH_KEY_PRODUCTION ===\n", "\n===")
	if !strings.HasPrefix(key, "-----BEGIN OPENSSH PRIVATE KEY-----") {
		t.Fatalf("key:\n%s", out)
	}
	if pin := strings.TrimSpace(between(out, "=== DEPLOY_SSH_KNOWN_HOSTS_PRODUCTION ===\n", "\n===")); pin != pinnedHost {
		t.Fatalf("host pin %q", pin)
	}
	if strings.Contains(out, "SUDO_PASSWORD") || !strings.Contains(out, "gh secret set DEPLOY_SSH_KEY_PRODUCTION\n") {
		t.Fatalf("commands:\n%s", out)
	}
	if ak := conn.files[".ssh/authorized_keys"]; !strings.Contains(ak, `permitopen="127.0.0.1:8090",permitopen="127.0.0.1:8091"`) ||
		!strings.Contains(ak, "local-deploy-ci:app.production.example.com:2026-12-21") {
		t.Fatalf("authorized_keys:\n%s", ak)
	}
	wf, err := os.ReadFile(filepath.Join(dir, ".github", "workflows", "deploy-production.yml"))
	if err != nil || !strings.Contains(string(wf), "secrets.DEPLOY_CONFIG_PRODUCTION") || strings.Contains(string(wf), "environment:") {
		t.Fatalf("workflow (%v):\n%s", err, wf)
	}
	for _, c := range calls {
		if strings.Contains(c.cmd, "secret set") {
			t.Fatalf("stored a secret without --apply: %s", c.cmd)
		}
	}
}

func TestCISetup_GitLabApplyJSON(t *testing.T) {
	dir, conn := ciProject(t, "DEPLOY_PRIVILEGE=sudo\n")
	conn.sudoPW = "s3cret"
	ta := newTestApp(t, dir, "", nil)
	ta.conn = conn
	var calls []execCall
	ta.Exec = fakeExec(&calls, nil, "glab variable set DEPLOY_SSH_KEY_FILE") // exists already: updated instead

	code := ta.Main(t.Context(), []string{"ci", "setup", "--provider", "gitlab", "--apply", "--force", "--write-workflow", "-o", "json"})
	if code != exitOK {
		t.Fatalf("exit %d:\n%s", code, ta.err.String())
	}
	var r result
	if err := json.Unmarshal(ta.out.Bytes(), &r); err != nil {
		t.Fatalf("stdout is not the result: %v\n%s", err, ta.out.String())
	}
	if r.CI == nil || !r.CI.Applied || r.CI.Secrets != nil || r.CI.Environment != "production" || r.CI.Workflow != ".gitlab/deploy-production.yml" ||
		r.CI.Key == nil || r.CI.Key.Date != "2026-12-21" {
		t.Fatalf("result: %+v", r.CI)
	}
	stdin := map[string]string{}
	for _, c := range calls {
		stdin[c.cmd] = c.stdin
		if strings.Contains(c.cmd, "s3cret") {
			t.Fatalf("a secret is in a command line: %s", c.cmd)
		}
	}
	if stdin["glab variable set DEPLOY_SUDO_PASSWORD --scope production --protected --raw --masked"] != "s3cret" ||
		!strings.HasPrefix(stdin["glab variable update DEPLOY_SSH_KEY_FILE --scope production --protected --raw --type file"], "-----BEGIN OPENSSH") ||
		stdin["glab variable set DEPLOY_SSH_KNOWN_HOSTS_FILE --scope production --protected --raw --type file"] != pinnedHost+"\n" {
		t.Fatalf("glab calls: %+v", calls)
	}
	wf, err := os.ReadFile(filepath.Join(dir, ".gitlab", "deploy-production.yml"))
	if err != nil || !strings.Contains(string(wf), "DEPLOY_SUDO_PASSWORD is masked") {
		t.Fatalf("workflow (%v):\n%s", err, wf)
	}
}

// Creating a GitHub Environment that exists could reset its reviewers and branch rules.
func TestCISetup_KeepsTheGitHubEnvironment(t *testing.T) {
	const environment = "repos/{owner}/{repo}/environments/production"
	for _, tc := range []struct {
		name, lookup string // what gh answers when it fails; "" when the environment exists
		code         int
		create       bool
	}{
		{"exists", "", exitOK, false},
		{"missing", "gh: Not Found (HTTP 404)", exitOK, true},
		{"unknown", "gh: connect: network is unreachable", exitError, false},
	} {
		dir, conn := ciProject(t, "")
		ta := newTestApp(t, dir, "", nil)
		ta.conn = conn
		var calls []string
		ta.Exec = func(_ context.Context, name string, args []string, _ []byte) ([]byte, error) {
			line := name + " " + strings.Join(args, " ")
			calls = append(calls, line)
			if line == "gh api --silent "+environment && tc.lookup != "" {
				return []byte(tc.lookup), errors.New("exit status 1")
			}
			return nil, nil
		}
		code := ta.Main(t.Context(), []string{"ci", "setup", "--provider", "github", "--secret-scope", "environment", "--apply", "--force"})
		created := slices.Contains(calls, "gh api --silent -X PUT "+environment)
		if warned := strings.Contains(ta.err.String(), "has no rules yet"); warned != tc.create {
			t.Errorf("%s: warned about missing rules = %v, want %v", tc.name, warned, tc.create)
		}
		if code != tc.code || created != tc.create {
			t.Errorf("%s: exit %d, created %v, calls %q\n%s", tc.name, code, created, calls, ta.err.String())
		}
	}
}

func TestCISetup_PinsTheActionToTheRelease(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	for _, tc := range []struct{ version, commit, want string }{
		{"v0.1.0", sha, "geneowak/local-deploy@" + sha + " # v0.1.0\n"},
		{"v0.1.0", "", "geneowak/local-deploy@v0.1.0\n"}, // go install knows no commit
		{"", "", "geneowak/local-deploy@main\n"},
	} {
		oldVersion, oldCommit := version, commit
		t.Cleanup(func() { version, commit = oldVersion, oldCommit })
		version, commit = tc.version, tc.commit

		dir, conn := ciProject(t, "")
		ta := newTestApp(t, dir, "", nil)
		ta.conn = conn
		ta.Exec = fakeExec(new([]execCall), nil)
		if code := ta.Main(t.Context(), []string{"ci", "setup", "--provider", "github", "--force", "--write-workflow"}); code != exitOK {
			t.Fatalf("exit %d:\n%s", code, ta.err.String())
		}
		wf, err := os.ReadFile(filepath.Join(dir, ".github", "workflows", "deploy-production.yml"))
		if err != nil || !strings.Contains(string(wf), tc.want) {
			t.Errorf("version %q, commit %q: workflow (%v) lacks %q:\n%s", tc.version, tc.commit, err, tc.want, wf)
		}
	}
}

func TestCI_ListRotateRevoke(t *testing.T) {
	dir, conn := ciProject(t, "")
	run := func(args ...string) (*testApp, int) {
		ta := newTestApp(t, dir, "", nil)
		ta.conn = conn
		var calls []execCall
		ta.Exec = fakeExec(&calls, map[string]string{"gh repo view": "PUBLIC"})
		return ta, ta.Main(t.Context(), args)
	}
	if ta, code := run("ci", "list"); code != exitOK || !strings.Contains(ta.out.String(), "has no CI deploy keys") {
		t.Fatalf("list before setup: exit %d\n%s%s", code, ta.out.String(), ta.err.String())
	}
	if ta, code := run("ci", "setup", "--provider", "github", "--force"); code != exitOK || !strings.Contains(ta.out.String(), `secrets of the GitHub Environment "production"`) {
		t.Fatalf("setup: exit %d\n%s%s", code, ta.out.String(), ta.err.String())
	}
	if ta, code := run("ci", "rotate", "--provider", "github", "--force", "-o", "json"); code != exitOK || !strings.Contains(ta.out.String(), `"removed": [`) {
		t.Fatalf("rotate: exit %d\n%s%s", code, ta.out.String(), ta.err.String())
	}
	ta, code := run("ci", "list")
	if code != exitOK || strings.Count(ta.out.String(), "SHA256:") != 1 || !strings.Contains(ta.out.String(), "2026-12-21") {
		t.Fatalf("list after rotate: exit %d\n%s%s", code, ta.out.String(), ta.err.String())
	}
	if _, code := run("ci", "revoke"); code != exitUsage {
		t.Fatalf("revoke without a date or --all = exit %d", code)
	}
	if ta, code := run("ci", "revoke", "--all"); code != exitOK || strings.Contains(conn.files[".ssh/authorized_keys"], "local-deploy-ci") {
		t.Fatalf("revoke --all: exit %d\n%s", code, ta.err.String())
	}
}

func TestCI_RefusedInCI(t *testing.T) {
	dir, conn := ciProject(t, "")
	ta := newTestApp(t, dir, "", map[string]string{"GITHUB_ACTIONS": "true", "DEPLOY_SSH_KNOWN_HOSTS": pinnedHost})
	ta.conn = conn
	if code := ta.Main(t.Context(), []string{"ci", "setup", "--provider", "github"}); code != exitRefused || !strings.Contains(ta.err.String(), "--allow-ci") {
		t.Fatalf("exit %d:\n%s", code, ta.err.String())
	}
	if code := newTestApp(t, dir, "", nil).Main(t.Context(), []string{"ci", "setup"}); code != exitUsage {
		t.Fatalf("setup without --provider = exit %d", code)
	}
	other := filepath.Join(t.TempDir(), "ci.env")
	data, _ := os.ReadFile(filepath.Join(dir, ".env.deploy.production"))
	if err := os.WriteFile(other, data, 0o600); err != nil {
		t.Fatal(err)
	}
	ta = newTestApp(t, dir, "", nil)
	if code := ta.Main(t.Context(), []string{"ci", "setup", "--provider", "github", "--config", other}); code != exitUsage || !strings.Contains(ta.err.String(), "pass -e") {
		t.Fatalf("setup with an env file of no environment = exit %d:\n%s", code, ta.err.String())
	}
}

func between(s, start, end string) string {
	_, rest, _ := strings.Cut(s, start)
	v, _, _ := strings.Cut(rest, end)
	return v
}

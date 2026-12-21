package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/deploy"
	"github.com/geneowak/local-deploy/internal/docker"
	"github.com/geneowak/local-deploy/internal/proxy"
	"github.com/geneowak/local-deploy/internal/ui"
)

// fakeConn is a host with nothing deployed on it, unless files holds a site.
type fakeConn struct {
	closed  bool
	lockErr error             // returned by Lock
	files   map[string]string // what ReadFile and WriteFile see; nil: no files
	sudoPW  string            // the sudo password; "" means passwordless sudo
}

func (*fakeConn) HostKeyLine() string                            { return pinnedHost }
func (c *fakeConn) SudoPassword(context.Context) (string, error) { return c.sudoPW, nil }

func (*fakeConn) Run(context.Context, string) (string, error)     { return "", nil }
func (*fakeConn) RunSudo(context.Context, string) (string, error) { return "", nil }
func (*fakeConn) Privileged(context.Context, string, []string, []byte) (string, error) {
	return "", nil
}
func (c *fakeConn) PrivilegeMode(context.Context) (string, error) {
	if c.sudoPW != "" {
		return "sudo", nil
	}
	return "sudo-nopasswd", nil
}
func (*fakeConn) RunStreaming(_ context.Context, _ string, stdin io.Reader, _, _ io.Writer) error {
	if stdin != nil {
		_, _ = io.Copy(io.Discard, stdin)
	}
	return nil
}
func (c *fakeConn) ReadFile(_ context.Context, name string) ([]byte, error) {
	if data, ok := c.files[name]; ok {
		return []byte(data), nil
	}
	return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrNotExist}
}
func (c *fakeConn) WriteFile(_ context.Context, name string, data []byte, _ fs.FileMode) error {
	if c.files != nil {
		c.files[name] = string(data)
	}
	return nil
}
func (*fakeConn) DialTCP(context.Context, string) (net.Conn, error) {
	return nil, errors.New("no network")
}
func (*fakeConn) Platform(context.Context) (string, error) { return "linux/amd64", nil }
func (c *fakeConn) Lock(context.Context, string, time.Duration) (deploy.Lock, error) {
	if c.lockErr != nil {
		return nil, c.lockErr
	}
	return nopLock{}, nil
}

type nopLock struct{}

func (nopLock) Err() error                        { return nil }
func (nopLock) Release() error                    { return nil }
func (*fakeConn) Reconnect(context.Context) error { return nil }
func (c *fakeConn) Close() error {
	c.closed = true
	return nil
}

type nopProxy struct{}

func (nopProxy) Install(context.Context) error                       { return nil }
func (nopProxy) ApplySite(context.Context, proxy.Site) error         { return nil }
func (nopProxy) SwitchUpstream(context.Context, proxy.Site) error    { return nil }
func (nopProxy) EnableTLS(context.Context, proxy.Site, string) error { return nil }
func (nopProxy) RemoveSite(context.Context, proxy.Site) error        { return nil }
func (nopProxy) DeleteCertificate(context.Context, proxy.Site) error { return nil }
func (nopProxy) Status(context.Context, proxy.Site) (proxy.Status, error) {
	return proxy.Status{ServiceActive: true}, nil
}

type nopDocker struct{}

func (nopDocker) CheckDaemon(context.Context) (string, error)              { return "linux/amd64", nil }
func (nopDocker) Build(context.Context, docker.BuildSpec, io.Writer) error { return nil }
func (nopDocker) InspectSize(context.Context, string) (int64, error)       { return 1, nil }
func (nopDocker) Save(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("x")), nil
}

// testApp is an App in dir whose connections are recorded instead of dialed.
type testApp struct {
	*App
	out, err  *bytes.Buffer
	connected []*config.Config
	conn      *fakeConn
}

func newTestApp(t *testing.T, dir, input string, env map[string]string) *testApp {
	t.Helper()
	ta := &testApp{out: &bytes.Buffer{}, err: &bytes.Buffer{}, conn: &fakeConn{}}
	ta.App = &App{
		In:       strings.NewReader(input),
		Terminal: input != "", // answers stand for a user at a terminal
		Out:      ta.out,
		Err:      ta.err,
		Dir:      dir,
		LookupEnv: func(k string) (string, bool) {
			v, ok := env[k]
			return v, ok
		},
		Connect: func(_ context.Context, cfg *config.Config, _ *ui.Prompter) (Conn, error) {
			ta.connected = append(ta.connected, cfg)
			return ta.conn, nil
		},
		Docker: nopDocker{},
		Proxy:  func(deploy.Host) proxy.Proxy { return nopProxy{} },
		Now:    func() time.Time { return time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC) },
	}
	return ta
}

// project scaffolds an app in a new directory and creates the named environments from
// its example env file.
func project(t *testing.T, app string, envs ...string) string {
	t.Helper()
	dir := t.TempDir()
	if err := newTestApp(t, dir, "", nil).Run(t.Context(), []string{"setup", app}); err != nil {
		t.Fatalf("setup %s: %v", app, err)
	}
	example, err := os.ReadFile(filepath.Join(dir, ".env.deploy.example"))
	if err != nil {
		t.Fatal(err)
	}
	for _, env := range envs {
		data := strings.ReplaceAll(string(example), "example.com", env+".example.com")
		data += "DEPLOY_HEALTH_TIMEOUT=1\nDEPLOY_HEALTH_INTERVAL=1\nDEPLOY_HEALTH_INITIAL_DELAY=0\n" // fail fast
		if err := os.WriteFile(filepath.Join(dir, ".env.deploy."+env), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestSetup(t *testing.T) {
	dir := t.TempDir()
	ta := newTestApp(t, dir, "", nil)
	if err := ta.Run(t.Context(), []string{"setup", "go"}); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"Dockerfile", "docker-compose.deploy.yml", ".env.deploy.example", ".gitignore"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("setup did not create %s", f)
		}
	}
	if !strings.Contains(ta.out.String(), "created Dockerfile") || !strings.Contains(ta.out.String(), "local-deploy check") {
		t.Fatalf("setup output:\n%s", ta.out.String())
	}

	if err := newTestApp(t, dir, "", nil).Run(t.Context(), []string{"setup", "go"}); err == nil {
		t.Fatal("setup replaced existing files without --force")
	}
	err := newTestApp(t, dir, "", nil).Run(t.Context(), []string{"setup", "rails"})
	if err == nil || !strings.Contains(ui.Hint(err), "local-deploy drivers") {
		t.Fatalf("setup rails = %v (hint %q)", err, ui.Hint(err))
	}
	if err := newTestApp(t, dir, "", nil).Run(t.Context(), []string{"setup"}); err == nil {
		t.Fatal("setup without an app was accepted")
	}
}

func TestDriversAndVersion(t *testing.T) {
	ta := newTestApp(t, t.TempDir(), "", nil)
	if err := ta.Run(t.Context(), []string{"drivers"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"generic", "go", "laravel", "spa"} {
		if !strings.Contains(ta.out.String(), name+" ") {
			t.Errorf("drivers output lacks %s:\n%s", name, ta.out.String())
		}
	}
	ta.out.Reset()
	if err := ta.Run(t.Context(), []string{"version"}); err != nil || !strings.HasPrefix(ta.out.String(), "local-deploy ") {
		t.Fatalf("version = %q, %v", ta.out.String(), err)
	}

	info := &debug.BuildInfo{Main: debug.Module{Version: "v0.3.0"}, Settings: []debug.BuildSetting{
		{Key: "vcs.revision", Value: "0123456789abcdef0123"}, {Key: "vcs.modified", Value: "true"},
	}}
	if got := versionString(info); got != "local-deploy v0.3.0 (0123456789ab, modified)" {
		t.Errorf("versionString = %q", got)
	}
	pseudo := &debug.BuildInfo{Main: debug.Module{Version: "v0.0.0-20261221152122-0123456789ab+dirty"}, Settings: info.Settings}
	if got := versionString(pseudo); got != "local-deploy v0.0.0-20261221152122-0123456789ab+dirty" {
		t.Errorf("versionString(pseudo-version) = %q", got)
	}
	if got := versionString(&debug.BuildInfo{Main: debug.Module{Version: "(devel)"}}); got != "local-deploy dev" {
		t.Errorf("versionString(devel) = %q", got)
	}
	if got := versionString(nil); got != "local-deploy dev" {
		t.Errorf("versionString(nil) = %q", got)
	}
}

// The workflows `ci setup` writes pin the release the binary came from, also when it was
// installed with `go install …@v0.3.0`.
func TestReleaseVersion(t *testing.T) {
	for v, want := range map[string]string{
		"v0.3.0":                             "v0.3.0",
		"v1.2.0-rc.1":                        "v1.2.0-rc.1",
		"(devel)":                            "",
		"":                                   "",
		"v0.0.0-20261221152122-0123456789ab": "",
		"v0.0.0-20261221152122-0123456789ab+dirty":  "",
		"v0.3.1-0.20261221152122-0123456789ab":      "",
		"v0.3.0-rc.1.0.20261221152122-0123456789ab": "",
		"v0.3.0+dirty": "",
	} {
		if got := releaseVersion(&debug.BuildInfo{Main: debug.Module{Version: v}}); got != want {
			t.Errorf("releaseVersion(%q) = %q, want %q", v, got, want)
		}
	}
	if got := releaseVersion(nil); got != "" {
		t.Errorf("releaseVersion(nil) = %q", got)
	}
}

func TestEnvironmentSelection(t *testing.T) {
	one := project(t, "spa", "production")
	ta := newTestApp(t, one, "", nil)
	if err := ta.Run(t.Context(), []string{"check"}); err != nil {
		t.Fatalf("check with one environment: %v", err)
	}
	if len(ta.connected) != 1 || ta.connected[0].Domain != "app.production.example.com" || !ta.conn.closed {
		t.Fatalf("connected = %+v, closed = %v", ta.connected, ta.conn.closed)
	}

	two := project(t, "spa", "production", "staging")
	if err := newTestApp(t, two, "", nil).Run(t.Context(), []string{"check"}); err == nil || !strings.Contains(err.Error(), "-e <env>") {
		t.Fatalf("check with two environments and no -e = %v", err)
	}
	ta = newTestApp(t, two, "", nil)
	if err := ta.Run(t.Context(), []string{"check", "-e", "staging"}); err != nil || ta.connected[0].Domain != "app.staging.example.com" {
		t.Fatalf("check -e staging = %v, %+v", err, ta.connected)
	}
	if err := newTestApp(t, two, "", nil).Run(t.Context(), []string{"status", "-e", "qa"}); err == nil {
		t.Fatal("a missing environment was accepted")
	}
	ta = newTestApp(t, two, "", nil)
	if err := ta.Run(t.Context(), []string{"check", "-c", ".env.deploy.staging"}); err != nil || ta.connected[0].Domain != "app.staging.example.com" {
		t.Fatalf("check -c = %v", err)
	}
}

func TestFlagsOverrideSettings(t *testing.T) {
	dir := project(t, "go", "production")
	ta := newTestApp(t, dir, "", nil)
	// The overrides reach the config. The fake host has no site, so the deploy connects and
	// then stops at its first host check.
	err := ta.Run(t.Context(), []string{"deploy", "--force", "--platform", "linux/amd64", "--keep-releases", "5", "--ssl-email", "ops@example.com"})
	if err == nil || !strings.Contains(err.Error(), "not set up") {
		t.Fatalf("deploy = %v, want it to reach the host", err)
	}
	cfg := ta.connected[0]
	if cfg.Platform != "linux/amd64" || cfg.KeepReleases != 5 || cfg.SSLEmail != "ops@example.com" {
		t.Fatalf("overrides not applied: %+v", cfg)
	}
	err = newTestApp(t, dir, "", nil).Run(t.Context(), []string{"deploy", "--transfer", "carrier-pigeon"})
	if err == nil || !strings.Contains(err.Error(), "DEPLOY_TRANSFER_MODE") {
		t.Fatalf("deploy --transfer carrier-pigeon = %v", err)
	}

	ta = newTestApp(t, dir, "", nil)
	_ = ta.Run(t.Context(), []string{"init", "--force", "--ufw=false"})
	if ta.connected[0].UFW {
		t.Fatal("--ufw=false did not turn UFW off")
	}
	ta = newTestApp(t, dir, "", nil)
	_ = ta.Run(t.Context(), []string{"init", "--force"})
	if !ta.connected[0].UFW {
		t.Fatal("init without --ufw ignored the DEPLOY_UFW default")
	}
	if err := newTestApp(t, dir, "", nil).Run(t.Context(), []string{"logs", "--service", "x", "--all"}); err == nil {
		t.Fatal("logs --service with --all was accepted")
	}
	if err := newTestApp(t, dir, "", nil).Run(t.Context(), []string{"logs", "--tail", "-1"}); err == nil {
		t.Fatal("a negative --tail was accepted")
	}
}

func TestRollback_RefusedBeforeConnecting(t *testing.T) {
	dir := project(t, "laravel", "production")
	ta := newTestApp(t, dir, "", nil)
	err := ta.Run(t.Context(), []string{"rollback", "--force"})
	if err == nil || !strings.Contains(err.Error(), "not available for laravel") || !strings.Contains(ui.Hint(err), "fix forward") {
		t.Fatalf("rollback = %v (hint %q)", err, ui.Hint(err))
	}
	if len(ta.connected) != 0 {
		t.Fatal("a refused rollback connected to the server")
	}
}

func TestStatusJSON_OnlyJSONOnStdout(t *testing.T) {
	dir := project(t, "spa", "production")
	ta := newTestApp(t, dir, "", nil)
	if code := ta.Main(t.Context(), []string{"status", "--output", "json"}); code != exitOK {
		t.Fatalf("exit %d: %s", code, ta.err.String())
	}
	var r struct{ Status *deploy.StatusReport }
	if err := json.Unmarshal(ta.out.Bytes(), &r); err != nil || r.Status == nil || r.Status.Initialized {
		t.Fatalf("stdout is not the JSON result: %v\n%s", err, ta.out.String())
	}

	ta = newTestApp(t, dir, "", nil)
	if err := ta.Run(t.Context(), []string{"status"}); err != nil || !strings.Contains(ta.out.String(), "not initialized") {
		t.Fatalf("status = %v\n%s", err, ta.out.String())
	}
}

func TestPrompts(t *testing.T) {
	dir := project(t, "spa", "production")

	ta := newTestApp(t, dir, "n\n", nil)
	if err := ta.Run(t.Context(), []string{"deploy"}); !errors.Is(err, ui.ErrAborted) {
		t.Fatalf("declined deploy = %v", err)
	}
	if !strings.Contains(ta.err.String(), "Deploy spa to app.production.example.com") || ta.out.Len() != 0 {
		t.Fatalf("the prompt must go to stderr only:\nstdout: %q\nstderr: %q", ta.out.String(), ta.err.String())
	}

	for _, args := range [][]string{{"deploy", "--no-tty"}, {"rollback"}} {
		env := map[string]string{}
		if args[0] == "rollback" {
			env["CI"] = "true" // CI implies --no-tty
			env["DEPLOY_SSH_KNOWN_HOSTS"] = pinnedHost
		}
		err := newTestApp(t, dir, "y\n", env).Run(t.Context(), args)
		if !errors.Is(err, ui.ErrNotInteractive) || !strings.Contains(ui.Hint(err), "--force") {
			t.Errorf("%v = %v (hint %q)", args, err, ui.Hint(err))
		}
	}
}

func TestUnknownDriverInEnvFile(t *testing.T) {
	dir := project(t, "spa", "production")
	file := filepath.Join(dir, ".env.deploy.production")
	data, _ := os.ReadFile(file)
	if err := os.WriteFile(file, []byte(strings.Replace(string(data), "DEPLOY_APP=spa", "DEPLOY_APP=rails", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	err := newTestApp(t, dir, "", nil).Run(t.Context(), []string{"check"})
	if err == nil || !strings.Contains(err.Error(), `unknown DEPLOY_APP "rails"`) || ui.Hint(err) == "" {
		t.Fatalf("check = %v (hint %q)", err, ui.Hint(err))
	}
}

func TestEnvFileInGitGetsHint(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := project(t, "spa", "production")
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	err := newTestApp(t, dir, "", nil).Run(t.Context(), []string{"check"})
	if !errors.Is(err, config.ErrEnvFileNotIgnored) || !strings.Contains(ui.Hint(err), ".gitignore") {
		t.Fatalf("un-ignored: %v (hint %q)", err, ui.Hint(err))
	}

	git("add", ".env.deploy.production")
	err = newTestApp(t, dir, "", nil).Run(t.Context(), []string{"check"})
	if !errors.Is(err, config.ErrEnvFileTracked) || !strings.Contains(ui.Hint(err), "git rm --cached .env.deploy.production") {
		t.Fatalf("tracked: %v (hint %q)", err, ui.Hint(err))
	}
}

// Without a terminal nothing prompts, even if stdin has data: a needed confirmation fails
// with the flag to pass, instead of reading the input or EOF as an answer.
func TestNoTerminalNeverPrompts(t *testing.T) {
	dir := project(t, "spa", "production")
	ta := newTestApp(t, dir, "y\n", nil)
	ta.Terminal = false
	err := ta.Run(t.Context(), []string{"deploy"})
	if !errors.Is(err, ui.ErrNotInteractive) || !strings.Contains(ui.Hint(err), "--force") {
		t.Fatalf("deploy without a terminal = %v (hint %q)", err, ui.Hint(err))
	}
}

// The resolved address reaches the connection, and DEPLOY_HOST stays as written.
func TestSSHConfigReachesConnect(t *testing.T) {
	dir := project(t, "spa", "production")
	file := filepath.Join(dir, ".env.deploy.production")
	data, _ := os.ReadFile(file)
	lines := strings.Split(string(data), "\n")
	for i, l := range lines {
		switch {
		case strings.HasPrefix(l, "DEPLOY_HOST="):
			lines[i] = "DEPLOY_HOST=prod"
		case strings.HasPrefix(l, "DEPLOY_PORT="):
			lines[i] = ""
		}
	}
	if err := os.WriteFile(file, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	ta := newTestApp(t, dir, "", nil)
	ta.SSHConfigFile = filepath.Join(t.TempDir(), "ssh_config")
	if err := os.WriteFile(ta.SSHConfigFile, []byte("Host prod\n  HostName 203.0.113.5\n  Port 2222\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ta.Run(t.Context(), []string{"status"}); err != nil {
		t.Fatal(err)
	}
	if c := ta.connected[0]; c.Host != "prod" || c.HostName != "203.0.113.5" || c.Port != 2222 {
		t.Fatalf("connected with host %q, hostname %q, port %d", c.Host, c.HostName, c.Port)
	}
}

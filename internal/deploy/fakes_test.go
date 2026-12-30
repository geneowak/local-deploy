package deploy_test

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/deploy"
	"github.com/geneowak/local-deploy/internal/docker"
	"github.com/geneowak/local-deploy/internal/drivers"
	"github.com/geneowak/local-deploy/internal/proxy"
	"github.com/geneowak/local-deploy/internal/setup"
	"github.com/geneowak/local-deploy/internal/ui"
)

// fakeHost is an in-memory deployment host. It keeps files in a map and answers the
// handful of commands whose output the engine parses.
type fakeHost struct {
	mu             sync.Mutex
	platform       string
	files          map[string]string
	cmds           []string
	sudoCmds       []string
	privileged     []string // helper actions: "<action> <args...>"
	ssOutput       string   // `ss -tlnH` listeners
	sshdPort       string   // the port in $SSH_CONNECTION
	psOutput       string   // `docker compose ps --format json`
	imagesOut      string   // `docker image ls`
	logsOutput     string   // streamed by RunStreaming
	loaded         int      // images received by `docker load`
	dialTarget     string   // where DialTCP really connects
	failOn         string   // Run fails for commands containing this
	failWrite      string   // WriteFile fails for names ending in this
	lostReply      string   // WriteFile writes names ending in this, but reports an error
	dropUpload     bool     // the next image file upload stops halfway, dropping the connection
	onReconnect    func()   // runs during Reconnect
	inspectOut     string   // `docker inspect` of a slot container: "<status> <exit code> <restarts>"
	reconnected    int
	locks          int // currently held
	held           map[string]bool
	lockLost       bool // held locks report that they were lost
	noDockerAccess bool // docker info fails, as before the user joined the docker group
}

var _ deploy.Host = (*fakeHost)(nil)

func newFakeHost() *fakeHost {
	return &fakeHost{platform: "linux/arm64", files: map[string]string{}, held: map[string]bool{}}
}

func (f *fakeHost) Run(_ context.Context, cmd string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cmds = append(f.cmds, cmd)
	switch {
	case f.failOn != "" && strings.Contains(cmd, f.failOn):
		return "", fmt.Errorf("simulated failure of %q", f.failOn)
	case strings.Contains(cmd, "/*/state.json"):
		var out strings.Builder
		for name, data := range f.files {
			if strings.HasSuffix(name, "/state.json") {
				out.WriteString("\n---local-deploy-state--- " + name + "\n" + data)
			}
		}
		return out.String(), nil
	case strings.HasPrefix(cmd, "stat -c %s "):
		return fmt.Sprint(len(f.files[firstQuoted(cmd)])), nil
	case strings.Contains(cmd, " && mv -f shared/.env.next shared/.env && "):
		dir := firstQuoted(cmd)
		f.files[dir+"/shared/.env"] = f.files[dir+"/shared/.env.next"]
		f.files[dir+"/docker-compose.yml"] = f.files[dir+"/docker-compose.yml.next"]
		for _, name := range []string{"/shared/.env.next", "/docker-compose.yml.next", "/docker-compose.release.yml"} {
			delete(f.files, dir+name)
		}
	case strings.HasPrefix(cmd, `printf '%s\n' `) && strings.Contains(cmd, " >> "): // append a line
		i := strings.LastIndex(cmd, " >> ")
		f.files[unquote(cmd[i+len(" >> "):])] += unquote(strings.TrimPrefix(cmd[:i], `printf '%s\n' `)) + "\n"
	case strings.HasPrefix(cmd, "tail -n "):
		var n int
		fmt.Sscan(strings.TrimPrefix(cmd, "tail -n "), &n)
		lines := strings.SplitAfter(strings.TrimSuffix(f.files[firstQuoted(cmd)], "\n"), "\n")
		return strings.Join(lines[max(0, len(lines)-n):], ""), nil
	case strings.HasPrefix(cmd, "rm -f '"):
		for _, name := range strings.Split(strings.TrimPrefix(cmd, "rm -f "), " ") {
			delete(f.files, strings.Trim(name, "'"))
		}
	case strings.HasPrefix(cmd, "docker load -i "):
		f.loaded++
	case strings.Contains(cmd, "${SSH_CONNECTION"):
		return f.sshdPort + "\n", nil
	case strings.Contains(cmd, "ss -tlnH"):
		return f.ssOutput, nil
	case strings.HasPrefix(cmd, "docker info"):
		if f.noDockerAccess {
			return "", errors.New("permission denied while trying to connect to the Docker daemon socket")
		}
		return "29.1.0\n", nil
	case strings.Contains(cmd, "docker compose version"):
		return "Docker Compose version v2.29.7\n", nil
	case strings.Contains(cmd, "ps -a --format json"):
		return f.psOutput, nil
	case strings.Contains(cmd, "docker inspect --format"):
		return f.inspectOut, nil
	case strings.Contains(cmd, "docker image ls"):
		return f.imagesOut, nil
	case strings.Contains(cmd, "logs --tail 100"):
		return "FATAL: simulated boot failure\n", nil
	}
	return "", nil
}

// unquote reverses the shell quoting of one word, as quote does it.
func unquote(word string) string {
	return strings.ReplaceAll(strings.TrimSuffix(strings.TrimPrefix(word, "'"), "'"), `'\''`, "'")
}

// firstQuoted returns the first single-quoted word of cmd.
func firstQuoted(cmd string) string {
	_, rest, _ := strings.Cut(cmd, "'")
	word, _, _ := strings.Cut(rest, "'")
	return word
}

func (f *fakeHost) RunSudo(_ context.Context, cmd string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sudoCmds = append(f.sudoCmds, cmd)
	return "", nil
}

func (f *fakeHost) Privileged(_ context.Context, action string, args []string, _ []byte) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.privileged = append(f.privileged, strings.Join(append([]string{action}, args...), " "))
	return "", nil
}

func (f *fakeHost) PrivilegeMode(context.Context) (string, error) { return "helper", nil }

func (f *fakeHost) RunStreaming(_ context.Context, cmd string, stdin io.Reader, stdout, _ io.Writer) error {
	var data []byte
	if stdin != nil {
		var err error
		if data, err = io.ReadAll(stdin); err != nil {
			return err
		}
	}
	f.mu.Lock()
	f.cmds = append(f.cmds, cmd)
	switch {
	case cmd == "docker load":
		f.loaded++
	case strings.HasPrefix(cmd, "cat > "), strings.HasPrefix(cmd, "cat >> "): // an image file upload
		if f.dropUpload {
			f.dropUpload = false
			f.files[firstQuoted(cmd)] += string(data[:len(data)/2])
			f.mu.Unlock()
			return errors.New("simulated dropped connection")
		}
		f.files[firstQuoted(cmd)] += string(data)
	}
	out := f.logsOutput
	f.mu.Unlock()
	if stdout != nil && strings.Contains(cmd, " logs ") {
		_, _ = io.WriteString(stdout, out)
	}
	return nil
}

func (f *fakeHost) ReadFile(_ context.Context, name string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.files[name]
	if !ok {
		return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrNotExist}
	}
	return []byte(data), nil
}

func (f *fakeHost) WriteFile(_ context.Context, name string, data []byte, _ fs.FileMode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failWrite != "" && strings.HasSuffix(name, f.failWrite) {
		return fmt.Errorf("simulated failure writing %s", name)
	}
	f.files[name] = string(data)
	if f.lostReply != "" && strings.HasSuffix(name, f.lostReply) {
		return fmt.Errorf("simulated lost connection after writing %s", name)
	}
	return nil
}

func (f *fakeHost) file(name string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.files[name]
}

func (f *fakeHost) DialTCP(ctx context.Context, addr string) (net.Conn, error) {
	f.mu.Lock()
	if f.dialTarget != "" {
		addr = f.dialTarget
	}
	f.mu.Unlock()
	var d net.Dialer
	return d.DialContext(ctx, "tcp", addr)
}

func (f *fakeHost) Platform(context.Context) (string, error) { return f.platform, nil }

func (f *fakeHost) Lock(_ context.Context, name string, _ time.Duration) (deploy.Lock, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.held[name] {
		return nil, fmt.Errorf("lock %s already held", name)
	}
	f.held[name] = true
	f.locks++
	return &fakeLock{host: f, name: name}, nil
}

// fakeLock is a lock on fakeHost; setting host.lockLost makes it report a lost lock.
type fakeLock struct {
	host     *fakeHost
	name     string
	released bool
}

func (l *fakeLock) Err() error {
	l.host.mu.Lock()
	defer l.host.mu.Unlock()
	if l.host.lockLost {
		return errors.New("lost the remote lock")
	}
	return nil
}

func (l *fakeLock) Release() error {
	l.host.mu.Lock()
	defer l.host.mu.Unlock()
	if !l.released {
		l.released = true
		l.host.locks--
		delete(l.host.held, l.name)
	}
	return nil
}

func (f *fakeHost) Reconnect(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.locks > 0 { // a real reconnect ends the sessions that hold locks
		return errors.New("reconnect while holding a lock")
	}
	f.reconnected++
	if f.onReconnect != nil {
		f.onReconnect()
	}
	return nil
}

func (f *fakeHost) allCmds() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.cmds, "\n")
}

// serveHealth makes the host's slots answer with status.
func (f *fakeHost) serveHealth(t *testing.T, status int) {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	t.Cleanup(ts.Close)
	f.mu.Lock()
	f.dialTarget = ts.Listener.Addr().String()
	f.mu.Unlock()
}

type fakeDocker struct {
	builds   []docker.BuildSpec
	platform string // the daemon's; default linux/arm64, like the fake host
	failWith error  // Build fails with it
}

func (d *fakeDocker) CheckDaemon(context.Context) (string, error) {
	return cmp.Or(d.platform, "linux/arm64"), nil
}
func (d *fakeDocker) Build(_ context.Context, spec docker.BuildSpec, _ io.Writer) error {
	d.builds = append(d.builds, spec)
	return d.failWith
}
func (d *fakeDocker) InspectSize(context.Context, string) (int64, error) { return 5, nil }
func (d *fakeDocker) Save(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("image")), nil
}

type fakeProxy struct {
	siteExists   bool
	certExists   bool
	active       bool
	applied      []proxy.Site
	switched     []proxy.Site
	tls          []proxy.Site
	removedSites []string
	deletedCerts []string
	failApply    bool // ApplySite fails, as when nginx -t rejects the site
	lostReply    bool // ApplySite and SwitchUpstream move traffic, but report an error once
	failSwitch   bool // SwitchUpstream fails, changing nothing
	failTLS      bool // EnableTLS fails, as when the challenge does not arrive
	live         int  // the port nginx sends traffic to
}

// move sends traffic to site.Port.
func (p *fakeProxy) move(site proxy.Site) error {
	p.live = site.Port
	if p.lostReply {
		p.lostReply = false
		return errors.New("simulated lost connection after moving traffic")
	}
	return nil
}

var _ proxy.Proxy = (*fakeProxy)(nil)

func (p *fakeProxy) Install(context.Context) error {
	p.active = true
	return nil
}

func (p *fakeProxy) ApplySite(_ context.Context, site proxy.Site) error {
	if _, err := proxy.Render(site); err != nil {
		return err
	}
	if p.failApply {
		return errors.New("simulated nginx -t failure")
	}
	p.siteExists = true
	p.applied = append(p.applied, site)
	return p.move(site)
}

func (p *fakeProxy) SwitchUpstream(_ context.Context, site proxy.Site) error {
	if p.failSwitch {
		return errors.New("simulated failure to switch the upstream")
	}
	p.switched = append(p.switched, site)
	return p.move(site)
}

func (p *fakeProxy) EnableTLS(_ context.Context, site proxy.Site, _ string) error {
	if p.failTLS {
		return errors.New("simulated certbot failure")
	}
	p.certExists, p.siteExists = true, true
	p.tls = append(p.tls, site)
	return nil
}

func (p *fakeProxy) RemoveSite(_ context.Context, site proxy.Site) error {
	p.siteExists = false
	p.removedSites = append(p.removedSites, site.Name)
	return nil
}

func (p *fakeProxy) DeleteCertificate(_ context.Context, site proxy.Site) error {
	p.certExists = false
	p.deletedCerts = append(p.deletedCerts, site.Domain)
	return nil
}

func (p *fakeProxy) Status(context.Context, proxy.Site) (proxy.Status, error) {
	var expires time.Time
	if p.certExists {
		expires = time.Date(2027, 2, 11, 0, 0, 0, 0, time.UTC)
	}
	return proxy.Status{ServiceActive: p.active, SiteConfigured: p.siteExists, UpstreamPort: p.live, CertExists: p.certExists, CertExpiresAt: expires}, nil
}

// env is a test environment: fakes plus the console output and the user's typed answers.
type env struct {
	host   *fakeHost
	proxy  *fakeProxy
	docker *fakeDocker
	out    *bytes.Buffer
	clock  time.Time
}

func newEnv() *env {
	return &env{
		host:   newFakeHost(),
		proxy:  &fakeProxy{},
		docker: &fakeDocker{},
		out:    &bytes.Buffer{},
		clock:  time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC),
	}
}

// deps returns Deps whose prompts read answers; an empty answers means no terminal.
func (e *env) deps(answers string) deploy.Deps {
	return deploy.Deps{
		Host:    e.host,
		Proxy:   e.proxy,
		Docker:  e.docker,
		Console: ui.NewConsole(e.out, true),
		Prompt:  ui.NewPrompter(context.Background(), strings.NewReader(answers), e.out, answers != ""),
		Now:     func() time.Time { return e.clock },
	}
}

// scaffoldSite returns a site for a freshly scaffolded project of the named driver, with
// health checks tuned for tests.
func scaffoldSite(t *testing.T, app string) deploy.Site {
	t.Helper()
	drv, ok := drivers.Lookup(app)
	if !ok {
		t.Fatalf("no driver %q", app)
	}
	dir := t.TempDir()
	if _, err := setup.Run(setup.Options{Driver: drv, ProjectDir: dir}); err != nil {
		t.Fatal(err)
	}
	values, err := config.ParseEnvFile(filepath.Join(dir, ".env.deploy.example"))
	if err != nil {
		t.Fatal(err)
	}
	noEnv := func(string) (string, bool) { return "", false }
	cfg, appEnv, err := config.Parse(values, config.Options{Defaults: func(string) (config.Defaults, error) { return deploy.ConfigDefaults(drv), nil }, LookupEnv: noEnv})
	if err != nil {
		t.Fatal(err)
	}
	cfg.HealthInitialDelay = 0
	cfg.HealthInterval = 10 * time.Millisecond
	cfg.HealthTimeout = 500 * time.Millisecond
	return deploy.NewSite(drv, cfg, appEnv, dir)
}

// initSite records the site as initialized, as `init` would.
func initSite(t *testing.T, e *env, s deploy.Site) {
	t.Helper()
	st := activeState(s)
	st.Status, st.ActiveSlot, st.ActiveImage = deploy.StatusInitialized, "", ""
	mustSaveState(t, e.host, s, st)
}

// activeState is a site state with blue (v1) live and nothing before it.
func activeState(s deploy.Site) *deploy.State {
	return &deploy.State{
		AppType:         s.Driver.Name,
		WebServer:       "nginx",
		DeployUser:      s.Config.User,
		Status:          deploy.StatusActive,
		Domain:          s.Config.Domain,
		SanitizedDomain: s.Config.SanitizedDomain,
		BluePort:        8080,
		GreenPort:       8081,
		ContainerPort:   s.Config.ContainerPort,
		ActiveSlot:      deploy.Blue,
		ActiveImage:     s.Config.SanitizedDomain + "-app:v1",
	}
}

func mustSaveState(t *testing.T, h deploy.Host, s deploy.Site, st *deploy.State) {
	t.Helper()
	if err := deploy.SaveState(t.Context(), h, s.Config.AppDeployDir(), st); err != nil {
		t.Fatal(err)
	}
}

func mustLoadState(t *testing.T, h deploy.Host, s deploy.Site) *deploy.State {
	t.Helper()
	st, err := deploy.LoadState(t.Context(), h, s.Config.AppDeployDir())
	if err != nil || st == nil {
		t.Fatalf("LoadState = %+v, %v", st, err)
	}
	return st
}

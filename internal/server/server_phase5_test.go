package server_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/drivers"
	_ "github.com/geneowak/local-deploy/internal/drivers/go"
	_ "github.com/geneowak/local-deploy/internal/drivers/laravel"
	_ "github.com/geneowak/local-deploy/internal/drivers/spa"
	"github.com/geneowak/local-deploy/internal/proxy"
	"github.com/geneowak/local-deploy/internal/server"
	"github.com/geneowak/local-deploy/internal/setup"
	"github.com/geneowak/local-deploy/internal/transport"
	"github.com/geneowak/local-deploy/internal/ui"
)

type noopLock struct {
	released atomic.Bool
}

func (l *noopLock) Release() error {
	l.released.Store(true)
	return nil
}

type fakeHostClient struct {
	mu           sync.Mutex
	arch         string
	files        map[string]string
	cmds         []string
	sudoCmds     []string
	ssOutput     string
	composePSOut string
	imagesOut    string
	logsOutput   string
	reconnected  int
	dialTarget   string
	failCmdSub   string
}

func newFakeHostClient() *fakeHostClient {
	return &fakeHostClient{
		arch:  "linux/arm64",
		files: make(map[string]string),
	}
}

func (f *fakeHostClient) Run(_ context.Context, cmd string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cmds = append(f.cmds, cmd)

	if f.failCmdSub != "" && strings.Contains(cmd, f.failCmdSub) {
		return "", fmt.Errorf("simulated failure on %q", f.failCmdSub)
	}

	// Simulate WriteRemoteFile base64 write.
	if strings.Contains(cmd, "base64 -d >") && strings.Contains(cmd, "mv -f") {
		pIdx := strings.Index(cmd, "printf '%s' '")
		if pIdx != -1 {
			rest := cmd[pIdx+len("printf '%s' '"):]
			endIdx := strings.IndexByte(rest, '\'')
			b64 := rest[:endIdx]
			decoded, err := base64.StdEncoding.DecodeString(b64)
			if err != nil {
				return "", err
			}
			lastQuote := strings.LastIndexByte(cmd, '\'')
			prevQuote := strings.LastIndexByte(cmd[:lastQuote], '\'')
			dest := cmd[prevQuote+1 : lastQuote]
			f.files[dest] = string(decoded)
			return "", nil
		}
	}

	// Simulate ReadRemoteFileIfExists base64 read.
	if strings.Contains(cmd, "base64 <") && strings.Contains(cmd, "__MISSING__") {
		firstQuote := strings.IndexByte(cmd, '\'')
		secondQuote := strings.IndexByte(cmd[firstQuote+1:], '\'') + firstQuote + 1
		target := cmd[firstQuote+1 : secondQuote]
		content, ok := f.files[target]
		if !ok {
			return "__MISSING__\n", nil
		}
		return base64.StdEncoding.EncodeToString([]byte(content)) + "\n", nil
	}

	// Simulate ScanPeerStates loop.
	if strings.Contains(cmd, "---STATE_SEP---") {
		var out strings.Builder
		for k, v := range f.files {
			if strings.HasSuffix(k, "/state.json") {
				out.WriteString(v)
				out.WriteString("\n---STATE_SEP---\n")
			}
		}
		return out.String(), nil
	}

	if strings.Contains(cmd, "ss -tlnH") {
		return f.ssOutput, nil
	}
	if strings.Contains(cmd, "docker compose version") {
		return "Docker Compose version v2.29.7\n", nil
	}
	if strings.Contains(cmd, "ps -a --format json") {
		return f.composePSOut, nil
	}
	if strings.Contains(cmd, "docker image ls") {
		return f.imagesOut, nil
	}
	if strings.Contains(cmd, "logs --tail 100") {
		return "FATAL: simulated boot failure\n", nil
	}
	return "", nil
}

func (f *fakeHostClient) RunSudo(_ context.Context, cmd string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sudoCmds = append(f.sudoCmds, cmd)
	return "", nil
}

func (f *fakeHostClient) RunStreaming(_ context.Context, cmd string, _ io.Reader, stdout, _ io.Writer) error {
	f.mu.Lock()
	f.cmds = append(f.cmds, cmd)
	out := f.logsOutput
	f.mu.Unlock()
	if stdout != nil && out != "" {
		_, _ = io.WriteString(stdout, out)
	}
	return nil
}

func (f *fakeHostClient) DialTCP(ctx context.Context, addr string) (net.Conn, error) {
	f.mu.Lock()
	target := f.dialTarget
	f.mu.Unlock()
	if target != "" {
		addr = target
	}
	var d net.Dialer
	return d.DialContext(ctx, "tcp", addr)
}

func (f *fakeHostClient) DetectRemoteArch(_ context.Context) (string, error) {
	return f.arch, nil
}

func (f *fakeHostClient) AcquireLock(_ context.Context, _ string) (server.LockHandle, error) {
	return &noopLock{}, nil
}

func (f *fakeHostClient) Reconnect(_ context.Context) error {
	f.mu.Lock()
	f.reconnected++
	f.mu.Unlock()
	return nil
}

func (f *fakeHostClient) Close() error {
	return nil
}

type fakeLocalDocker struct {
	builds []server.BuildSpec
}

func (d *fakeLocalDocker) CheckDaemon(_ context.Context) error {
	return nil
}

func (d *fakeLocalDocker) Build(_ context.Context, spec server.BuildSpec, _ io.Writer) error {
	d.builds = append(d.builds, spec)
	return nil
}

func (d *fakeLocalDocker) Exporter() transport.ImageExporter {
	return nil
}

type fakeReverseProxy struct {
	siteExists   bool
	certExists   bool
	active       bool
	setupCalls   []proxy.SiteConfig
	switchCalls  []proxy.SiteConfig
	sslCalls     []proxy.SiteConfig
	removedSites []string
	deletedCerts []string
}

func (p *fakeReverseProxy) Name() string { return "nginx" }
func (p *fakeReverseProxy) ValidateTemplates(site proxy.SiteConfig) error {
	return proxy.NewNginx().ValidateTemplates(site)
}
func (p *fakeReverseProxy) Install(_ context.Context, _ proxy.Runner, _ *config.Config) error {
	p.active = true
	return nil
}
func (p *fakeReverseProxy) SetupSite(_ context.Context, _ proxy.Runner, site proxy.SiteConfig) error {
	p.siteExists = true
	p.setupCalls = append(p.setupCalls, site)
	return nil
}
func (p *fakeReverseProxy) SwitchUpstream(_ context.Context, _ proxy.Runner, site proxy.SiteConfig) error {
	p.switchCalls = append(p.switchCalls, site)
	return nil
}
func (p *fakeReverseProxy) SetupSSL(_ context.Context, _ proxy.Runner, site proxy.SiteConfig) error {
	p.certExists = true
	p.siteExists = true
	p.sslCalls = append(p.sslCalls, site)
	return nil
}
func (p *fakeReverseProxy) RemoveSite(_ context.Context, _ proxy.Runner, dom string) error {
	p.siteExists = false
	p.removedSites = append(p.removedSites, dom)
	return nil
}
func (p *fakeReverseProxy) SiteFilesExist(_ context.Context, _ proxy.Runner, _ string) (bool, error) {
	return p.siteExists, nil
}
func (p *fakeReverseProxy) DeleteCert(_ context.Context, _ proxy.Runner, dom string) error {
	p.certExists = false
	p.deletedCerts = append(p.deletedCerts, dom)
	return nil
}
func (p *fakeReverseProxy) CheckStatus(_ context.Context, _ proxy.Runner, _, _ string) (proxy.Status, error) {
	var exp time.Time
	if p.certExists {
		exp = time.Date(2027, 2, 11, 0, 0, 0, 0, time.UTC)
	}
	return proxy.Status{
		ServiceActive:  p.active,
		SiteConfigured: p.siteExists,
		CertExists:     p.certExists,
		CertExpiresAt:  exp,
	}, nil
}

func scaffoldTestProject(t *testing.T, appName string) (drivers.AppDriver, string, *config.Config, map[string]string) {
	t.Helper()
	drv, _ := drivers.Get(appName)
	dir := t.TempDir()
	if _, err := setup.Run(setup.Options{Driver: drv, ProjectDir: dir}); err != nil {
		t.Fatalf("setup.Run(%s) failed: %v", appName, err)
	}
	envPath := filepath.Join(dir, ".env.deploy.example")
	values, err := config.ParseEnvFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg, appEnv, err := config.Parse(values, config.Options{Defaults: drv.Defaults(), LookupEnv: func(string) (string, bool) { return "", false }})
	if err != nil {
		t.Fatalf("config.Parse failed: %v", err)
	}
	cfg.Force = true
	cfg.HealthInitialDelay = 0
	cfg.HealthInterval = 20 * time.Millisecond
	cfg.HealthTimeout = 500 * time.Millisecond
	return drv, dir, cfg, appEnv
}

func TestStateAndMultiSitePortAllocationConflicts(t *testing.T) {
	cli := newFakeHostClient()
	// Peer site 1 claims 8080/8081 and www.peer.com; foreign host process listens on 8082.
	peerState := &server.State{
		AppType:         "spa",
		WebServer:       "nginx",
		Status:          server.StatusActive,
		Domain:          "peer.com",
		DomainAliases:   []string{"www.peer.com"},
		SanitizedDomain: "peer-com",
		BluePort:        8080,
		GreenPort:       8081,
	}
	if err := server.SaveState(context.Background(), cli, "/opt/deployments/peer-com", peerState); err != nil {
		t.Fatal(err)
	}
	cli.ssOutput = "127.0.0.1:8082\n0.0.0.0:80\n"

	cfg := &config.Config{
		Host:            "203.0.113.10",
		Domain:          "find-mass.com",
		SanitizedDomain: "find-mass-com",
		WebServer:       "nginx",
		DeployPath:      "/opt/deployments",
	}

	// Should skip 8080/8081 (claimed by peer.com) AND 8082/8083 (8082 listening in ss) -> allocate 8084/8085!
	blue, green, err := server.AllocateAndValidatePorts(context.Background(), cli, cfg, nil)
	if err != nil || blue != 8084 || green != 8085 {
		t.Fatalf("AllocateAndValidatePorts = (%d, %d), err=%v; want (8084, 8085)", blue, green, err)
	}

	// Domain alias collision with peer's www.peer.com must fail.
	cfgAliasConflict := *cfg
	cfgAliasConflict.DomainAliases = []string{"www.peer.com"}
	if _, _, err := server.AllocateAndValidatePorts(context.Background(), cli, &cfgAliasConflict, nil); err == nil || !strings.Contains(err.Error(), "www.peer.com") {
		t.Fatalf("expected domain alias conflict error, got: %v", err)
	}

	// Explicit port conflict with peer's 8080 must fail.
	cfgPortConflict := *cfg
	cfgPortConflict.BluePort = 8080
	cfgPortConflict.GreenPort = 8091
	if _, _, err := server.AllocateAndValidatePorts(context.Background(), cli, &cfgPortConflict, nil); err == nil || !strings.Contains(err.Error(), "peer.com") {
		t.Fatalf("expected peer port conflict error, got: %v", err)
	}
}

func TestPollHealth_RetriesUntil200AndTimesOut(t *testing.T) {
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	targetAddr := ts.Listener.Addr().String()
	dialer := func(ctx context.Context, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", targetAddr)
	}

	lat, err := server.PollHealth(context.Background(), dialer, server.PollOptions{
		Port:     8080,
		Path:     "/up",
		Interval: 15 * time.Millisecond,
		Timeout:  500 * time.Millisecond,
	})
	if err != nil || hits.Load() < 3 {
		t.Fatalf("PollHealth failed: lat=%v hits=%d err=%v", lat, hits.Load(), err)
	}

	// Unhealthy endpoint times out cleanly reporting last HTTP status.
	badTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer badTS.Close()

	_, err = server.PollHealth(context.Background(), func(ctx context.Context, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", badTS.Listener.Addr().String())
	}, server.PollOptions{
		Port:     8080,
		Path:     "/up",
		Interval: 15 * time.Millisecond,
		Timeout:  60 * time.Millisecond,
	})
	if err == nil || !strings.Contains(err.Error(), "HTTP 502") {
		t.Fatalf("expected HTTP 502 timeout diagnostic, got: %v", err)
	}
}

func TestCheckInitDeploySSLStatusLogsFullLifecycle(t *testing.T) {
	drv, projectDir, cfg, appEnv := scaffoldTestProject(t, "laravel")

	// Enable queue Smart Hybrid Sidecar in Compose to test sidecar rolling updates!
	composeWithSidecar := `
services:
  app:
    build: .
    volumes:
      - ./data/storage:/var/www/html/storage
    depends_on:
      - redis
  redis:
    image: redis:7-alpine
  queue:
    image: ${APP_IMAGE}
    command: ["php", "artisan", "queue:work"]
    depends_on:
      - app
      - redis
`
	if err := os.WriteFile(filepath.Join(projectDir, "docker-compose.deploy.yml"), []byte(composeWithSidecar), 0o644); err != nil {
		t.Fatal(err)
	}

	cli := newFakeHostClient()
	revProxy := &fakeReverseProxy{}
	localDocker := &fakeLocalDocker{}
	var logBuf bytes.Buffer
	con := ui.NewConsole(&logBuf, true)

	// 1. RunInit provisions server, reconnects SSH, allocates 8080/8081, writes state.json, and sets up Nginx.
	if err := server.RunInit(context.Background(), server.InitOptions{
		Driver:     drv,
		Config:     cfg,
		AppEnv:     appEnv,
		ProjectDir: projectDir,
		Client:     cli,
		Proxy:      revProxy,
		Console:    con,
	}); err != nil {
		t.Fatalf("RunInit failed: %v", err)
	}
	if cli.reconnected != 1 || len(revProxy.setupCalls) != 1 {
		t.Fatalf("expected SSH reconnect + initial SetupSite, got reconnected=%d setups=%d", cli.reconnected, len(revProxy.setupCalls))
	}

	// 2. RunCheck passes full local + remote pre-flight audit!
	if err := server.RunCheck(context.Background(), server.CheckOptions{
		Driver:      drv,
		Config:      cfg,
		AppEnv:      appEnv,
		ProjectDir:  projectDir,
		LocalDocker: localDocker,
		Client:      cli,
		Proxy:       revProxy,
		Console:     con,
	}); err != nil {
		t.Fatalf("RunCheck failed: %v", err)
	}

	// 3. Seed an existing server-only secret in shared/.env before Deploy 1 (`blue` slot).
	appDir := cfg.AppDeployDir()
	if err := server.WriteRemoteFile(context.Background(), cli, appDir+"/shared/.env", []byte("APP_KEY=base64:old_key=\nSERVER_SECRET=keep_forever\n"), "0600"); err != nil {
		t.Fatal(err)
	}

	healthyTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/up" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer healthyTS.Close()
	cli.dialTarget = healthyTS.Listener.Addr().String()

	noopTransfer := func(_ context.Context, _ transport.ImageExporter, _ server.HostClient, _ *config.Config, _ string, _ *ui.Console) error {
		return nil
	}

	appEnv["APP_KEY"] = "base64:new_key_v1="
	cfg.PostStartCmd = "php artisan config:cache"
	if err := server.RunDeploy(context.Background(), server.DeployOptions{
		Driver:      drv,
		Config:      cfg,
		AppEnv:      appEnv,
		ProjectDir:  projectDir,
		LocalDocker: localDocker,
		Client:      cli,
		Proxy:       revProxy,
		Transfer:    noopTransfer,
		NowUTC:      func() time.Time { return time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC) },
		Console:     con,
	}); err != nil {
		t.Fatalf("Deploy 1 (blue) failed: %v", err)
	}

	st1, err := server.LoadState(context.Background(), cli, appDir)
	if err != nil || st1.ActiveSlot != "blue" || st1.Status != server.StatusActive {
		t.Fatalf("unexpected state after Deploy 1: %+v, err=%v", st1, err)
	}
	if localDocker.builds[0].Platform != "linux/arm64" {
		t.Fatalf("expected auto-detected linux/arm64 build, got %q", localDocker.builds[0].Platform)
	}

	// Verify shared/.env rotated old APP_KEY into APP_PREVIOUS_KEYS and preserved SERVER_SECRET!
	rawSharedEnv, _, _ := server.ReadRemoteFileIfExists(context.Background(), cli, appDir+"/shared/.env")
	parsedShared, _ := config.ParseEnvBytes([]byte(rawSharedEnv))
	if parsedShared["APP_PREVIOUS_KEYS"] != "base64:old_key=" || parsedShared["SERVER_SECRET"] != "keep_forever" {
		t.Fatalf("shared/.env merge/rotation failed: %#v", parsedShared)
	}

	// 4. Deploy 2 (`green` slot) with simulated health check failure -> verifies Failure Guarantee!
	badTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer badTS.Close()
	cli.dialTarget = badTS.Listener.Addr().String()
	cfg.HealthTimeout = 50 * time.Millisecond

	err = server.RunDeploy(context.Background(), server.DeployOptions{
		Driver:      drv,
		Config:      cfg,
		AppEnv:      appEnv,
		ProjectDir:  projectDir,
		LocalDocker: localDocker,
		Client:      cli,
		Proxy:       revProxy,
		Transfer:    noopTransfer,
		NowUTC:      func() time.Time { return time.Date(2026, 11, 13, 10, 5, 0, 0, time.UTC) },
		Console:     con,
	})
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("expected failed health check error, got: %v", err)
	}
	stAfterFail, _ := server.LoadState(context.Background(), cli, appDir)
	if stAfterFail.ActiveSlot != "blue" || stAfterFail.ActiveImage != st1.ActiveImage {
		t.Fatalf("failed deploy mutated active slot state! got: %+v", stAfterFail)
	}
	if len(revProxy.switchCalls) != 0 {
		t.Fatalf("failed deploy switched Nginx upstream prematurely! calls=%d", len(revProxy.switchCalls))
	}

	// 5. Healthy Deploy 2 switches blue -> green, removes outgoing app-blue (Laravel rollback disabled), and enables SSL!
	cli.dialTarget = healthyTS.Listener.Addr().String()
	cfg.HealthTimeout = 500 * time.Millisecond
	cli.imagesOut = "example-com-app:20261113-101000\nexample-com-app:20261113-100000\nexample-com-app:20261112-090000\nexample-com-app:20261111-080000\n"

	if err := server.RunDeploy(context.Background(), server.DeployOptions{
		Driver:      drv,
		Config:      cfg,
		AppEnv:      appEnv,
		ProjectDir:  projectDir,
		LocalDocker: localDocker,
		Client:      cli,
		Proxy:       revProxy,
		Transfer:    noopTransfer,
		NowUTC:      func() time.Time { return time.Date(2026, 11, 13, 10, 10, 0, 0, time.UTC) },
		Console:     con,
	}); err != nil {
		t.Fatalf("healthy Deploy 2 (green) failed: %v", err)
	}

	if err := server.RunSSL(context.Background(), server.SSLOptions{
		Driver:     drv,
		Config:     cfg,
		ProjectDir: projectDir,
		Client:     cli,
		Proxy:      revProxy,
		Console:    con,
	}); err != nil {
		t.Fatalf("RunSSL failed: %v", err)
	}

	// 6. RunStatus (--json and formatted card) + RunLogs.
	cli.composePSOut = `{"Service":"app-green","Name":"example-com-app-green-1","State":"running","Status":"Up 2 minutes"}` + "\n"
	var jsonOut bytes.Buffer
	rep, err := server.RunStatus(context.Background(), server.StatusOptions{
		Driver: drv,
		Config: cfg,
		Client: cli,
		Proxy:  revProxy,
		Out:    &jsonOut,
		JSON:   true,
	})
	if err != nil || !rep.Green.Healthy || !rep.State.SSLEnabled {
		t.Fatalf("RunStatus JSON failed: rep=%+v err=%v", rep, err)
	}
	var decoded server.StatusReport
	if err := json.Unmarshal(jsonOut.Bytes(), &decoded); err != nil || decoded.State.ActiveSlot != "green" {
		t.Fatalf("status JSON decode mismatch: %v\n%s", err, jsonOut.String())
	}

	var cardOut bytes.Buffer
	if _, err := server.RunStatus(context.Background(), server.StatusOptions{
		Driver:  drv,
		Config:  cfg,
		Client:  cli,
		Proxy:   revProxy,
		Console: ui.NewConsole(&cardOut, true),
		Out:     &cardOut,
		JSON:    false,
	}); err != nil || !strings.Contains(cardOut.String(), "enabled (expires 2027-02-11)") {
		t.Fatalf("RunStatus text card failed: err=%v\n%s", err, cardOut.String())
	}

	cli.logsOutput = "2026-11-13 [app-green] HTTP 200 GET /up\n"
	var logsBuf bytes.Buffer
	if err := server.RunLogs(context.Background(), server.LogsOptions{
		Config: cfg,
		Client: cli,
		Tail:   50,
		Stdout: &logsBuf,
	}); err != nil || !strings.Contains(logsBuf.String(), "[app-green]") {
		t.Fatalf("RunLogs failed: err=%v out=%q", err, logsBuf.String())
	}
}

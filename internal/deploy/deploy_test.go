package deploy_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/deploy"
	"github.com/geneowak/local-deploy/internal/docker"
	"github.com/geneowak/local-deploy/internal/ui"
)

const laravelWithSidecar = `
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

// TestLifecycle walks one site through init, check, deploys (one failing), ssl, status
// and logs, checking what each step leaves on the host.
func TestLifecycle(t *testing.T) {
	s := scaffoldSite(t, "laravel")
	if err := os.WriteFile(filepath.Join(s.Project, "docker-compose.deploy.yml"), []byte(laravelWithSidecar), 0o644); err != nil {
		t.Fatal(err)
	}
	e := newEnv()
	ctx := t.Context()
	siteDir := s.Config.AppDeployDir()

	// init provisions, reconnects for the docker group, allocates ports and serves HTTP.
	if err := deploy.Init(ctx, e.deps(""), s, deploy.InitOptions{Force: true}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if e.host.reconnected != 1 || len(e.proxy.applied) != 1 || e.proxy.applied[0].Port != 8080 {
		t.Fatalf("Init: reconnected=%d applied=%+v", e.host.reconnected, e.proxy.applied)
	}
	if st := mustLoadState(t, e.host, s); st.Status != deploy.StatusInitialized || st.BluePort != 8080 || st.GreenPort != 8081 {
		t.Fatalf("state after init: %+v", st)
	}
	if err := deploy.Check(ctx, e.deps(""), s, deploy.CheckOptions{}); err != nil {
		t.Fatalf("Check: %v", err)
	}

	// Deploy 1 goes to blue and merges shared/.env, keeping host-only keys.
	e.host.files[siteDir+"/shared/.env"] = "APP_KEY=base64:old_key=\nSERVER_SECRET=keep_forever\n"
	e.host.serveHealth(t, http.StatusOK)
	s.AppEnv["APP_KEY"] = "base64:new_key_v1="
	s.Config.PostStartCmd = "php artisan config:cache"
	if _, err := deploy.Deploy(ctx, e.deps(""), s, deploy.DeployOptions{Force: true}); err != nil {
		t.Fatalf("Deploy 1: %v", err)
	}
	st1 := mustLoadState(t, e.host, s)
	if st1.ActiveSlot != deploy.Blue || st1.Status != deploy.StatusActive || st1.ActiveImage != "example_com-app:20261113-100000" {
		t.Fatalf("state after deploy 1: %+v", st1)
	}
	if e.docker.builds[0].Platform != "linux/arm64" || e.host.loaded != 1 {
		t.Fatalf("build platform %q, images loaded %d", e.docker.builds[0].Platform, e.host.loaded)
	}
	shared, _ := config.ParseEnvBytes([]byte(e.host.file(siteDir + "/shared/.env")))
	if shared["APP_PREVIOUS_KEYS"] != "base64:old_key=" || shared["SERVER_SECRET"] != "keep_forever" {
		t.Fatalf("shared/.env merge: %v", shared)
	}
	cmds := e.host.allCmds()
	for _, want := range []string{
		// Backing services start without recreating running ones.
		"docker compose -f docker-compose.release.yml --env-file shared/.env.next up -d --wait --wait-timeout 120 --quiet-pull --no-recreate redis",
		// The release command runs once in the new image, before the slot starts.
		"APP_IMAGE=example_com-app:20261113-100000 docker compose -f docker-compose.release.yml --env-file shared/.env.next --profile blue run --rm --no-deps -T app-blue sh -c 'php artisan migrate --force'",
		"APP_IMAGE=example_com-app:20261113-100000 docker compose -f docker-compose.release.yml --env-file shared/.env.next --profile blue up -d --no-deps --force-recreate app-blue",
		"exec -T app-blue sh -c 'php artisan config:cache'",
		// Sidecars follow the live files, written at commit.
		"APP_IMAGE=example_com-app:20261113-100000 docker compose --env-file shared/.env --profile sidecars up -d --no-deps queue",
	} {
		if !strings.Contains(cmds, want) {
			t.Errorf("deploy 1 did not run %q", want)
		}
	}
	if strings.Index(cmds, "run --rm --no-deps") > strings.Index(cmds, "up -d --no-deps --force-recreate app-blue") {
		t.Error("the release command ran after the new slot started")
	}
	if e.host.file(siteDir+"/docker-compose.yml") == "" || e.host.file(siteDir+"/docker-compose.yml.next") != "" || e.host.file(siteDir+"/docker-compose.release.yml") != "" || e.host.file(siteDir+"/shared/.env.next") != "" {
		t.Error("the commit did not promote the staged files")
	}

	// Deploy 2 fails its health check: the live release and nginx stay untouched.
	e.host.serveHealth(t, http.StatusInternalServerError)
	s.Config.HealthTimeout = 50 * time.Millisecond
	e.clock = e.clock.Add(5 * time.Minute)
	_, err := deploy.Deploy(ctx, e.deps(""), s, deploy.DeployOptions{Force: true})
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("Deploy 2 error = %v, want an HTTP 500 health failure", err)
	}
	if st := mustLoadState(t, e.host, s); st.ActiveSlot != deploy.Blue || st.ActiveImage != st1.ActiveImage {
		t.Fatalf("a failed deploy changed the live release: %+v", st)
	}
	if e.proxy.live != 8080 || !strings.Contains(e.out.String(), "simulated boot failure") {
		t.Fatalf("failed deploy: traffic on port %d, logs shown=%v", e.proxy.live, strings.Contains(e.out.String(), "simulated boot failure"))
	}
	if !strings.Contains(e.host.allCmds(), "rm -sf app-green") || e.host.locks != 0 {
		t.Fatalf("failed deploy did not remove app-green or kept the lock (%d)", e.host.locks)
	}

	// Deploy 3 moves traffic to green and removes blue: Laravel cannot roll back.
	e.host.serveHealth(t, http.StatusOK)
	s.Config.HealthTimeout = 500 * time.Millisecond
	e.clock = e.clock.Add(5 * time.Minute)
	if _, err := deploy.Deploy(ctx, e.deps(""), s, deploy.DeployOptions{Force: true}); err != nil {
		t.Fatalf("Deploy 3: %v", err)
	}
	st3 := mustLoadState(t, e.host, s)
	if st3.ActiveSlot != deploy.Green || st3.PreviousSlot != deploy.Blue || e.proxy.live != 8081 {
		t.Fatalf("deploy 3: state %+v, traffic on port %d", st3, e.proxy.live)
	}
	if !strings.Contains(e.host.allCmds(), "--profile blue rm -sf app-blue") {
		t.Fatal("deploy 3 kept app-blue although rollback is impossible")
	}

	if err := deploy.SSL(ctx, e.deps(""), s, deploy.SSLOptions{Force: true}); err != nil {
		t.Fatalf("SSL: %v", err)
	}
	if !mustLoadState(t, e.host, s).SSLEnabled || len(e.proxy.tls) != 1 || e.proxy.tls[0].Port != 8081 {
		t.Fatalf("SSL: tls calls %+v", e.proxy.tls)
	}

	e.host.psOutput = `{"Service":"app-green","Name":"example_com-app-green-1","State":"running","Status":"Up 2 minutes"}` + "\n"
	report, err := deploy.Status(ctx, e.deps(""), s)
	if err != nil || !report.Green.Healthy || report.Blue.Running || !report.State.SSLEnabled {
		t.Fatalf("Status = %+v, %v", report, err)
	}
	if data, err := json.Marshal(report); err != nil || !strings.Contains(string(data), `"active_slot":"green"`) {
		t.Fatalf("status JSON: %s, %v", data, err)
	}
	if text := report.Text(); !strings.Contains(text, "certificate expires 2027-02-11") {
		t.Fatalf("status text:\n%s", text)
	}

	e.host.logsOutput = "[app-green] GET /up 200\n"
	var logs strings.Builder
	if err := deploy.Logs(ctx, e.deps(""), s, deploy.LogsOptions{Tail: 50, Stdout: &logs}); err != nil || logs.String() != e.host.logsOutput {
		t.Fatalf("Logs = %q, %v", logs.String(), err)
	}
	if !strings.Contains(e.host.allCmds(), "logs --tail 50 app-green") {
		t.Fatal("logs did not target the active slot")
	}
}

func TestDeploy_PromptsUnlessForced(t *testing.T) {
	s := scaffoldSite(t, "spa")
	e := newEnv()
	initSite(t, e, s)
	e.host.serveHealth(t, http.StatusOK)

	_, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{})
	if !errors.Is(err, ui.ErrNotInteractive) || !strings.Contains(ui.Hint(err), "--force") {
		t.Fatalf("non-interactive deploy = %v (hint %q)", err, ui.Hint(err))
	}
	if _, err := deploy.Deploy(t.Context(), e.deps("n\n"), s, deploy.DeployOptions{}); !errors.Is(err, ui.ErrAborted) {
		t.Fatalf("declined deploy = %v", err)
	}
	if len(e.docker.builds) != 0 {
		t.Fatal("deploy built an image before it was confirmed")
	}
	if _, err := deploy.Deploy(t.Context(), e.deps("y\n"), s, deploy.DeployOptions{}); err != nil {
		t.Fatalf("confirmed deploy: %v", err)
	}
}

func TestDeploy_FileTransfer(t *testing.T) {
	s := scaffoldSite(t, "spa")
	s.Config.TransferMode = "file"
	e := newEnv()
	initSite(t, e, s)
	e.host.serveHealth(t, http.StatusOK)
	if _, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.host.allCmds(), "docker load -i") {
		t.Fatal("file transfer did not load the uploaded file")
	}
}

func TestDeploy_PlatformMismatch(t *testing.T) {
	s := scaffoldSite(t, "spa")
	s.Config.Platform = "linux/amd64"
	e := newEnv()
	initSite(t, e, s)
	_, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true})
	if err == nil || !strings.Contains(ui.Hint(err), "DEPLOY_PLATFORM=auto") {
		t.Fatalf("Deploy = %v, want a platform mismatch with a hint", err)
	}
}

func TestDeploy_RefusesEnvFilesInBuildContext(t *testing.T) {
	s := scaffoldSite(t, "spa")
	if err := os.WriteFile(filepath.Join(s.Project, ".env.deploy.production"), []byte("DEPLOY_SUDO_PASSWORD=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Project, ".dockerignore"), []byte("node_modules\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e := newEnv()
	for _, run := range []func() error{
		func() error { return deploy.Check(t.Context(), e.deps(""), s, deploy.CheckOptions{}) },
		func() error {
			_, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true})
			return err
		},
	} {
		if err := run(); !errors.Is(err, docker.ErrSecretsInContext) || !strings.Contains(ui.Hint(err), ".dockerignore") {
			t.Fatalf("error = %v (hint %q), want ErrSecretsInContext", err, ui.Hint(err))
		}
	}
	if len(e.docker.builds) != 0 || len(e.host.cmds) != 0 {
		t.Fatal("the guard ran after building or touching the host")
	}
}

// Without its lock, a deploy must not touch anything that another operation may be using.
func TestDeploy_LostLockStops(t *testing.T) {
	s := scaffoldSite(t, "spa")
	e := newEnv()
	initSite(t, e, s)
	e.host.serveHealth(t, http.StatusOK)
	e.host.lockLost = true
	_, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true})
	if err == nil || !strings.Contains(err.Error(), "lost the remote lock") {
		t.Fatalf("Deploy = %v, want a lost-lock error", err)
	}
	if len(e.proxy.switched)+len(e.proxy.applied) != 0 {
		t.Fatal("traffic moved without the lock")
	}
	if cmds := e.host.allCmds(); strings.Contains(cmds, "app-blue") || len(e.host.files) != 1 {
		t.Fatalf("the slot or the site's files were touched without the lock:\n%s", cmds)
	}
	if e.host.locks != 0 {
		t.Fatal("the lock was not released")
	}
}

func TestCheck_NeedsDockerAccess(t *testing.T) {
	s := scaffoldSite(t, "spa")
	e := newEnv()
	e.host.noDockerAccess = true
	err := deploy.Check(t.Context(), e.deps(""), s, deploy.CheckOptions{})
	if err == nil || !strings.Contains(err.Error(), "cannot use Docker") || !strings.Contains(ui.Hint(err), "init") {
		t.Fatalf("Check = %v (hint %q)", err, ui.Hint(err))
	}
}

// Cache flags reach docker build, and a build for another architecture warns and,
// if it fails, says how to set up emulation.
func TestDeploy_BuildCacheAndEmulation(t *testing.T) {
	e := newEnv()
	s := liveSite(t, "spa", e)
	e.host.serveHealth(t, http.StatusOK)
	opts := deploy.DeployOptions{Force: true, CacheFrom: []string{"type=gha"}, CacheTo: []string{"type=gha,mode=max"}}
	if _, err := deploy.Deploy(t.Context(), e.deps(""), s, opts); err != nil {
		t.Fatal(err)
	}
	if b := e.docker.builds[0]; !slices.Equal(b.CacheFrom, opts.CacheFrom) || !slices.Equal(b.CacheTo, opts.CacheTo) {
		t.Fatalf("build spec = %+v", b)
	}
	if strings.Contains(e.out.String(), "emulation") {
		t.Fatal("a native build warned about emulation")
	}

	e.docker.platform = "linux/amd64" // the host is linux/arm64
	e.docker.failWith = errors.New("docker build: exec format error")
	_, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true})
	if !strings.Contains(e.out.String(), "QEMU emulation") || !strings.Contains(ui.Hint(err), "tonistiigi/binfmt") {
		t.Fatalf("emulated build: err %v (hint %q)\n%s", err, ui.Hint(err), e.out.String())
	}
}

// `ssl` also repairs the site's nginx files, even when Certbot then fails, and never takes
// HTTPS away from a site that has a certificate.
func TestSSL_RewritesNginxSiteFirst(t *testing.T) {
	for _, tc := range []struct {
		name               string
		enabled, cert, tls bool
	}{
		{name: "first certificate"},
		{name: "renewal", enabled: true, cert: true, tls: true},
		{name: "certificate gone", enabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv()
			s := liveSite(t, "laravel", e)
			st := activeState(s)
			st.SSLEnabled = tc.enabled
			mustSaveState(t, e.host, s, st)
			e.proxy.certExists = tc.cert
			e.proxy.failTLS = true
			if err := deploy.SSL(t.Context(), e.deps(""), s, deploy.SSLOptions{Force: true}); err == nil {
				t.Fatal("SSL succeeded although certbot failed")
			}
			if a := e.proxy.applied; len(a) != 1 || a[0].TLS != tc.tls || a[0].Port != st.ActivePort() {
				t.Fatalf("applied %+v, want one site with TLS=%v", a, tc.tls)
			}
		})
	}
}

package server_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/drivers"
	"github.com/geneowak/local-deploy/internal/server"
	"github.com/geneowak/local-deploy/internal/transport"
	"github.com/geneowak/local-deploy/internal/ui"
)

func TestRollback_PoliciesAndSidecarSync(t *testing.T) {
	laravelDrv, _ := drivers.Get("laravel")
	goDrv, _ := drivers.Get("go")
	spaDrv, _ := drivers.Get("spa")

	cli := newFakeHostClient()
	revProxy := &fakeReverseProxy{siteExists: true, active: true}

	// 1. Laravel rollback is unconditionally blocked even with Force=true.
	err := server.RunRollback(context.Background(), server.RollbackOptions{
		Driver: laravelDrv,
		Config: &config.Config{Domain: "find-mass.com", Force: true, DisableRollback: false},
		Client: cli,
		Proxy:  revProxy,
	})
	if err == nil || !strings.Contains(err.Error(), "fix forward") {
		t.Fatalf("expected Laravel rollback to be forbidden, got: %v", err)
	}

	// 2. Go rollback:
	goCfg := &config.Config{
		Host:            "203.0.113.10",
		Domain:          "api.example.com",
		SanitizedDomain: "api-example-com",
		DeployPath:      "/opt/deployments",
		WebServer:       "nginx",
		HealthPath:      "/health",
		HealthInterval:  15 * time.Millisecond,
		HealthTimeout:   300 * time.Millisecond,
		DisableRollback: true,
		Force:           true,
	}
	// 2a. Blocked by default when DisableRollback=true.
	if err := server.RunRollback(context.Background(), server.RollbackOptions{
		Driver: goDrv,
		Config: goCfg,
		Client: cli,
		Proxy:  revProxy,
	}); err == nil || !strings.Contains(err.Error(), "DEPLOY_DISABLE_ROLLBACK=false") {
		t.Fatalf("expected default Go rollback block, got: %v", err)
	}

	// 2b. With DisableRollback=false + Force=true, --no-tty is rejected because migration warning must be confirmed interactively.
	goCfg.DisableRollback = false
	if err := server.RunRollback(context.Background(), server.RollbackOptions{
		Driver: goDrv,
		Config: goCfg,
		Client: cli,
		Proxy:  revProxy,
		NoTTY:  true,
	}); err == nil || !strings.Contains(err.Error(), "--no-tty") {
		t.Fatalf("expected --no-tty guarded rollback rejection, got: %v", err)
	}

	// 2c. User declines interactive migration warning -> ErrAborted.
	var warnBuf bytes.Buffer
	err = server.RunRollback(context.Background(), server.RollbackOptions{
		Driver:  goDrv,
		Config:  goCfg,
		Client:  cli,
		Proxy:   revProxy,
		Console: ui.NewConsole(&warnBuf, true),
		In:      strings.NewReader("n\n"),
	})
	if !errors.Is(err, ui.ErrAborted) || !strings.Contains(warnBuf.String(), "database migrations") {
		t.Fatalf("expected migration warning + ErrAborted, got err=%v output=%q", err, warnBuf.String())
	}

	// 2d. Seed active green + previous blue state + sidecars compose, confirm "y\n", and verify full rollback + sidecar sync!
	appDir := goCfg.AppDeployDir()
	if err := server.SaveState(context.Background(), cli, appDir, &server.State{
		AppType:         "go",
		WebServer:       "nginx",
		Status:          server.StatusActive,
		Domain:          "api.example.com",
		SanitizedDomain: "api-example-com",
		BluePort:        8080,
		GreenPort:       8081,
		ContainerPort:   8080,
		ActiveSlot:      "green",
		ActiveImage:     "api-example-com-app:v2",
		PreviousSlot:    "blue",
		PreviousImage:   "api-example-com-app:v1",
	}); err != nil {
		t.Fatal(err)
	}
	if err := server.WriteRemoteFile(context.Background(), cli, appDir+"/docker-compose.yml", []byte("services:\n  worker:\n    profiles:\n      - sidecars\n"), "0644"); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()
	cli.dialTarget = ts.Listener.Addr().String()

	if err := server.RunRollback(context.Background(), server.RollbackOptions{
		Driver:  goDrv,
		Config:  goCfg,
		Client:  cli,
		Proxy:   revProxy,
		Console: ui.NewConsole(&warnBuf, true),
		In:      strings.NewReader("y\n"),
	}); err != nil {
		t.Fatalf("confirmed Go rollback failed: %v", err)
	}

	stAfter, err := server.LoadState(context.Background(), cli, appDir)
	if err != nil || stAfter.ActiveSlot != "blue" || stAfter.ActiveImage != "api-example-com-app:v1" || stAfter.PreviousSlot != "green" {
		t.Fatalf("unexpected state after rollback: %+v, err=%v", stAfter, err)
	}
	if len(revProxy.switchCalls) != 1 || revProxy.switchCalls[0].ActivePort != 8080 {
		t.Fatalf("expected upstream switch to port 8080, got: %+v", revProxy.switchCalls)
	}
	joinedCmds := strings.Join(cli.cmds, "\n")
	if !strings.Contains(joinedCmds, "--profile sidecars up -d") || !strings.Contains(joinedCmds, "api-example-com-app:v1") {
		t.Fatalf("expected sidecars synced to v1 during rollback:\n%s", joinedCmds)
	}

	// 3. SPA rollback with Force=true swaps back to green without migration prompt.
	spaCfg := *goCfg
	spaCfg.HealthPath = "/"
	tsRoot := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer tsRoot.Close()
	cli.dialTarget = tsRoot.Listener.Addr().String()

	if err := server.RunRollback(context.Background(), server.RollbackOptions{
		Driver: spaDrv,
		Config: &spaCfg,
		Client: cli,
		Proxy:  revProxy,
	}); err != nil {
		t.Fatalf("SPA rollback failed: %v", err)
	}
}

func TestDestroyRedeployRecoveryAndCleanupGuards(t *testing.T) {
	drv, projectDir, cfg, appEnv := scaffoldTestProject(t, "spa")
	cfg.Force = false // Exercise real typed-domain confirmation prompts!

	cli := newFakeHostClient()
	revProxy := &fakeReverseProxy{siteExists: true, certExists: true, active: true}
	localDocker := &fakeLocalDocker{}
	var outBuf bytes.Buffer
	con := ui.NewConsole(&outBuf, true)

	appDir := cfg.AppDeployDir()
	if err := server.SaveState(context.Background(), cli, appDir, &server.State{
		AppType:         "spa",
		WebServer:       "nginx",
		Status:          server.StatusActive,
		Domain:          cfg.Domain,
		SanitizedDomain: cfg.SanitizedDomain,
		BluePort:        8080,
		GreenPort:       8081,
		ContainerPort:   8080,
		ActiveSlot:      "blue",
		ActiveImage:     "app-example-com-app:v1",
		SSLEnabled:      true,
	}); err != nil {
		t.Fatal(err)
	}
	cli.imagesOut = "app-example-com-app:v1\n"

	// 1. Running `cleanup` BEFORE `destroy` must fail immediately!
	err := server.RunCleanup(context.Background(), server.CleanupOptions{
		Driver:  drv,
		Config:  cfg,
		Client:  cli,
		Proxy:   revProxy,
		Console: con,
		In:      strings.NewReader(cfg.Domain + "\n"),
	})
	if err == nil || !strings.Contains(err.Error(), "cleanup blocked") {
		t.Fatalf("expected cleanup before destroy to fail, got: %v", err)
	}

	// 2. `destroy` with wrong typed domain aborts safely without touching Nginx or state.json!
	err = server.RunDestroy(context.Background(), server.DestroyOptions{
		Driver:  drv,
		Config:  cfg,
		Client:  cli,
		Proxy:   revProxy,
		Console: con,
		In:      strings.NewReader("wrong.example.com\n"),
	})
	if !errors.Is(err, ui.ErrAborted) || !revProxy.siteExists {
		t.Fatalf("expected wrong domain to abort destroy safely, got err=%v siteExists=%v", err, revProxy.siteExists)
	}

	// 3. `destroy` with exact typed domain removes containers (WITHOUT -v), removes app images,
	//    removes active Nginx configs, and sets status="destroyed" while preserving SSLEnabled & certs!
	err = server.RunDestroy(context.Background(), server.DestroyOptions{
		Driver:  drv,
		Config:  cfg,
		Client:  cli,
		Proxy:   revProxy,
		Console: con,
		In:      strings.NewReader(cfg.Domain + "\n"),
	})
	if err != nil {
		t.Fatalf("RunDestroy failed: %v", err)
	}
	cli.imagesOut = "" // Simulate images removed by docker image rm -f

	stDestroyed, err := server.LoadState(context.Background(), cli, appDir)
	if err != nil || stDestroyed.Status != server.StatusDestroyed || !stDestroyed.SSLEnabled || revProxy.siteExists || !revProxy.certExists {
		t.Fatalf("unexpected post-destroy state: st=%+v siteExists=%v certExists=%v err=%v",
			stDestroyed, revProxy.siteExists, revProxy.certExists, err)
	}
	for _, cmd := range cli.cmds {
		if strings.Contains(cmd, "compose") && strings.Contains(cmd, "down") && (strings.Contains(cmd, " -v") || strings.Contains(cmd, "--volumes")) {
			t.Fatalf("destroy MUST NOT pass -v/--volumes to docker compose down: %s", cmd)
		}
	}

	// 4. Accidental destroy recovery: a single `deploy` restores containers AND full HTTPS Nginx site config!
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()
	cli.dialTarget = ts.Listener.Addr().String()

	deployCfg := *cfg
	deployCfg.Force = true
	if err := server.RunDeploy(context.Background(), server.DeployOptions{
		Driver:      drv,
		Config:      &deployCfg,
		AppEnv:      appEnv,
		ProjectDir:  projectDir,
		LocalDocker: localDocker,
		Client:      cli,
		Proxy:       revProxy,
		Transfer: func(_ context.Context, _ transport.ImageExporter, _ server.HostClient, _ *config.Config, _ string, _ *ui.Console) error {
			return nil
		},
		Console: con,
	}); err != nil {
		t.Fatalf("recovery deploy after destroy failed: %v", err)
	}
	if !revProxy.siteExists || len(revProxy.setupCalls) == 0 || !revProxy.setupCalls[len(revProxy.setupCalls)-1].EnableSSL {
		t.Fatalf("expected recovery deploy to restore HTTPS Nginx site, setupCalls=%+v", revProxy.setupCalls)
	}

	// 5. Destroy again, then verify `cleanup` still blocks if leftover images or Nginx files remain,
	//    and succeeds once all `destroy` artifacts are gone!
	if err := server.RunDestroy(context.Background(), server.DestroyOptions{
		Driver:  drv,
		Config:  &deployCfg,
		Client:  cli,
		Proxy:   revProxy,
		Console: con,
	}); err != nil {
		t.Fatalf("second RunDestroy failed: %v", err)
	}

	// 5a. Lingering image blocks cleanup!
	cli.imagesOut = "app-example-com-app:leftover\n"
	if err := server.RunCleanup(context.Background(), server.CleanupOptions{
		Driver:  drv,
		Config:  cfg,
		Client:  cli,
		Proxy:   revProxy,
		Console: con,
		In:      strings.NewReader(cfg.Domain + "\n"),
	}); err == nil || !strings.Contains(err.Error(), "app Docker image") {
		t.Fatalf("expected leftover image to block cleanup, got: %v", err)
	}
	cli.imagesOut = ""

	// 5b. Clean post-destroy state + exact typed domain -> purges volumes, SSL cert, and /opt/deployments/<domain>!
	if err := server.RunCleanup(context.Background(), server.CleanupOptions{
		Driver:  drv,
		Config:  cfg,
		Client:  cli,
		Proxy:   revProxy,
		Console: con,
		In:      strings.NewReader(cfg.Domain + "\n"),
	}); err != nil {
		t.Fatalf("RunCleanup failed: %v", err)
	}
	if revProxy.certExists || len(revProxy.deletedCerts) != 1 {
		t.Fatalf("expected Let's Encrypt cert deletion during cleanup, deletedCerts=%v", revProxy.deletedCerts)
	}
	joinedSudo := strings.Join(cli.sudoCmds, "\n")
	if !strings.Contains(joinedSudo, "rm -rf '/opt/deployments/app-example-com'") {
		t.Fatalf("expected sudo rm -rf of deployment directory, got:\n%s", joinedSudo)
	}
}

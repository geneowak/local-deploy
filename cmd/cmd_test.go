package cmd_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/geneowak/local-deploy/cmd"
	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/drivers"
)

func writeTempDeployEnv(t *testing.T, dir, name, extra string) {
	t.Helper()
	body := "DEPLOY_HOST=203.0.113.99\nDEPLOY_USER=ubuntu\nDEPLOY_DOMAIN=find-mass.com\n" + extra
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRootCommand_GeneratesAllDriversAndTenSubcommands(t *testing.T) {
	root := cmd.NewRootCommand(nil, cmd.DefaultHandlers())

	wantSubcmds := []string{
		"check", "cleanup", "deploy", "destroy", "init",
		"logs", "rollback", "setup", "ssl", "status",
	}

	for _, appName := range []string{"laravel", "spa", "go"} {
		appCmd, _, err := root.Find([]string{appName})
		if err != nil || appCmd.Name() != appName {
			t.Fatalf("missing app command %q: %v", appName, err)
		}
		var got []string
		for _, sub := range appCmd.Commands() {
			got = append(got, sub.Name())
		}
		sort.Strings(got)
		if !reflect.DeepEqual(got, wantSubcmds) {
			t.Fatalf("%s subcommands = %v, want %v", appName, got, wantSubcmds)
		}
	}
}

func TestVersionSubcommand(t *testing.T) {
	root := cmd.NewRootCommand(nil, cmd.DefaultHandlers())
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"version"})

	if err := root.Execute(); err != nil {
		t.Fatalf("version failed: %v", err)
	}
	if !strings.Contains(out.String(), "local-deploy") {
		t.Fatalf("unexpected version output: %q", out.String())
	}
}

func TestSetupAndDeployFlagPropagation(t *testing.T) {
	dir := t.TempDir()
	writeTempDeployEnv(t, dir, ".env.deploy.staging", "APP_KEY=base64:abc=\nAPP_URL=https://find-mass.com\n")

	var gotSetup cmd.SetupFlags
	var gotDeployCfg *config.Config
	var gotVerbose bool

	handlers := cmd.DefaultHandlers()
	handlers.Setup = func(_ context.Context, _ drivers.AppDriver, _ *cmd.GlobalOptions, f cmd.SetupFlags) error {
		gotSetup = f
		return nil
	}
	handlers.Deploy = func(_ context.Context, _ drivers.AppDriver, g *cmd.GlobalOptions, cfg *config.Config, _ map[string]string, _ string) error {
		gotDeployCfg = cfg
		gotVerbose = g.Verbose
		return nil
	}

	opts := &cmd.GlobalOptions{ProjectDir: dir}
	root := cmd.NewRootCommand(opts, handlers)
	root.SetArgs([]string{"laravel", "setup", "--force", "--with-nginx"})
	if err := root.Execute(); err != nil {
		t.Fatalf("setup failed: %v", err)
	}
	if !gotSetup.Force || !gotSetup.WithNginx {
		t.Fatalf("setup flags not captured: %+v", gotSetup)
	}

	opts2 := &cmd.GlobalOptions{ProjectDir: dir}
	root2 := cmd.NewRootCommand(opts2, handlers)
	root2.SetArgs([]string{
		"laravel", "deploy",
		"--env", "staging",
		"--verbose",
		"--platform", "linux/arm64",
		"--transfer", "file",
		"--setup-ssl",
		"--ssl-email", "tls@find-mass.com",
		"--keep-releases", "7",
		"--allow-public-ports",
		"--force",
	})
	if err := root2.Execute(); err != nil {
		t.Fatalf("deploy failed: %v", err)
	}
	if !gotVerbose ||
		gotDeployCfg.Platform != "linux/arm64" ||
		gotDeployCfg.TransferMode != "file" ||
		!gotDeployCfg.SetupSSL ||
		gotDeployCfg.SSLEmail != "tls@find-mass.com" ||
		gotDeployCfg.KeepReleases != 7 ||
		!gotDeployCfg.AllowPublicPorts ||
		!gotDeployCfg.Force {
		t.Fatalf("deploy CLI overrides mismatch: verbose=%v cfg=%+v", gotVerbose, gotDeployCfg)
	}
}

func TestMutuallyExclusiveFlagsAndMultiArchRejection(t *testing.T) {
	dir := t.TempDir()
	writeTempDeployEnv(t, dir, ".env.deploy.production", "")

	// --ufw and --no-ufw together must fail.
	root := cmd.NewRootCommand(&cmd.GlobalOptions{ProjectDir: dir}, cmd.DefaultHandlers())
	root.SetArgs([]string{"spa", "init", "--ufw", "--no-ufw"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "both --ufw and --no-ufw") {
		t.Fatalf("expected --ufw/--no-ufw conflict error, got: %v", err)
	}

	// --service and --all together on logs must fail.
	root2 := cmd.NewRootCommand(&cmd.GlobalOptions{ProjectDir: dir}, cmd.DefaultHandlers())
	root2.SetArgs([]string{"spa", "logs", "--service", "redis", "--all"})
	if err := root2.Execute(); err == nil || !strings.Contains(err.Error(), "both --service and --all") {
		t.Fatalf("expected --service/--all conflict error, got: %v", err)
	}

	// Multi-arch --platform flag must fail pre-flight.
	root3 := cmd.NewRootCommand(&cmd.GlobalOptions{ProjectDir: dir}, cmd.DefaultHandlers())
	root3.SetArgs([]string{"spa", "check", "--platform", "linux/amd64,linux/arm64"})
	if err := root3.Execute(); err == nil || !strings.Contains(err.Error(), "multi-platform") {
		t.Fatalf("expected multi-architecture error on CLI --platform, got: %v", err)
	}
}

func TestRollbackCLIGuardsAcrossDrivers(t *testing.T) {
	dir := t.TempDir()
	writeTempDeployEnv(t, dir, ".env.deploy.production", "")

	var lastDecision drivers.RollbackDecision
	called := false
	handlers := cmd.DefaultHandlers()
	handlers.Rollback = func(_ context.Context, _ drivers.AppDriver, _ *cmd.GlobalOptions, _ *config.Config, dec drivers.RollbackDecision) error {
		called = true
		lastDecision = dec
		return nil
	}

	// 1. Laravel rollback fails immediately even with --force and without needing env file.
	r1 := cmd.NewRootCommand(&cmd.GlobalOptions{ProjectDir: t.TempDir()}, handlers)
	r1.SetArgs([]string{"laravel", "rollback", "--force"})
	if err := r1.Execute(); err == nil || !strings.Contains(err.Error(), "fix forward") {
		t.Fatalf("expected laravel rollback hard failure, got: %v", err)
	}
	if called {
		t.Fatal("rollback handler should never be called for laravel")
	}

	// 2. Go rollback fails by default even with --force when DEPLOY_DISABLE_ROLLBACK is not false.
	r2 := cmd.NewRootCommand(&cmd.GlobalOptions{ProjectDir: dir}, handlers)
	r2.SetArgs([]string{"go", "rollback", "--force"})
	if err := r2.Execute(); err == nil || !strings.Contains(err.Error(), "DEPLOY_DISABLE_ROLLBACK=false") {
		t.Fatalf("expected default go rollback failure, got: %v", err)
	}

	// 3. Go rollback with DEPLOY_DISABLE_ROLLBACK=false + --force reaches handler with migration warning flag set.
	writeTempDeployEnv(t, dir, ".env.deploy.unlocked", "DEPLOY_DISABLE_ROLLBACK=false\n")
	r3 := cmd.NewRootCommand(&cmd.GlobalOptions{ProjectDir: dir}, handlers)
	r3.SetArgs([]string{"go", "rollback", "--env", "unlocked", "--force"})
	if err := r3.Execute(); err != nil {
		t.Fatalf("expected unlocked + forced go rollback to reach handler, got: %v", err)
	}
	if !called || !lastDecision.RequiresMigrationWarningConfirm {
		t.Fatalf("expected migration warning prompt requirement on Go rollback, got called=%v decision=%+v", called, lastDecision)
	}

	// 4. SPA rollback succeeds by default.
	called = false
	r4 := cmd.NewRootCommand(&cmd.GlobalOptions{ProjectDir: dir}, handlers)
	r4.SetArgs([]string{"spa", "rollback", "-e", "production"})
	if err := r4.Execute(); err != nil {
		t.Fatalf("expected spa rollback to reach handler, got: %v", err)
	}
	if !called || !lastDecision.RequiresStandardConfirm || lastDecision.RequiresMigrationWarningConfirm {
		t.Fatalf("unexpected SPA rollback decision: %+v", lastDecision)
	}
}

func TestRemainingSubcommandsRouteFlagsAndConfig(t *testing.T) {
	dir := t.TempDir()
	writeTempDeployEnv(t, dir, ".env.deploy.production", "")

	var hit []string
	h := cmd.DefaultHandlers()
	h.Check = func(_ context.Context, _ drivers.AppDriver, _ *cmd.GlobalOptions, cfg *config.Config, _ map[string]string, _ string) error {
		if cfg.AllowPublicPorts {
			hit = append(hit, "check")
		}
		return nil
	}
	h.Init = func(_ context.Context, _ drivers.AppDriver, _ *cmd.GlobalOptions, cfg *config.Config, _ map[string]string, _ string) error {
		if !cfg.UFW && cfg.Force {
			hit = append(hit, "init")
		}
		return nil
	}
	h.Status = func(_ context.Context, _ drivers.AppDriver, _ *cmd.GlobalOptions, _ *config.Config, f cmd.StatusFlags) error {
		if f.JSON {
			hit = append(hit, "status")
		}
		return nil
	}
	h.SSL = func(_ context.Context, _ drivers.AppDriver, _ *cmd.GlobalOptions, cfg *config.Config) error {
		if cfg.SSLEmail == "sec@find-mass.com" && cfg.Force {
			hit = append(hit, "ssl")
		}
		return nil
	}
	h.Logs = func(_ context.Context, _ drivers.AppDriver, _ *cmd.GlobalOptions, _ *config.Config, f cmd.LogsFlags) error {
		if f.Follow && f.Tail == 50 && f.Service == "redis" {
			hit = append(hit, "logs")
		}
		return nil
	}
	h.Destroy = func(_ context.Context, _ drivers.AppDriver, _ *cmd.GlobalOptions, cfg *config.Config) error {
		if cfg.Force {
			hit = append(hit, "destroy")
		}
		return nil
	}
	h.Cleanup = func(_ context.Context, _ drivers.AppDriver, _ *cmd.GlobalOptions, cfg *config.Config) error {
		if cfg.Force {
			hit = append(hit, "cleanup")
		}
		return nil
	}

	invocations := [][]string{
		{"spa", "check", "--allow-public-ports"},
		{"spa", "init", "--no-ufw", "--force"},
		{"spa", "status", "--json"},
		{"spa", "ssl", "--email", "sec@find-mass.com", "--force"},
		{"spa", "logs", "-f", "--tail", "50", "--service", "redis"},
		{"spa", "destroy", "--force"},
		{"spa", "cleanup", "--force"},
	}

	for _, args := range invocations {
		r := cmd.NewRootCommand(&cmd.GlobalOptions{ProjectDir: dir}, h)
		r.SetArgs(args)
		if err := r.Execute(); err != nil {
			t.Fatalf("args %v failed: %v", args, err)
		}
	}

	want := []string{"check", "init", "status", "ssl", "logs", "destroy", "cleanup"}
	if !reflect.DeepEqual(hit, want) {
		t.Fatalf("routed commands = %v, want %v", hit, want)
	}
}

func TestDefaultSetupEndToEndCLI(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer

	root := cmd.NewRootCommand(&cmd.GlobalOptions{ProjectDir: dir, NoTTY: false}, cmd.DefaultHandlers())
	root.SetOut(&out)
	root.SetArgs([]string{"laravel", "setup", "--with-nginx"})
	if err := root.Execute(); err != nil {
		t.Fatalf("laravel setup --with-nginx failed: %v", err)
	}
	if !strings.Contains(out.String(), "Scaffolded") || !strings.Contains(out.String(), ".deploy/nginx/site_ssl.conf.tmpl") {
		t.Fatalf("unexpected setup CLI output:\n%s", out.String())
	}

	// Re-running with --force + --no-tty must refuse interactive overwrite safely.
	rootNoTTY := cmd.NewRootCommand(&cmd.GlobalOptions{ProjectDir: dir}, cmd.DefaultHandlers())
	rootNoTTY.SetArgs([]string{"laravel", "setup", "--force", "--no-tty"})
	if err := rootNoTTY.Execute(); err == nil || !strings.Contains(err.Error(), "--no-tty") {
		t.Fatalf("expected --no-tty overwrite guard error, got: %v", err)
	}

	// Re-running with --force + interactive "y\n" succeeds.
	out.Reset()
	rootForce := cmd.NewRootCommand(&cmd.GlobalOptions{ProjectDir: dir, NoTTY: false}, cmd.DefaultHandlers())
	rootForce.SetIn(strings.NewReader("y\n"))
	rootForce.SetOut(&out)
	rootForce.SetArgs([]string{"laravel", "setup", "--force"})
	if err := rootForce.Execute(); err != nil {
		t.Fatalf("laravel setup --force with confirmation failed: %v", err)
	}
}

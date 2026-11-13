package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func baseRawEnv() map[string]string {
	return map[string]string{
		"DEPLOY_HOST":   "203.0.113.42",
		"DEPLOY_USER":   "ubuntu",
		"DEPLOY_DOMAIN": "Find-Mass.com",
		"APP_KEY":       "base64:secret=",
	}
}

func TestBuildConfig_DefaultsAndDriverFallbacks(t *testing.T) {
	defaults := DriverDefaults{
		ContainerPort:     8080,
		ContainerUID:      1337,
		ContainerGID:      1000,
		HealthPath:        "/up",
		ClientMaxBodySize: "50m",
		StopGracePeriod:   65 * time.Second,
		DisableRollback:   true,
	}

	cfg, appEnv, err := BuildConfig(baseRawEnv(), defaults, CLIOverrides{})
	if err != nil {
		t.Fatalf("BuildConfig unexpected error: %v", err)
	}

	if cfg.Domain != "find-mass.com" || cfg.SanitizedDomain != "find-mass-com" {
		t.Fatalf("domain normalization failed: %q / %q", cfg.Domain, cfg.SanitizedDomain)
	}
	if cfg.Platform != "auto" {
		t.Fatalf("Platform = %q, want auto", cfg.Platform)
	}
	if cfg.WebServer != "nginx" {
		t.Fatalf("WebServer = %q, want nginx", cfg.WebServer)
	}
	if cfg.ContainerPort != 8080 || cfg.ContainerUID != 1337 || cfg.ContainerGID != 1000 {
		t.Fatalf("driver container defaults not applied: %+v", cfg)
	}
	if cfg.SSLEmail != "admin@find-mass.com" {
		t.Fatalf("SSLEmail = %q, want admin@find-mass.com", cfg.SSLEmail)
	}
	if !cfg.DisableRollback || cfg.DisableRollbackSet {
		t.Fatalf("DisableRollback = %v (set=%v), want true (set=false)", cfg.DisableRollback, cfg.DisableRollbackSet)
	}
	if cfg.AppDeployDir() != "/opt/deployments/find-mass-com" {
		t.Fatalf("AppDeployDir = %q", cfg.AppDeployDir())
	}
	if appEnv["APP_KEY"] != "base64:secret=" || len(appEnv) != 1 {
		t.Fatalf("unexpected appEnv: %#v", appEnv)
	}
}

func TestBuildConfig_DomainAliasesAndCLIOverrides(t *testing.T) {
	raw := baseRawEnv()
	raw["DEPLOY_DOMAIN_ALIASES"] = "www.find-mass.com, WWW.find-mass.com , legacy.find-mass.com"
	raw["DEPLOY_REDIRECT_ALIASES"] = "false"
	raw["DEPLOY_DISABLE_ROLLBACK"] = "false"
	raw["DEPLOY_BUILD_ARGS"] = "GIT_SHA, BUILD_VERSION"
	raw["DEPLOY_SSH_KEY_PATH"] = "~/.ssh/id_ed25519"

	keep := 5
	ufw := false
	overrides := CLIOverrides{
		Platform:         "linux/arm64",
		TransferMode:     "file",
		SSLEmail:         "ops@find-mass.com",
		KeepReleases:     &keep,
		UFW:              &ufw,
		AllowPublicPorts: true,
		Force:            true,
		SetupSSL:         true,
	}

	cfg, _, err := BuildConfig(raw, DriverDefaults{DisableRollback: true}, overrides)
	if err != nil {
		t.Fatalf("BuildConfig unexpected error: %v", err)
	}

	wantAliases := []string{"www.find-mass.com", "legacy.find-mass.com"}
	if !reflect.DeepEqual(cfg.DomainAliases, wantAliases) {
		t.Fatalf("DomainAliases = %v, want %v", cfg.DomainAliases, wantAliases)
	}
	wantAll := []string{"find-mass.com", "www.find-mass.com", "legacy.find-mass.com"}
	if !reflect.DeepEqual(cfg.AllDomains(), wantAll) {
		t.Fatalf("AllDomains = %v, want %v", cfg.AllDomains(), wantAll)
	}
	if cfg.RedirectAliases {
		t.Fatal("RedirectAliases should be false")
	}
	if cfg.DisableRollback || !cfg.DisableRollbackSet {
		t.Fatalf("DisableRollback = %v (set=%v), want false (set=true)", cfg.DisableRollback, cfg.DisableRollbackSet)
	}
	if cfg.Platform != "linux/arm64" || cfg.TransferMode != "file" || cfg.SSLEmail != "ops@find-mass.com" {
		t.Fatalf("CLI overrides failed: %+v", cfg)
	}
	if cfg.KeepReleases != 5 || cfg.UFW {
		t.Fatalf("pointer CLI overrides failed: KeepReleases=%d UFW=%v", cfg.KeepReleases, cfg.UFW)
	}
	if strings.HasPrefix(cfg.SSHKeyPath, "~") {
		t.Fatalf("SSHKeyPath ~ was not expanded: %q", cfg.SSHKeyPath)
	}
	if !reflect.DeepEqual(cfg.BuildArgs, []string{"GIT_SHA", "BUILD_VERSION"}) {
		t.Fatalf("BuildArgs = %v", cfg.BuildArgs)
	}
}

func TestValidatePlatformAndRemoteResolution(t *testing.T) {
	// Reject multi-arch comma-separated strings explicitly.
	err := ValidatePlatform("linux/amd64,linux/arm64")
	if err == nil || !strings.Contains(err.Error(), "multi-architecture") {
		t.Fatalf("expected multi-architecture error, got: %v", err)
	}

	// Reject non-Linux or malformed platform strings.
	for _, bad := range []string{"", "darwin/arm64", "linux/", "amd64"} {
		if err := ValidatePlatform(bad); err == nil {
			t.Fatalf("expected ValidatePlatform(%q) to fail", bad)
		}
	}

	// Auto resolution from uname -m.
	got, err := ResolveTargetPlatform("auto", "x86_64\n")
	if err != nil || got != "linux/amd64" {
		t.Fatalf("ResolveTargetPlatform(auto, x86_64) = %q, %v", got, err)
	}
	got, err = ResolveTargetPlatform("auto", "aarch64")
	if err != nil || got != "linux/arm64" {
		t.Fatalf("ResolveTargetPlatform(auto, aarch64) = %q, %v", got, err)
	}
	got, err = ResolveTargetPlatform("linux/arm64", "arm64")
	if err != nil || got != "linux/arm64" {
		t.Fatalf("ResolveTargetPlatform(linux/arm64, arm64) = %q, %v", got, err)
	}

	// Explicit architecture mismatch against remote host fails pre-flight.
	_, err = ResolveTargetPlatform("linux/amd64", "aarch64")
	if err == nil || !strings.Contains(err.Error(), "architecture mismatch") {
		t.Fatalf("expected architecture mismatch error, got: %v", err)
	}
}

func TestBuildConfig_ValidationErrors(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(m map[string]string)
		wantSub string
	}{
		{
			name: "missing required keys",
			mutate: func(m map[string]string) {
				delete(m, "DEPLOY_HOST")
				delete(m, "DEPLOY_USER")
			},
			wantSub: "DEPLOY_HOST, DEPLOY_USER",
		},
		{
			name: "domain with protocol rejected",
			mutate: func(m map[string]string) {
				m["DEPLOY_DOMAIN"] = "https://find-mass.com"
			},
			wantSub: "invalid DEPLOY_DOMAIN",
		},
		{
			name: "alias repeating primary domain rejected",
			mutate: func(m map[string]string) {
				m["DEPLOY_DOMAIN_ALIASES"] = "find-mass.com"
			},
			wantSub: "cannot repeat primary DEPLOY_DOMAIN",
		},
		{
			name: "unsupported webserver rejected in v1",
			mutate: func(m map[string]string) {
				m["DEPLOY_WEBSERVER"] = "caddy"
			},
			wantSub: "unsupported DEPLOY_WEBSERVER",
		},
		{
			name: "multi-arch platform rejected",
			mutate: func(m map[string]string) {
				m["DEPLOY_PLATFORM"] = "linux/amd64,linux/arm64"
			},
			wantSub: "multi-architecture",
		},
		{
			name: "only blue port set rejected",
			mutate: func(m map[string]string) {
				m["DEPLOY_BLUE_PORT"] = "8080"
			},
			wantSub: "must either both be set or both be omitted",
		},
		{
			name: "identical blue and green ports rejected",
			mutate: func(m map[string]string) {
				m["DEPLOY_BLUE_PORT"] = "8080"
				m["DEPLOY_GREEN_PORT"] = "8080"
			},
			wantSub: "must be distinct",
		},
		{
			name: "privileged blue port rejected",
			mutate: func(m map[string]string) {
				m["DEPLOY_BLUE_PORT"] = "80"
				m["DEPLOY_GREEN_PORT"] = "81"
			},
			wantSub: "DEPLOY_BLUE_PORT",
		},
		{
			name: "invalid transfer mode rejected",
			mutate: func(m map[string]string) {
				m["DEPLOY_TRANSFER_MODE"] = "rsync"
			},
			wantSub: "DEPLOY_TRANSFER_MODE",
		},
		{
			name: "invalid client max body size rejected",
			mutate: func(m map[string]string) {
				m["DEPLOY_CLIENT_MAX_BODY_SIZE"] = "50megabytes"
			},
			wantSub: "DEPLOY_CLIENT_MAX_BODY_SIZE",
		},
		{
			name: "invalid build arg name rejected",
			mutate: func(m map[string]string) {
				m["DEPLOY_BUILD_ARGS"] = "123_INVALID"
			},
			wantSub: "DEPLOY_BUILD_ARGS",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := baseRawEnv()
			tc.mutate(raw)
			_, _, err := BuildConfig(raw, DriverDefaults{}, CLIOverrides{})
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("got err = %v, expected substring %q", err, tc.wantSub)
			}
		})
	}
}

func TestLoadFile_EndToEnd(t *testing.T) {
	tmp := t.TempDir()
	envPath := filepath.Join(tmp, ".env.deploy.production")
	content := "DEPLOY_HOST=198.51.100.7\nDEPLOY_USER=deploy\nDEPLOY_DOMAIN=api.example.org\nAPP_ENV=production\n"
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, appEnv, err := LoadFile(envPath, DriverDefaults{ContainerPort: 8080}, CLIOverrides{})
	if err != nil {
		t.Fatalf("LoadFile error: %v", err)
	}
	if cfg.Host != "198.51.100.7" || appEnv["APP_ENV"] != "production" {
		t.Fatalf("unexpected LoadFile result: cfg=%+v appEnv=%#v", cfg, appEnv)
	}
}

func TestBuildConfig_AllOptionalDeployVarsAndArmv7(t *testing.T) {
	raw := baseRawEnv()
	raw["DEPLOY_PORT"] = "2222"
	raw["DEPLOY_PATH"] = "/srv/apps/"
	raw["DEPLOY_DOCKERFILE"] = "docker/Dockerfile.prod"
	raw["DEPLOY_COMPOSE_FILE"] = "compose.prod.yml"
	raw["DEPLOY_NGINX_TEMPLATE_DIR"] = "ops/nginx"
	raw["DEPLOY_CONTAINER_PORT"] = "9000"
	raw["DEPLOY_CONTAINER_UID"] = "1001"
	raw["DEPLOY_CONTAINER_GID"] = "1002"
	raw["DEPLOY_BLUE_PORT"] = "9080"
	raw["DEPLOY_GREEN_PORT"] = "9081"
	raw["DEPLOY_HEALTH_PATH"] = "healthz"
	raw["DEPLOY_HEALTH_TIMEOUT"] = "90"
	raw["DEPLOY_HEALTH_INTERVAL"] = "5"
	raw["DEPLOY_HEALTH_INITIAL_DELAY"] = "0"
	raw["DEPLOY_KEEP_RELEASES"] = "4"
	raw["DEPLOY_UFW"] = "no"
	raw["DEPLOY_SSL_EMAIL"] = "certs@find-mass.com"
	raw["DEPLOY_CLIENT_MAX_BODY_SIZE"] = "100m"
	raw["DEPLOY_POST_START_CMD"] = "php artisan cache:warm"

	cfg, _, err := BuildConfig(raw, DriverDefaults{}, CLIOverrides{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Port != 2222 ||
		cfg.DeployPath != "/srv/apps" ||
		cfg.Dockerfile != "docker/Dockerfile.prod" ||
		cfg.ComposeFile != "compose.prod.yml" ||
		cfg.NginxTemplateDir != "ops/nginx" ||
		cfg.ContainerPort != 9000 ||
		cfg.ContainerUID != 1001 ||
		cfg.ContainerGID != 1002 ||
		cfg.BluePort != 9080 ||
		cfg.GreenPort != 9081 ||
		cfg.HealthPath != "/healthz" ||
		cfg.HealthTimeout != 90*time.Second ||
		cfg.HealthInterval != 5*time.Second ||
		cfg.HealthInitialDelay != 0 ||
		cfg.KeepReleases != 4 ||
		cfg.UFW ||
		cfg.SSLEmail != "certs@find-mass.com" ||
		cfg.ClientMaxBodySize != "100m" ||
		cfg.PostStartCmd != "php artisan cache:warm" {
		t.Fatalf("optional fields mismatch: %+v", cfg)
	}

	if got, err := NormalizeUnameArch("armv7l"); err != nil || got != "linux/arm/v7" {
		t.Fatalf("armv7l = %q, %v", got, err)
	}
	if _, err := NormalizeUnameArch("mips64"); err == nil {
		t.Fatal("expected unsupported uname arch error")
	}
}

package config

import (
	"encoding/base64"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func required() map[string]string {
	return map[string]string{
		"DEPLOY_APP":    "laravel",
		"DEPLOY_HOST":   "203.0.113.10",
		"DEPLOY_USER":   "deploy",
		"DEPLOY_DOMAIN": "Example.com",
		"APP_KEY":       "base64:secret=",
	}
}

func with(base map[string]string, kv ...string) map[string]string {
	for i := 0; i < len(kv); i += 2 {
		base[kv[i]] = kv[i+1]
	}
	return base
}

func noEnv(string) (string, bool) { return "", false }

func envOf(kv ...string) func(string) (string, bool) {
	m := with(map[string]string{}, kv...)
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func parse(t *testing.T, values map[string]string, opts Options) *Config {
	t.Helper()
	if opts.LookupEnv == nil {
		opts.LookupEnv = noEnv
	}
	cfg, _, err := Parse(values, opts)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return cfg
}

// fixed returns a Defaults lookup that knows only the laravel driver.
func fixed(d Defaults) func(string) (Defaults, error) {
	return func(app string) (Defaults, error) {
		if app != "laravel" {
			return Defaults{}, fmt.Errorf("unknown DEPLOY_APP %q", app)
		}
		return d, nil
	}
}

func TestParse_UnknownDriver(t *testing.T) {
	values := required()
	values["DEPLOY_APP"] = "Rails"
	if _, _, err := Parse(values, Options{LookupEnv: noEnv, Defaults: fixed(Defaults{})}); err == nil || !strings.Contains(err.Error(), `"rails"`) {
		t.Fatalf("Parse with an unknown driver = %v", err)
	}
}

func TestParse_DefaultsAndDriverFallbacks(t *testing.T) {
	cfg, appEnv, err := Parse(required(), Options{LookupEnv: noEnv, Defaults: fixed(Defaults{
		ContainerPort: 9000, ContainerUID: 1337, ContainerGID: 1000, HealthPath: "/up",
		ClientMaxBodySize: "20m", StopGracePeriod: time.Minute, DisableRollback: true,
	})})
	if err != nil {
		t.Fatal(err)
	}
	want := &Config{
		App: "laravel", Host: "203.0.113.10", Port: 22, User: "deploy",
		Domain: "example.com", SanitizedDomain: "example_com", RedirectAliases: true,
		Privilege: "auto", DeployPath: "/opt/deployments", Platform: "auto", Dockerfile: "Dockerfile", ComposeFile: "docker-compose.deploy.yml",
		WebServer: "nginx", NginxTemplateDir: ".deploy/nginx", ClientMaxBodySize: "20m",
		UFW:           true,
		ContainerPort: 9000, ContainerUID: 1337, ContainerGID: 1000, StopGracePeriod: time.Minute,
		HealthPath: "/up", HealthTimeout: 60 * time.Second, HealthInterval: 2 * time.Second, HealthInitialDelay: 3 * time.Second,
		KeepReleases: 3, DisableRollback: true, TransferMode: "stream",
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("Parse defaults:\n got %+v\nwant %+v", cfg, want)
	}
	if !maps.Equal(appEnv, map[string]string{"APP_KEY": "base64:secret="}) {
		t.Fatalf("appEnv = %v", appEnv)
	}
	if cfg.AppDeployDir() != "/opt/deployments/example_com" {
		t.Fatalf("AppDeployDir = %q", cfg.AppDeployDir())
	}

	// With empty driver defaults, the core fallbacks apply.
	bare := parse(t, required(), Options{})
	if bare.ContainerPort != 8080 || bare.HealthPath != "/" || bare.ClientMaxBodySize != "50m" || bare.StopGracePeriod != 10*time.Second {
		t.Fatalf("core fallbacks: %+v", bare)
	}
}

func TestParse_EverySetting(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "id_ed25519")
	cfg := parse(t, with(required(),
		"DEPLOY_PORT", "2222",
		"DEPLOY_DOMAIN_ALIASES", "WWW.example.com, www.example.com,api.example.com",
		"DEPLOY_REDIRECT_ALIASES", "no",
		"DEPLOY_SSH_KEY_FILE", keyFile,
		"DEPLOY_PATH", "/srv/sites/",
		"DEPLOY_PLATFORM", "linux/arm/v7",
		"DEPLOY_DOCKERFILE", "docker/Dockerfile",
		"DEPLOY_COMPOSE_FILE", "compose.prod.yml",
		"DEPLOY_BUILD_ARGS", "VERSION, SENTRY_RELEASE,VERSION",
		"DEPLOY_TRANSFER_MODE", "FILE",
		"DEPLOY_NGINX_TEMPLATE_DIR", "ops/nginx",
		"DEPLOY_CLIENT_MAX_BODY_SIZE", "512k",
		"DEPLOY_SSL_EMAIL", "tls@example.com",
		"DEPLOY_UFW", "false",
		"DEPLOY_CONTAINER_PORT", "3000",
		"DEPLOY_CONTAINER_UID", "0",
		"DEPLOY_CONTAINER_GID", "33",
		"DEPLOY_BLUE_PORT", "9100",
		"DEPLOY_GREEN_PORT", "9101",
		"DEPLOY_HEALTH_PATH", "healthz",
		"DEPLOY_HEALTH_TIMEOUT", "120",
		"DEPLOY_HEALTH_INTERVAL", "5",
		"DEPLOY_HEALTH_INITIAL_DELAY", "0",
		"DEPLOY_POST_START_CMD", "  php artisan cache:clear ",
		"DEPLOY_KEEP_RELEASES", "5",
		"DEPLOY_DISABLE_ROLLBACK", "0",
		"DEPLOY_PRIVILEGE", "Helper",
	), Options{Defaults: fixed(Defaults{DisableRollback: true})})

	checks := []struct {
		name      string
		got, want any
	}{
		{"Port", cfg.Port, 2222},
		{"DomainAliases", cfg.DomainAliases, []string{"www.example.com", "api.example.com"}},
		{"RedirectAliases", cfg.RedirectAliases, false},
		{"SSHKeyFile", cfg.SSHKeyFile, keyFile},
		{"DeployPath", cfg.DeployPath, "/srv/sites"},
		{"Platform", cfg.Platform, "linux/arm/v7"},
		{"Dockerfile", cfg.Dockerfile, "docker/Dockerfile"},
		{"ComposeFile", cfg.ComposeFile, "compose.prod.yml"},
		{"BuildArgs", cfg.BuildArgs, []string{"VERSION", "SENTRY_RELEASE"}},
		{"TransferMode", cfg.TransferMode, "file"},
		{"NginxTemplateDir", cfg.NginxTemplateDir, "ops/nginx"},
		{"ClientMaxBodySize", cfg.ClientMaxBodySize, "512k"},
		{"SSLEmail", cfg.SSLEmail, "tls@example.com"},
		{"UFW", cfg.UFW, false},
		{"ContainerPort", cfg.ContainerPort, 3000},
		{"ContainerUID", cfg.ContainerUID, 0},
		{"ContainerGID", cfg.ContainerGID, 33},
		{"BluePort", cfg.BluePort, 9100},
		{"GreenPort", cfg.GreenPort, 9101},
		{"HealthPath", cfg.HealthPath, "/healthz"},
		{"HealthTimeout", cfg.HealthTimeout, 2 * time.Minute},
		{"HealthInterval", cfg.HealthInterval, 5 * time.Second},
		{"HealthInitialDelay", cfg.HealthInitialDelay, time.Duration(0)},
		{"PostStartCmd", cfg.PostStartCmd, "php artisan cache:clear"},
		{"KeepReleases", cfg.KeepReleases, 5},
		{"DisableRollback", cfg.DisableRollback, false},
		{"Privilege", cfg.Privilege, "helper"},
		{"AllDomains", cfg.AllDomains(), []string{"example.com", "www.example.com", "api.example.com"}},
	}
	for _, c := range checks {
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("%s = %#v, want %#v", c.name, c.got, c.want)
		}
	}
}

func TestParse_EnvUnset(t *testing.T) {
	cfg := parse(t, with(required(), "DEPLOY_ENV_UNSET", " OLD_SECRET, LEGACY_URL,OLD_SECRET "), Options{})
	if !slices.Equal(cfg.EnvUnset, []string{"OLD_SECRET", "LEGACY_URL"}) {
		t.Fatalf("EnvUnset = %v", cfg.EnvUnset)
	}
	for value, want := range map[string]string{
		"NOT-A-NAME":  "not an app variable name",
		"DEPLOY_HOST": "not an app variable name",
		"APP_KEY":     "the env file sets it", // required() sets APP_KEY
	} {
		if _, _, err := Parse(with(required(), "DEPLOY_ENV_UNSET", value), Options{LookupEnv: noEnv}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("DEPLOY_ENV_UNSET=%s: %v, want %q", value, err, want)
		}
	}
}

func TestParse_ReleaseCmd(t *testing.T) {
	opts := Options{Defaults: fixed(Defaults{ReleaseCmd: "php artisan migrate --force"})}
	for value, want := range map[string]string{
		"":                 "php artisan migrate --force", // the driver's default
		"none":             "",
		"NONE":             "",
		"./bin/migrate up": "./bin/migrate up",
	} {
		values := required()
		if value != "" {
			values = with(values, "DEPLOY_RELEASE_CMD", value)
		}
		if got := parse(t, values, opts).ReleaseCmd; got != want {
			t.Errorf("DEPLOY_RELEASE_CMD=%q: ReleaseCmd = %q, want %q", value, got, want)
		}
	}
}

func TestParse_Overrides(t *testing.T) {
	cfg := parse(t, with(required(), "DEPLOY_PLATFORM", "linux/amd64", "DEPLOY_UFW", "true"), Options{
		Overrides: map[string]string{"DEPLOY_PLATFORM": "linux/arm64", "DEPLOY_UFW": "false", "DEPLOY_KEEP_RELEASES": ""},
	})
	if cfg.Platform != "linux/arm64" || cfg.UFW || cfg.KeepReleases != 3 {
		t.Fatalf("overrides: platform=%q ufw=%v keep=%d", cfg.Platform, cfg.UFW, cfg.KeepReleases)
	}
	if _, _, err := Parse(required(), Options{LookupEnv: noEnv, Overrides: map[string]string{"DEPLOY_TRANSFER_MODE": "rsync"}}); err == nil ||
		!strings.Contains(err.Error(), "DEPLOY_TRANSFER_MODE") {
		t.Fatalf("invalid override error = %v", err)
	}
}

func TestParse_InvalidValues(t *testing.T) {
	tests := []struct {
		kv      []string
		wantErr string
	}{
		{[]string{"DEPLOY_APP", "Laravel 11"}, "invalid DEPLOY_APP"},
		{[]string{"DEPLOY_DOMAIN", "https://example.com"}, "invalid DEPLOY_DOMAIN"},
		{[]string{"DEPLOY_DOMAIN_ALIASES", "www.example.com,not a domain"}, "invalid DEPLOY_DOMAIN_ALIASES"},
		{[]string{"DEPLOY_DOMAIN_ALIASES", "example.com"}, "repeats DEPLOY_DOMAIN"},
		{[]string{"DEPLOY_REDIRECT_ALIASES", "maybe"}, "invalid DEPLOY_REDIRECT_ALIASES"},
		{[]string{"DEPLOY_PORT", "0"}, "invalid DEPLOY_PORT"},
		{[]string{"DEPLOY_PORT", "ssh"}, "invalid DEPLOY_PORT"},
		{[]string{"DEPLOY_PATH", "relative/path"}, "invalid DEPLOY_PATH"},
		{[]string{"DEPLOY_PATH", "/"}, "invalid DEPLOY_PATH"},
		{[]string{"DEPLOY_PATH", "/opt/../etc"}, "invalid DEPLOY_PATH"},
		{[]string{"DEPLOY_PATH", "/opt/my sites"}, "invalid DEPLOY_PATH"},
		{[]string{"DEPLOY_PATH", "/opt//sites"}, "invalid DEPLOY_PATH"},
		{[]string{"DEPLOY_USER", "Deploy User"}, "invalid DEPLOY_USER"},
		{[]string{"DEPLOY_USER", "deploy ALL=(ALL)"}, "invalid DEPLOY_USER"},
		{[]string{"DEPLOY_PRIVILEGE", "root"}, "invalid DEPLOY_PRIVILEGE"},
		{[]string{"DEPLOY_PLATFORM", "linux/amd64,linux/arm64"}, "multi-platform"},
		{[]string{"DEPLOY_PLATFORM", "windows/amd64"}, "invalid DEPLOY_PLATFORM"},
		{[]string{"DEPLOY_BUILD_ARGS", "OK,NOT-OK"}, "invalid DEPLOY_BUILD_ARGS"},
		{[]string{"DEPLOY_TRANSFER_MODE", "scp"}, "invalid DEPLOY_TRANSFER_MODE"},
		{[]string{"DEPLOY_WEBSERVER", "caddy"}, "invalid DEPLOY_WEBSERVER"},
		{[]string{"DEPLOY_CLIENT_MAX_BODY_SIZE", "50mb"}, "invalid DEPLOY_CLIENT_MAX_BODY_SIZE"},
		{[]string{"DEPLOY_CONTAINER_UID", "-1"}, "invalid DEPLOY_CONTAINER_UID"},
		{[]string{"DEPLOY_BLUE_PORT", "80", "DEPLOY_GREEN_PORT", "8081"}, "invalid DEPLOY_BLUE_PORT"},
		{[]string{"DEPLOY_BLUE_PORT", "9000"}, "set both DEPLOY_BLUE_PORT and DEPLOY_GREEN_PORT"},
		{[]string{"DEPLOY_BLUE_PORT", "9000", "DEPLOY_GREEN_PORT", "9000"}, "must differ"},
		{[]string{"DEPLOY_HEALTH_TIMEOUT", "0"}, "invalid DEPLOY_HEALTH_TIMEOUT"},
		{[]string{"DEPLOY_KEEP_RELEASES", "0"}, "invalid DEPLOY_KEEP_RELEASES"},
		{[]string{"DEPLOY_DISABLE_ROLLBACK", "nope"}, "invalid DEPLOY_DISABLE_ROLLBACK"},
		{[]string{"DEPLOY_SSH_KEY", "not-a-key"}, "invalid DEPLOY_SSH_KEY"},
		{[]string{"DEPLOY_SUDO_PASSWORD_FILE", "/nonexistent/sudo-password"}, "invalid DEPLOY_SUDO_PASSWORD_FILE"},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.kv, "="), func(t *testing.T) {
			_, _, err := Parse(with(required(), tt.kv...), Options{LookupEnv: noEnv})
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestParse_MissingRequired(t *testing.T) {
	_, _, err := Parse(map[string]string{"DEPLOY_HOST": "203.0.113.10"}, Options{LookupEnv: noEnv})
	if err == nil || err.Error() != "missing required settings: DEPLOY_APP, DEPLOY_USER, DEPLOY_DOMAIN" {
		t.Fatalf("error = %v", err)
	}
}

func TestParse_UnknownKeys(t *testing.T) {
	_, _, err := Parse(with(required(),
		"DEPLOY_HEALTHPATH", "/up",
		"DEPLOY_SSH_KEY_PATH", "~/.ssh/id_ed25519",
		"DEPLOY_SOMETHING_ELSE_ENTIRELY", "1",
	), Options{LookupEnv: noEnv})
	if err == nil {
		t.Fatal("expected unknown-key errors")
	}
	for _, want := range []string{
		"unknown setting DEPLOY_HEALTHPATH (did you mean DEPLOY_HEALTH_PATH?)",
		"DEPLOY_SSH_KEY_PATH was renamed to DEPLOY_SSH_KEY_FILE",
		"unknown setting DEPLOY_SOMETHING_ELSE_ENTIRELY (keys starting with DEPLOY_ are reserved",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}

func TestParse_Credentials(t *testing.T) {
	dir := t.TempDir()
	pem := "-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n-----END OPENSSH PRIVATE KEY-----"
	passwordFile := filepath.Join(dir, "sudo")
	knownHostsFile := filepath.Join(dir, "known_hosts")
	if err := os.WriteFile(passwordFile, []byte("s3cret \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(knownHostsFile, []byte("203.0.113.10 ssh-ed25519 AAAA\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("from process env", func(t *testing.T) {
		vals := required()
		delete(vals, "DEPLOY_USER")
		cfg := parse(t, vals, Options{LookupEnv: envOf(
			"DEPLOY_USER", "ci-deploy",
			"DEPLOY_SSH_KEY", base64.StdEncoding.EncodeToString([]byte(pem)),
			"DEPLOY_SSH_KEY_PASSPHRASE", " pass phrase ",
			"DEPLOY_SUDO_PASSWORD_FILE", passwordFile,
			"DEPLOY_SSH_KNOWN_HOSTS_FILE", knownHostsFile,
			"DEPLOY_HOST", "198.51.100.1", // not a credential: ignored
		)})
		if cfg.User != "ci-deploy" || cfg.Host != "203.0.113.10" {
			t.Fatalf("user=%q host=%q", cfg.User, cfg.Host)
		}
		if string(cfg.SSHKey) != pem+"\n" || string(cfg.SSHKeyPassphrase) != " pass phrase " || string(cfg.SudoPassword) != "s3cret " {
			t.Fatalf("credentials: key=%q passphrase=%q sudo=%q", string(cfg.SSHKey), string(cfg.SSHKeyPassphrase), string(cfg.SudoPassword))
		}
		if string(cfg.KnownHosts) != "203.0.113.10 ssh-ed25519 AAAA\n" {
			t.Fatalf("KnownHosts = %q", cfg.KnownHosts)
		}
	})

	t.Run("from file", func(t *testing.T) {
		cfg := parse(t, with(required(), "DEPLOY_SSH_KEY", pem, "DEPLOY_SSH_KNOWN_HOSTS", "example.com ssh-ed25519 AAAA"), Options{})
		if string(cfg.SSHKey) != pem+"\n" || string(cfg.KnownHosts) != "example.com ssh-ed25519 AAAA\n" {
			t.Fatalf("key=%q known_hosts=%q", string(cfg.SSHKey), cfg.KnownHosts)
		}
	})

	conflicts := []struct {
		name    string
		file    []string
		env     []string
		wantErr string
	}{
		{"file and process env", []string{"DEPLOY_SUDO_PASSWORD", "a"}, []string{"DEPLOY_SUDO_PASSWORD", "b"},
			"DEPLOY_SUDO_PASSWORD is set both in the env file and in the process environment"},
		{"value and _FILE", []string{"DEPLOY_SUDO_PASSWORD", "a"}, []string{"DEPLOY_SUDO_PASSWORD_FILE", passwordFile},
			"set either DEPLOY_SUDO_PASSWORD or DEPLOY_SUDO_PASSWORD_FILE, not both"},
		{"key and key file", []string{"DEPLOY_SSH_KEY_FILE", "~/.ssh/id_ed25519"}, []string{"DEPLOY_SSH_KEY", pem},
			"set either DEPLOY_SSH_KEY or DEPLOY_SSH_KEY_FILE, not both"},
	}
	for _, c := range conflicts {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := Parse(with(required(), c.file...), Options{LookupEnv: envOf(c.env...)})
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("error = %v, want %q", err, c.wantErr)
			}
		})
	}

	t.Run("blank process env counts as unset", func(t *testing.T) {
		cfg := parse(t, with(required(), "DEPLOY_SUDO_PASSWORD", "from-file"), Options{LookupEnv: envOf("DEPLOY_SUDO_PASSWORD", "")})
		if string(cfg.SudoPassword) != "from-file" {
			t.Fatalf("SudoPassword = %q", string(cfg.SudoPassword))
		}
	})
}

func TestSecret_IsRedacted(t *testing.T) {
	cfg := &Config{SudoPassword: "hunter2", SSHKey: "-----BEGIN KEY-----"}
	for _, format := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
		if out := fmt.Sprintf(format, cfg); strings.Contains(out, "hunter2") || strings.Contains(out, "BEGIN KEY") {
			t.Errorf("fmt %s leaked a secret: %s", format, out)
		}
	}
	if string(cfg.SudoPassword) != "hunter2" {
		t.Fatal("string conversion must return the real value")
	}
	if got := SecretKeys(); !slices.Equal(got, []string{"DEPLOY_SSH_KEY", "DEPLOY_SSH_KEY_PASSPHRASE", "DEPLOY_SUDO_PASSWORD"}) {
		t.Fatalf("SecretKeys = %v", got)
	}
}

func TestSettingsTable_IsConsistent(t *testing.T) {
	seen := map[string]bool{}
	for _, s := range settings {
		if seen[s.Key] {
			t.Errorf("%s is listed twice", s.Key)
		}
		seen[s.Key] = true
		if !strings.HasPrefix(s.Key, DeployEnvPrefix) || s.Doc == "" || s.set == nil {
			t.Errorf("%s: needs the DEPLOY_ prefix, a Doc and a setter", s.Key)
		}
		if s.Required && (s.Default != "" || s.DefaultDoc != "") {
			t.Errorf("%s: a required setting cannot have a default", s.Key)
		}
		if s.Secret && !s.Env {
			t.Errorf("%s: secrets must also be readable from the process environment", s.Key)
		}
		if base, ok := strings.CutSuffix(s.Key, "_FILE"); ok {
			if v, isVariant := lookupSetting(base); isVariant && (!s.Env || !v.Env) {
				t.Errorf("%s: credential _FILE variants and their base key must both be Env", s.Key)
			}
		}
	}
	for old, replacement := range renamed {
		if seen[old] || !seen[replacement] {
			t.Errorf("renamed[%s] = %s is inconsistent", old, replacement)
		}
	}
	// Every documented default must itself be valid.
	if _, _, err := Parse(required(), Options{LookupEnv: noEnv}); err != nil {
		t.Fatal(err)
	}
}

func TestValidatePlatform(t *testing.T) {
	for _, ok := range []string{"auto", "linux/amd64", "linux/arm64", "linux/arm/v7"} {
		if err := ValidatePlatform(ok); err != nil {
			t.Errorf("ValidatePlatform(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"", "linux", "linux//", "darwin/arm64", "linux/amd64,linux/arm64", "linux/arm/v7/extra"} {
		if err := ValidatePlatform(bad); err == nil {
			t.Errorf("ValidatePlatform(%q) succeeded", bad)
		}
	}
}

func TestExpandHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip(err)
	}
	for in, want := range map[string]string{"~": home, "~/.ssh/id": filepath.Join(home, ".ssh/id"), "/abs": "/abs", "rel/~": "rel/~"} {
		if got, err := ExpandHome(in); err != nil || got != want {
			t.Errorf("ExpandHome(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

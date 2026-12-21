package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const minimalEnvFile = "DEPLOY_APP=spa\nDEPLOY_HOST=203.0.113.10\nDEPLOY_USER=deploy\nDEPLOY_DOMAIN=example.com\nVITE_TITLE=Hello\n"

func writeFile(t *testing.T, path, content string, perm os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, perm); err != nil { // not subject to umask
		t.Fatal(err)
	}
}

func TestResolvePath(t *testing.T) {
	dir := t.TempDir()
	if _, err := ResolvePath(dir, "", ""); err == nil || !strings.Contains(err.Error(), "local-deploy setup") {
		t.Fatalf("no env files: %v", err)
	}
	writeFile(t, filepath.Join(dir, ".env.deploy.example"), "", 0o644)
	writeFile(t, filepath.Join(dir, ".env.deploy"), "", 0o600) // v1 name: no longer picked up
	writeFile(t, filepath.Join(dir, ".env.deploy.production"), "", 0o600)

	got, err := ResolvePath(dir, "", "")
	if err != nil || got != filepath.Join(dir, ".env.deploy.production") {
		t.Fatalf("single env = %q, %v", got, err)
	}
	writeFile(t, filepath.Join(dir, ".env.deploy.staging"), "", 0o600)
	if _, err := ResolvePath(dir, "", ""); err == nil || !strings.Contains(err.Error(), "production, staging") {
		t.Fatalf("ambiguous: %v", err)
	}
	if envs, _ := Environments(dir); strings.Join(envs, ",") != "production,staging" {
		t.Fatalf("Environments = %v", envs)
	}

	tests := []struct{ env, explicit, want, wantErr string }{
		{env: "staging", want: filepath.Join(dir, ".env.deploy.staging")},
		{env: "missing-env", want: filepath.Join(dir, ".env.deploy.missing-env")}, // reported by Load
		{explicit: "ci/deploy.env", want: filepath.Join(dir, "ci/deploy.env")},
		{explicit: "/tmp/ci.env", want: "/tmp/ci.env"},
		{env: "../prod", wantErr: "invalid environment name"},
		{env: "example", wantErr: "invalid environment name"},
		{env: "prod", explicit: "x.env", wantErr: "not both"},
	}
	for _, tt := range tests {
		got, err := ResolvePath(dir, tt.env, tt.explicit)
		if tt.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("ResolvePath(%q, %q) error = %v, want %q", tt.env, tt.explicit, err, tt.wantErr)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Errorf("ResolvePath(%q, %q) = %q, %v; want %q", tt.env, tt.explicit, got, err, tt.want)
		}
	}
}

func TestLoad_OutsideGit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env.deploy.production")
	writeFile(t, path, minimalEnvFile, 0o600)

	f, err := Load(t.Context(), path, Options{LookupEnv: noEnv})
	if err != nil {
		t.Fatal(err)
	}
	if f.Config.App != "spa" || f.AppEnv["VITE_TITLE"] != "Hello" || len(f.Warnings) != 0 {
		t.Fatalf("Load = %+v", f)
	}

	if _, err := Load(t.Context(), filepath.Join(dir, ".env.deploy.missing"), Options{}); err == nil {
		t.Fatal("missing file loaded")
	}
	example := filepath.Join(dir, ".env.deploy.example")
	writeFile(t, example, minimalEnvFile, 0o644)
	if _, err := Load(t.Context(), example, Options{}); err == nil || !strings.Contains(err.Error(), "template with placeholders") {
		t.Fatalf("example file: %v", err)
	}
	writeFile(t, path, minimalEnvFile+"DEPLOY_HOSTNAME=x\n", 0o600)
	if _, err := Load(t.Context(), path, Options{LookupEnv: noEnv}); err == nil || !strings.HasPrefix(err.Error(), ".env.deploy.production: ") {
		t.Fatalf("errors should name the file: %v", err)
	}
}

func TestLoad_WarnsWhenCredentialsAreReadable(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env.deploy.production")
	writeFile(t, path, minimalEnvFile+"DEPLOY_SUDO_PASSWORD=hunter2\n", 0o644)
	f, err := Load(t.Context(), path, Options{LookupEnv: noEnv})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Warnings) != 1 || !strings.Contains(f.Warnings[0], "DEPLOY_SUDO_PASSWORD") || !strings.Contains(f.Warnings[0], "chmod 600") ||
		strings.Contains(f.Warnings[0], "hunter2") {
		t.Fatalf("Warnings = %q", f.Warnings)
	}

	// No credentials, or a private file: no warning.
	writeFile(t, path, minimalEnvFile, 0o644)
	if f, _ := Load(t.Context(), path, Options{LookupEnv: noEnv}); len(f.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %q", f.Warnings)
	}
	writeFile(t, path, minimalEnvFile+"DEPLOY_SUDO_PASSWORD=hunter2\n", 0o600)
	if f, _ := Load(t.Context(), path, Options{LookupEnv: noEnv}); len(f.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %q", f.Warnings)
	}
}

func TestLoad_RefusesCommittableFiles(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	path := filepath.Join(dir, ".env.deploy.production")
	writeFile(t, path, minimalEnvFile, 0o600)

	if _, err := Load(t.Context(), path, Options{LookupEnv: noEnv}); err == nil || !strings.Contains(err.Error(), "git does not ignore it") {
		t.Fatalf("un-ignored file: %v", err)
	}

	if _, err := EnsureGitignoreDeployRules(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(t.Context(), path, Options{LookupEnv: noEnv}); err != nil {
		t.Fatalf("ignored file: %v", err)
	}

	git("add", "-f", ".env.deploy.production")
	if _, err := Load(t.Context(), path, Options{LookupEnv: noEnv}); err == nil || !strings.Contains(err.Error(), "git rm --cached .env.deploy.production") {
		t.Fatalf("tracked file: %v", err)
	}

	// The check runs relative to the file, not the working directory.
	sub := filepath.Join(dir, "deploy")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(sub, ".env.deploy.staging")
	writeFile(t, nested, minimalEnvFile, 0o600)
	if _, err := Load(t.Context(), nested, Options{LookupEnv: noEnv}); err != nil {
		t.Fatalf("nested ignored file: %v", err)
	}
}

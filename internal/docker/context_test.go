package docker_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/geneowak/local-deploy/internal/docker"
)

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, data := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCheckContext(t *testing.T) {
	envFiles := map[string]string{".env.deploy.production": "x", ".env.deploy.example": "x", "Dockerfile": "FROM scratch"}
	tests := []struct {
		name     string
		files    map[string]string
		wantSent []string // nil means CheckContext passes
	}{
		{name: "no ignore file", wantSent: []string{".env.deploy.example", ".env.deploy.production"}},
		{name: "excluded", files: map[string]string{".dockerignore": ".env.deploy*\n"}},
		{name: "excluded by .env.*", files: map[string]string{".dockerignore": "# secrets\n.env.*\n"}},
		{name: "re-included by an exception", files: map[string]string{".dockerignore": ".env.deploy*\n!.env.deploy.production\n"},
			wantSent: []string{".env.deploy.production"}},
		{name: "other files only", files: map[string]string{".dockerignore": "node_modules\n.git\n"},
			wantSent: []string{".env.deploy.example", ".env.deploy.production"}},
		{name: "Dockerfile-specific ignore file wins", files: map[string]string{
			".dockerignore": ".env.deploy*\n", "Dockerfile.dockerignore": "node_modules\n",
		}, wantSent: []string{".env.deploy.example", ".env.deploy.production"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFiles(t, dir, envFiles)
			writeFiles(t, dir, tt.files)
			err := docker.CheckContext(dir, "Dockerfile", ".env.deploy*")
			if tt.wantSent == nil {
				if err != nil {
					t.Fatalf("CheckContext = %v", err)
				}
				return
			}
			if !errors.Is(err, docker.ErrSecretsInContext) {
				t.Fatalf("CheckContext = %v, want ErrSecretsInContext", err)
			}
			sent, err := docker.SentToBuild(dir, "Dockerfile", []string{".env.deploy.example", ".env.deploy.production"})
			if err != nil || !slices.Equal(sent, tt.wantSent) {
				t.Fatalf("SentToBuild = %v, %v; want %v", sent, err, tt.wantSent)
			}
		})
	}
}

func TestCheckContext_NoEnvFiles(t *testing.T) {
	if err := docker.CheckContext(t.TempDir(), "Dockerfile", ".env.deploy*"); err != nil {
		t.Fatalf("a context without env files failed: %v", err)
	}
}

func TestIgnoreFile_NestedDockerfile(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"docker/app.Dockerfile.dockerignore": ".env*\n"})
	if got := docker.IgnoreFile(dir, "docker/app.Dockerfile"); got != filepath.Join(dir, "docker", "app.Dockerfile.dockerignore") {
		t.Fatalf("IgnoreFile = %q", got)
	}
	if got := docker.IgnoreFile(dir, "Dockerfile"); got != "" {
		t.Fatalf("IgnoreFile without one = %q", got)
	}
}

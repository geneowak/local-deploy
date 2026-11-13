package setup_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/geneowak/local-deploy/internal/drivers"
	_ "github.com/geneowak/local-deploy/internal/drivers/go"
	_ "github.com/geneowak/local-deploy/internal/drivers/laravel"
	_ "github.com/geneowak/local-deploy/internal/drivers/spa"
	"github.com/geneowak/local-deploy/internal/setup"
	"github.com/geneowak/local-deploy/internal/ui"
)

func TestSetupRun_AllDriversIntoCleanDirAndExecutableBits(t *testing.T) {
	for _, drv := range drivers.All() {
		t.Run(drv.Name(), func(t *testing.T) {
			dir := t.TempDir()

			res, err := setup.Run(setup.Options{
				Driver:     drv,
				ProjectDir: dir,
				WithNginx:  true,
			})
			if err != nil {
				t.Fatalf("setup.Run(%s) failed: %v", drv.Name(), err)
			}
			if !res.GitignoreUpdated || len(res.WrittenFiles) == 0 {
				t.Fatalf("unexpected setup result: %+v", res)
			}

			// Verify .deploy/nginx templates were scaffolded via --with-nginx.
			for _, tmpl := range []string{"upstream.conf.tmpl", "site_http.conf.tmpl", "site_ssl.conf.tmpl"} {
				p := filepath.Join(dir, ".deploy", "nginx", tmpl)
				if _, err := os.Stat(p); err != nil {
					t.Fatalf("expected %s to exist: %v", p, err)
				}
			}

			// Verify Laravel start-container preserves executable 0755 permissions.
			if drv.Name() == "laravel" {
				info, err := os.Stat(filepath.Join(dir, "docker", "start-container"))
				if err != nil {
					t.Fatalf("stat start-container: %v", err)
				}
				if info.Mode().Perm() != 0o755 {
					t.Fatalf("start-container mode = %o, want 0755", info.Mode().Perm())
				}
			}

			dockerfileInfo, err := os.Stat(filepath.Join(dir, "Dockerfile"))
			if err != nil {
				t.Fatal(err)
			}
			if dockerfileInfo.Mode().Perm() != 0o644 {
				t.Fatalf("Dockerfile mode = %o, want 0644", dockerfileInfo.Mode().Perm())
			}
		})
	}
}

func TestSetupRun_ConflictHandlingAndForceConfirmation(t *testing.T) {
	drv, _ := drivers.Get("laravel")
	dir := t.TempDir()

	existingPath := filepath.Join(dir, "Dockerfile")
	if err := os.WriteFile(existingPath, []byte("CUSTOM_DOCKERFILE"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Without --force: fails immediately and leaves existing file & directory untouched.
	_, err := setup.Run(setup.Options{
		Driver:     drv,
		ProjectDir: dir,
		Force:      false,
	})
	if err == nil || !strings.Contains(err.Error(), "Dockerfile") {
		t.Fatalf("expected conflict error mentioning Dockerfile, got: %v", err)
	}
	gotBytes, _ := os.ReadFile(existingPath)
	if string(gotBytes) != "CUSTOM_DOCKERFILE" {
		t.Fatal("existing Dockerfile was modified despite Force=false")
	}
	if _, err := os.Stat(filepath.Join(dir, "docker-compose.deploy.yml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("partial files were written despite conflict abort")
	}

	// 2. With --force, user declines confirmation -> returns ErrAborted, file remains untouched.
	_, err = setup.Run(setup.Options{
		Driver:     drv,
		ProjectDir: dir,
		Force:      true,
		ConfirmOverwrite: func(conflicts []string) (bool, error) {
			if len(conflicts) != 1 || conflicts[0] != "Dockerfile" {
				t.Fatalf("unexpected conflicts list: %v", conflicts)
			}
			return false, nil
		},
	})
	if !errors.Is(err, ui.ErrAborted) {
		t.Fatalf("expected ui.ErrAborted, got: %v", err)
	}
	gotBytes, _ = os.ReadFile(existingPath)
	if string(gotBytes) != "CUSTOM_DOCKERFILE" {
		t.Fatal("existing Dockerfile was overwritten after declining confirmation")
	}

	// 3. With --force, user confirms -> overwrites cleanly and restores 0644 mode.
	res, err := setup.Run(setup.Options{
		Driver:     drv,
		ProjectDir: dir,
		Force:      true,
		ConfirmOverwrite: func(_ []string) (bool, error) {
			return true, nil
		},
	})
	if err != nil {
		t.Fatalf("expected confirmed overwrite to succeed, got: %v", err)
	}
	if len(res.WrittenFiles) == 0 {
		t.Fatal("expected files to be written")
	}
	gotBytes, _ = os.ReadFile(existingPath)
	if string(gotBytes) == "CUSTOM_DOCKERFILE" {
		t.Fatal("Dockerfile was not overwritten after user confirmation")
	}
	info, _ := os.Stat(existingPath)
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("overwritten Dockerfile mode = %o, want 0644", info.Mode().Perm())
	}
}

func TestSetupRun_ValidationErrors(t *testing.T) {
	if _, err := setup.Run(setup.Options{}); err == nil {
		t.Fatal("expected missing driver error")
	}
	drv, _ := drivers.Get("spa")
	if _, err := setup.Run(setup.Options{Driver: drv}); err == nil {
		t.Fatal("expected missing project dir error")
	}
}

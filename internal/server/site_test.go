package server

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/driver"
)

type sudoRecorder struct {
	HostClient
	sudo []string
}

func (r *sudoRecorder) RunSudo(_ context.Context, cmd string) (string, error) {
	r.sudo = append(r.sudo, cmd)
	return "", nil
}

func TestHostPaths_AddsSQLiteBindMounts(t *testing.T) {
	d := &driver.Driver{Paths: []driver.Path{{Rel: "data/storage", Kind: driver.Dir, Mode: 0o775}}}
	got := hostPaths(d, []string{"./data/db/app.sqlite", "./data/uploads", "/var/run/docker.sock", "./data/app.DB", "./other/x.sqlite"})
	want := []driver.Path{
		{Rel: "data/storage", Kind: driver.Dir, Mode: 0o775},
		{Rel: "data/db/app.sqlite", Kind: driver.File, Mode: 0o664},
		{Rel: "data/app.DB", Kind: driver.File, Mode: 0o664},
	}
	if len(got) != len(want) {
		t.Fatalf("hostPaths = %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("hostPaths[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
	if len(d.Paths) != 1 {
		t.Fatal("hostPaths modified the driver's Paths")
	}
}

func TestPreparePaths_NeverRecursive(t *testing.T) {
	rec := &sudoRecorder{}
	cfg := &config.Config{DeployPath: "/opt/deployments", SanitizedDomain: "example-com", ContainerUID: 1337, ContainerGID: 1000}
	paths := []driver.Path{
		{Rel: "data/storage/logs", Kind: driver.Dir, Mode: 0o775},
		{Rel: "data/db/app.sqlite", Kind: driver.File, Mode: 0o664},
	}
	if err := preparePaths(t.Context(), rec, cfg, paths); err != nil {
		t.Fatal(err)
	}
	script := strings.Join(rec.sudo, "\n")
	for _, want := range []string{
		"mkdir -p '/opt/deployments/example-com/data/storage/logs'",
		"chown -h 1337:1000 '/opt/deployments/example-com/data/storage/logs' && chmod 0775",
		"mkdir -p '/opt/deployments/example-com/data/db' && touch '/opt/deployments/example-com/data/db/app.sqlite'",
		"chmod 0664 '/opt/deployments/example-com/data/db/app.sqlite'",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script lacks %q:\n%s", want, script)
		}
	}
	if strings.Contains(script, "-R") {
		t.Fatalf("ownership must never be recursive (H-04):\n%s", script)
	}

	if err := preparePaths(t.Context(), rec, cfg, []driver.Path{{Rel: "data/../../etc", Mode: 0o755}}); err == nil {
		t.Fatal("an escaping path was accepted")
	}
	rec.sudo = nil
	if err := preparePaths(t.Context(), rec, cfg, nil); err != nil || rec.sudo != nil {
		t.Fatalf("no paths should run nothing: %v %v", err, rec.sudo)
	}
}

func TestTemplates_ProjectOverrides(t *testing.T) {
	base := fstest.MapFS{"upstream.conf.tmpl": {Data: []byte("base")}, "site_http.conf.tmpl": {Data: []byte("base")}}
	d := &driver.Driver{Templates: base}
	cfg := &config.Config{NginxTemplateDir: ".deploy/nginx"}

	project := t.TempDir()
	if got := Templates(d, cfg, project); got == nil {
		t.Fatal("nil templates")
	} else if data, _ := fs.ReadFile(got, "site_http.conf.tmpl"); string(data) != "base" {
		t.Fatalf("without overrides: %q", data)
	}
	dir := filepath.Join(project, ".deploy", "nginx")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "site_http.conf.tmpl"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := Templates(d, cfg, project)
	if data, _ := fs.ReadFile(got, "site_http.conf.tmpl"); string(data) != "mine" {
		t.Fatalf("override not applied: %q", data)
	}
	if data, _ := fs.ReadFile(got, "upstream.conf.tmpl"); string(data) != "base" {
		t.Fatalf("fallback broken: %q", data)
	}
	if Templates(d, cfg, "") == nil {
		t.Fatal("empty project dir must return driver templates")
	}
}

func TestEvaluateRollback(t *testing.T) {
	forbidden := &driver.Driver{Name: "laravel", Rollback: driver.RollbackPolicy{Mode: driver.RollbackForbidden, Reason: "migrations"}}
	guarded := &driver.Driver{Name: "go", Rollback: driver.RollbackPolicy{Mode: driver.RollbackGuarded, Reason: "migrations"}}
	allowed := &driver.Driver{Name: "spa"}

	tests := []struct {
		name            string
		d               *driver.Driver
		disabled, force bool
		wantErr         string
		want            RollbackDecision
	}{
		{"forbidden even with force", forbidden, false, true, "not available for laravel", RollbackDecision{}},
		{"guarded by default", guarded, true, true, "DEPLOY_DISABLE_ROLLBACK=false", RollbackDecision{}},
		{"guarded needs force", guarded, false, false, "needs --force", RollbackDecision{}},
		{"guarded allowed", guarded, false, true, "", RollbackDecision{ConfirmMigration: true}},
		{"allowed asks", allowed, false, false, "", RollbackDecision{ConfirmStandard: true}},
		{"allowed forced", allowed, false, true, "", RollbackDecision{}},
		{"allowed but disabled", allowed, true, true, "DEPLOY_DISABLE_ROLLBACK=true", RollbackDecision{}},
		{"unknown mode", &driver.Driver{Rollback: driver.RollbackPolicy{Mode: 9}}, false, false, "unknown rollback mode", RollbackDecision{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := EvaluateRollback(tt.d, tt.disabled, tt.force)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			got.MigrationWarning = ""
			if err != nil || got != tt.want {
				t.Fatalf("EvaluateRollback = %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}

func TestConfigDefaults(t *testing.T) {
	d := &driver.Driver{Defaults: driver.Defaults{ContainerPort: 9000, ContainerUID: 1, ContainerGID: 2, HealthPath: "/h", ClientMaxBodySize: "1m"}}
	if got := ConfigDefaults(d); got.ContainerPort != 9000 || got.ContainerUID != 1 || got.HealthPath != "/h" || got.DisableRollback {
		t.Fatalf("allowed: %+v", got)
	}
	d.Rollback.Mode = driver.RollbackGuarded
	if !ConfigDefaults(d).DisableRollback {
		t.Fatal("guarded drivers must disable rollback by default")
	}
}

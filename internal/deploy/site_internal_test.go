package deploy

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

// privRecorder records Privileged; any other Host method panics.
type privRecorder struct {
	Host
	calls []string
}

func (r *privRecorder) Privileged(_ context.Context, action string, args []string, _ []byte) (string, error) {
	r.calls = append(r.calls, action+" "+strings.Join(args, " "))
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
	rec := &privRecorder{}
	cfg := &config.Config{DeployPath: "/opt/deployments", SanitizedDomain: "example_com", ContainerUID: 1337, ContainerGID: 1000}
	paths := []driver.Path{
		{Rel: "data/storage/logs", Kind: driver.Dir, Mode: 0o775},
		{Rel: "data/db/app.sqlite", Kind: driver.File, Mode: 0o664},
	}
	if err := preparePaths(t.Context(), rec, cfg, paths); err != nil {
		t.Fatal(err)
	}
	// The helper's prepare-path walks each path, refuses symlinks and chowns only the
	// path itself (H-04; see internal/helper).
	want := []string{
		"prepare-path /opt/deployments example_com data/storage/logs dir 1337 1000 0775",
		"prepare-path /opt/deployments example_com data/db/app.sqlite file 1337 1000 0664",
	}
	if strings.Join(rec.calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("helper calls:\n%s", strings.Join(rec.calls, "\n"))
	}

	if err := preparePaths(t.Context(), rec, cfg, []driver.Path{{Rel: "data/../../etc", Mode: 0o755}}); err == nil {
		t.Fatal("an escaping path was accepted")
	}
	rec.calls = nil
	if err := preparePaths(t.Context(), rec, cfg, nil); err != nil || rec.calls != nil {
		t.Fatalf("no paths should run nothing: %v %v", err, rec.calls)
	}
}

func TestNewSite_TemplateOverrides(t *testing.T) {
	base := fstest.MapFS{"upstream.conf.tmpl": {Data: []byte("base")}, "site_http.conf.tmpl": {Data: []byte("base")}}
	d := &driver.Driver{Templates: base}
	cfg := &config.Config{NginxTemplateDir: ".deploy/nginx"}
	read := func(fsys fs.FS, name string) string {
		data, _ := fs.ReadFile(fsys, name)
		return string(data)
	}

	project := t.TempDir()
	if got := NewSite(d, cfg, nil, project).Templates; read(got, "site_http.conf.tmpl") != "base" {
		t.Fatal("templates changed without overrides")
	}
	dir := filepath.Join(project, ".deploy", "nginx")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "site_http.conf.tmpl"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := NewSite(d, cfg, nil, project).Templates
	if read(got, "site_http.conf.tmpl") != "mine" || read(got, "upstream.conf.tmpl") != "base" {
		t.Fatalf("overlay: site=%q upstream=%q", read(got, "site_http.conf.tmpl"), read(got, "upstream.conf.tmpl"))
	}
	if NewSite(d, cfg, nil, "").Templates == nil {
		t.Fatal("no project dir must keep the driver's templates")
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

func TestComposeCmd(t *testing.T) {
	tests := []struct {
		cmd  composeCmd
		args []string
		want string
	}{
		{siteCompose("/opt/d/x", ""), []string{"up", "-d"},
			"cd '/opt/d/x' && APP_IMAGE=unused docker compose --env-file shared/.env up -d"},
		{siteCompose("/opt/d/x", "x-app:1", "blue"), []string{"exec", "-T", "app-blue", "sh", "-c", "echo 'hi' && rm -rf $HOME"},
			`cd '/opt/d/x' && APP_IMAGE=x-app:1 docker compose --env-file shared/.env --profile blue exec -T app-blue sh -c 'echo '\''hi'\'' && rm -rf $HOME'`},
		{siteCompose("/opt/it's", "a b", allProfiles...), []string{"ps"},
			`cd '/opt/it'\''s' && APP_IMAGE='a b' docker compose --env-file shared/.env --profile blue --profile green --profile sidecars ps`},
	}
	for _, tt := range tests {
		if got := tt.cmd.String(tt.args...); got != tt.want {
			t.Errorf("got  %s\nwant %s", got, tt.want)
		}
	}
}

package deploy_test

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/geneowak/local-deploy/internal/deploy"
	"github.com/geneowak/local-deploy/internal/proxy"
	"github.com/geneowak/local-deploy/internal/ui"
)

// liveSite is a site with blue (v1) live, its live files on the host and nginx serving it.
func liveSite(t *testing.T, app string, e *env) deploy.Site {
	t.Helper()
	s := scaffoldSite(t, app)
	mustSaveState(t, e.host, s, activeState(s))
	dir := s.Config.AppDeployDir()
	e.host.files[dir+"/shared/.env"] = "LIVE=1\n"
	e.host.files[dir+"/docker-compose.yml"] = "# live compose file\n"
	e.proxy.siteExists, e.proxy.active = true, true
	return s
}

// unchanged checks that a failed deploy left the live release as it was (H-03).
func unchanged(t *testing.T, e *env, s deploy.Site, stateBefore string) {
	t.Helper()
	dir := s.Config.AppDeployDir()
	if got := e.host.file(dir + "/state.json"); got != stateBefore {
		t.Errorf("state.json changed:\n%s", got)
	}
	if e.host.file(dir+"/shared/.env") != "LIVE=1\n" || e.host.file(dir+"/docker-compose.yml") != "# live compose file\n" {
		t.Error("the live env or compose file changed")
	}
	for _, f := range []string{"/shared/.env.next", "/docker-compose.yml.next", "/docker-compose.release.yml"} {
		if _, ok := e.host.files[dir+f]; ok {
			t.Errorf("staged file %s was left behind", f)
		}
	}
	if !strings.Contains(e.host.allCmds(), "rm -sf app-green") {
		t.Error("the new slot was not removed")
	}
	if e.host.locks != 0 {
		t.Error("the lock was kept")
	}
}

func TestDeploy_ReleaseCommandFails(t *testing.T) {
	e := newEnv()
	s := liveSite(t, "laravel", e)
	e.host.serveHealth(t, http.StatusOK)
	before := e.host.file(s.Config.AppDeployDir() + "/state.json")
	e.host.failOn = "run --rm --no-deps"

	_, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true})
	if !errors.Is(err, deploy.ErrRelease) || !strings.Contains(err.Error(), "release command failed") || !strings.Contains(ui.Hint(err), "DEPLOY_RELEASE_CMD") {
		t.Fatalf("Deploy = %v (hint %q)", err, ui.Hint(err))
	}
	unchanged(t, e, s, before)
	if strings.Contains(e.host.allCmds(), "--force-recreate app-green") || len(e.proxy.switched)+len(e.proxy.applied) != 0 {
		t.Fatal("the new slot started or traffic moved after the release command failed")
	}
}

func TestDeploy_ReleaseCommandNone(t *testing.T) {
	e := newEnv()
	s := liveSite(t, "laravel", e)
	e.host.serveHealth(t, http.StatusOK)
	s.Config.ReleaseCmd = ""
	if _, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(e.host.allCmds(), "run --rm") {
		t.Fatal("a release command ran although none is set")
	}
}

// H-10: a crashed slot fails the deploy at once, not after the health timeout.
func TestDeploy_CrashedSlotFailsFast(t *testing.T) {
	for name, tc := range map[string]struct{ inspect, want string }{
		"exited":     {"exited 3 0", "app-green stopped with exit code 3"},
		"crash loop": {"restarting 1 3", "app-green keeps crashing: 3 restarts"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv()
			s := liveSite(t, "spa", e)
			before := e.host.file(s.Config.AppDeployDir() + "/state.json")
			e.host.serveHealth(t, http.StatusBadGateway)
			e.host.inspectOut = tc.inspect + "\n"
			s.Config.HealthTimeout = time.Minute

			start := time.Now()
			_, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true})
			if !errors.Is(err, deploy.ErrRelease) || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "HTTP 502") {
				t.Fatalf("Deploy = %v, want %q", err, tc.want)
			}
			if d := time.Since(start); d > 10*time.Second {
				t.Fatalf("a crashed slot took %s to fail", d)
			}
			unchanged(t, e, s, before)
		})
	}
}

// A slot that restarted while it waited for a database is still given its chance.
func TestDeploy_FewRestartsAreTolerated(t *testing.T) {
	e := newEnv()
	s := liveSite(t, "spa", e)
	e.host.serveHealth(t, http.StatusOK)
	e.host.inspectOut = "running 0 2\n"
	if _, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
}

func TestDeploy_CutoverFails(t *testing.T) {
	e := newEnv()
	s := liveSite(t, "spa", e)
	e.host.serveHealth(t, http.StatusOK)
	before := e.host.file(s.Config.AppDeployDir() + "/state.json")
	e.proxy.siteExists = false // forces ApplySite
	e.proxy.failApply = true
	if _, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true}); !errors.Is(err, deploy.ErrRelease) || !strings.Contains(err.Error(), "nginx -t") {
		t.Fatalf("Deploy = %v", err)
	}
	unchanged(t, e, s, before)
}

// A failed commit happens after traffic moved: traffic moves back before the slot goes.
func TestDeploy_CommitFailsMovesTrafficBack(t *testing.T) {
	e := newEnv()
	s := liveSite(t, "spa", e)
	e.host.serveHealth(t, http.StatusOK)
	before := e.host.file(s.Config.AppDeployDir() + "/state.json")
	e.host.failWrite = "/state.json"
	if _, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true}); err == nil || !strings.Contains(err.Error(), "state.json") {
		t.Fatalf("Deploy = %v", err)
	}
	e.host.failWrite = ""
	unchanged(t, e, s, before)
	// Traffic went to green (a whole site or an upstream switch), then back to blue.
	moves := append(append([]proxy.Site{}, e.proxy.applied...), e.proxy.switched...)
	if len(moves) != 2 || moves[0].Port != 8081 || moves[1].Port != 8080 {
		t.Fatalf("traffic moves %+v, want to green and back to blue", moves)
	}
}

// L-08: after the commit, failures leave the release live and say how to retry.
func TestDeploy_FollowUpFailures(t *testing.T) {
	e := newEnv()
	s := liveSite(t, "laravel", e)
	if err := os.WriteFile(filepath.Join(s.Project, "docker-compose.deploy.yml"), []byte(laravelWithSidecar), 0o644); err != nil {
		t.Fatal(err)
	}
	e.host.serveHealth(t, http.StatusOK)
	e.host.failOn = "--profile sidecars up -d"

	_, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true})
	if !errors.Is(err, deploy.ErrFollowUp) || !strings.Contains(err.Error(), "is live on green") {
		t.Fatalf("Deploy = %v, want ErrFollowUp", err)
	}
	if hint := ui.Hint(err); !strings.Contains(hint, "updating sidecars: ssh -p 22 deploy@203.0.113.10 ") || !strings.Contains(hint, "--profile sidecars up -d") {
		t.Fatalf("hint %q", hint)
	}
	if st := mustLoadState(t, e.host, s); st.ActiveSlot != deploy.Green || st.Status != deploy.StatusActive {
		t.Fatalf("state %+v, want green live", st)
	}
	if e.host.file(s.Config.AppDeployDir()+"/shared/.env") == "LIVE=1\n" {
		t.Fatal("the staged env was not promoted")
	}
}

func TestDeploy_PromoteFailureHoldsSidecars(t *testing.T) {
	e := newEnv()
	s := liveSite(t, "laravel", e)
	if err := os.WriteFile(filepath.Join(s.Project, "docker-compose.deploy.yml"), []byte(laravelWithSidecar), 0o644); err != nil {
		t.Fatal(err)
	}
	e.host.serveHealth(t, http.StatusOK)
	e.host.failOn = "mv -f shared/.env.next"

	_, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true})
	if !errors.Is(err, deploy.ErrFollowUp) || !strings.Contains(ui.Hint(err), "promoting shared/.env") || !strings.Contains(ui.Hint(err), "after promoting") {
		t.Fatalf("Deploy = %v (hint %q)", err, ui.Hint(err))
	}
	if strings.Contains(e.host.allCmds(), "--profile sidecars up -d") {
		t.Fatal("sidecars started with the previous files")
	}
}

func TestDeploy_BackingServices(t *testing.T) {
	for name, tc := range map[string]struct {
		recreate bool
		want     string
	}{
		"kept running":       {false, "up -d --no-recreate redis"},
		"--recreate-backing": {true, "--env-file shared/.env.next up -d redis"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv()
			s := liveSite(t, "laravel", e)
			if err := os.WriteFile(filepath.Join(s.Project, "docker-compose.deploy.yml"), []byte(laravelWithSidecar), 0o644); err != nil {
				t.Fatal(err)
			}
			e.host.serveHealth(t, http.StatusOK)
			if _, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true, RecreateBacking: tc.recreate}); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(e.host.allCmds(), tc.want) {
				t.Fatalf("no %q in:\n%s", tc.want, e.host.allCmds())
			}
		})
	}
}

// CI-04: required keys may live only in the server's shared/.env, so CI needs no app secrets.
func TestDeploy_RequiredKeysFromTheServer(t *testing.T) {
	e := newEnv()
	s := liveSite(t, "laravel", e)
	e.host.serveHealth(t, http.StatusOK)
	delete(s.AppEnv, "APP_KEY")

	// Missing everywhere: refused before anything is built.
	_, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true})
	if !errors.Is(err, deploy.ErrPreflight) || !strings.Contains(err.Error(), "APP_KEY") || !strings.Contains(err.Error(), "shared/.env") {
		t.Fatalf("Deploy without APP_KEY = %v", err)
	}
	if len(e.docker.builds) != 0 {
		t.Fatal("a deploy missing a required key built an image")
	}
	if err := deploy.Check(t.Context(), e.deps(""), s, deploy.CheckOptions{}); !errors.Is(err, deploy.ErrPreflight) || !strings.Contains(err.Error(), "APP_KEY") {
		t.Fatalf("Check without APP_KEY = %v", err)
	}

	// Kept on the server: accepted, and kept.
	dir := s.Config.AppDeployDir()
	e.host.files[dir+"/shared/.env"] = "APP_KEY=base64:server_only=\n"
	if err := deploy.Check(t.Context(), e.deps(""), s, deploy.CheckOptions{}); err != nil {
		t.Fatalf("Check with APP_KEY on the server: %v", err)
	}
	if _, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true}); err != nil {
		t.Fatalf("Deploy with APP_KEY on the server: %v", err)
	}
	if !strings.Contains(e.host.file(dir+"/shared/.env"), "APP_KEY=base64:server_only=") {
		t.Fatalf("shared/.env lost the server's APP_KEY:\n%s", e.host.file(dir+"/shared/.env"))
	}
}

// M-06: DEPLOY_ENV_UNSET deletes keys from the server's shared/.env, printing names only.
func TestDeploy_EnvUnset(t *testing.T) {
	e := newEnv()
	s := liveSite(t, "spa", e)
	e.host.serveHealth(t, http.StatusOK)
	dir := s.Config.AppDeployDir()
	e.host.files[dir+"/shared/.env"] = "OLD_TOKEN=s3cr3t-value\nKEEP=1\n"
	s.Config.EnvUnset = []string{"OLD_TOKEN"}
	if _, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	if env := e.host.file(dir + "/shared/.env"); strings.Contains(env, "OLD_TOKEN") || !strings.Contains(env, "KEEP=1") {
		t.Fatalf("shared/.env:\n%s", env)
	}
	out := e.out.String()
	if !strings.Contains(out, "Removed (DEPLOY_ENV_UNSET): OLD_TOKEN") || strings.Contains(out, "s3cr3t-value") {
		t.Fatalf("output:\n%s", out)
	}
}

package deploy_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/geneowak/local-deploy/internal/deploy"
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
	e.proxy.siteExists, e.proxy.active, e.proxy.live = true, true, 8080
	return s
}

// unchanged checks that a failed deploy left the live release as it was.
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
	if e.proxy.live != 8080 {
		t.Errorf("nginx sends traffic to port %d, want the live slot's 8080", e.proxy.live)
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

// A crashed slot fails the deploy at once, not after the health timeout.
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
	if len(e.proxy.applied) != 1 || e.proxy.applied[0].Port != 8081 {
		t.Fatalf("applied %+v, want green before the failed commit", e.proxy.applied)
	}
}

// The connection can drop after traffic moved, so a failed cutover does not mean that
// nginx still serves the old slot.
func TestDeploy_LostReplyDuringCutoverMovesTrafficBack(t *testing.T) {
	e := newEnv()
	s := liveSite(t, "spa", e)
	e.host.serveHealth(t, http.StatusOK)
	before := e.host.file(s.Config.AppDeployDir() + "/state.json")
	e.proxy.lostReply = true
	if _, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true}); !errors.Is(err, deploy.ErrRelease) {
		t.Fatalf("Deploy = %v, want ErrRelease", err)
	}
	unchanged(t, e, s, before)
}

// A slot that nginx may be serving is never removed.
func TestDeploy_KeepsSlotWhenTrafficCannotMoveBack(t *testing.T) {
	e := newEnv()
	s := liveSite(t, "spa", e)
	e.host.serveHealth(t, http.StatusOK)
	e.proxy.lostReply, e.proxy.failSwitch = true, true
	if _, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true}); !errors.Is(err, deploy.ErrRelease) {
		t.Fatalf("Deploy = %v, want ErrRelease", err)
	}
	if e.proxy.live != 8081 || strings.Contains(e.host.allCmds(), "rm -sf app-green") {
		t.Fatalf("traffic is on port %d, and app-green was removed", e.proxy.live)
	}
	if !strings.Contains(e.out.String(), "app-green is left running") {
		t.Fatalf("the output does not say so:\n%s", e.out)
	}
}

// Saving state.json can succeed although the reply is lost: the release is then live.
func TestDeploy_LostReplyDuringCommitIsLive(t *testing.T) {
	e := newEnv()
	s := liveSite(t, "spa", e)
	e.host.serveHealth(t, http.StatusOK)
	e.host.lostReply = "/state.json"
	if _, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	if st := mustLoadState(t, e.host, s); st.ActiveSlot != deploy.Green || e.proxy.live != 8081 {
		t.Fatalf("state says %s, traffic is on port %d", st.ActiveSlot, e.proxy.live)
	}
}

// A deploy killed between moving traffic and the commit leaves nginx on the slot that
// state.json calls idle. The next deploy must not replace that slot while it is live.
func TestDeploy_RepairsAnInterruptedCutover(t *testing.T) {
	e := newEnv()
	s := liveSite(t, "spa", e)
	e.proxy.live = 8081
	e.host.serveHealth(t, http.StatusBadGateway) // the recorded slot does not answer
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, err := deploy.Deploy(ctx, e.deps(""), s, deploy.DeployOptions{Force: true}); !errors.Is(err, deploy.ErrPreflight) || !strings.Contains(ui.Hint(err), "start app-blue") {
		t.Fatalf("Deploy = %v (hint %q), want ErrPreflight", err, ui.Hint(err))
	}
	if e.proxy.live != 8081 || len(e.docker.builds) != 0 {
		t.Fatalf("traffic is on port %d after %d build(s); nothing should have changed", e.proxy.live, len(e.docker.builds))
	}

	e.host.serveHealth(t, http.StatusOK)
	if _, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	if len(e.proxy.switched) != 1 || e.proxy.switched[0].Port != 8080 || e.proxy.live != 8081 {
		t.Fatalf("switched %+v, traffic on port %d; want back to blue, then the release on green", e.proxy.switched, e.proxy.live)
	}
}

// Every deploy writes the nginx site, so changed settings take effect.
func TestDeploy_AppliesChangedNginxSettings(t *testing.T) {
	e := newEnv()
	s := liveSite(t, "spa", e)
	st := activeState(s)
	st.SSLEnabled = true
	mustSaveState(t, e.host, s, st)
	e.host.serveHealth(t, http.StatusOK)
	s.Config.ClientMaxBodySize = "200m"
	s.Config.DomainAliases = []string{"www.example.com"}
	if _, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	// TLS stays on although the fake has no certificate: nginx decides, not a fallback to HTTP.
	if a := e.proxy.applied; len(a) != 1 || a[0].ClientMaxBodySize != "200m" || !a[0].TLS {
		t.Fatalf("applied %+v", a)
	}
	if !strings.Contains(e.out.String(), "run `local-deploy ssl`") {
		t.Fatalf("no hint to renew the certificate for the new alias:\n%s", e.out)
	}
}

// A sidecar that left the compose file would otherwise run the old release forever.
func TestDeploy_RemovesDroppedSidecars(t *testing.T) {
	e := newEnv()
	s := liveSite(t, "laravel", e)
	if err := os.WriteFile(filepath.Join(s.Project, "docker-compose.deploy.yml"), []byte(laravelWithSidecar), 0o644); err != nil {
		t.Fatal(err)
	}
	st := activeState(s)
	st.Sidecars = []string{"queue", "reports"}
	mustSaveState(t, e.host, s, st)
	e.host.serveHealth(t, http.StatusOK)
	if _, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	cmds := e.host.allCmds()
	if !strings.Contains(cmds, "com.docker.compose.service=reports)") || strings.Contains(cmds, "com.docker.compose.service=queue") {
		t.Fatalf("want only `reports` removed:\n%s", cmds)
	}
	if st := mustLoadState(t, e.host, s); !slices.Equal(st.Sidecars, []string{"queue"}) {
		t.Fatalf("sidecars in state: %q", st.Sidecars)
	}
}

func TestDeploy_FileTransferReconnects(t *testing.T) {
	for name, meddle := range map[string]bool{"resumes": false, "stops if the site changed": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { // retries wait
				e := newEnv()
				s := liveSite(t, "spa", e)
				s.Config.TransferMode = "file"
				s.Config.ReleaseCmd = "stop here"
				e.host.failOn = "stop here" // no health checks: the bubble has no network
				e.host.dropUpload = true
				if meddle {
					e.host.onReconnect = func() {
						name := s.Config.AppDeployDir() + "/state.json"
						e.host.files[name] = regexp.MustCompile(`"updated_at": "[^"]*"`).ReplaceAllString(e.host.files[name], `"updated_at": "2001-01-01T00:00:00Z"`)
					}
				}
				_, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true})
				want, loaded := "release command failed", 1
				if meddle {
					want, loaded = "another operation changed the site", 0
				}
				if err == nil || !strings.Contains(err.Error(), want) || e.host.loaded != loaded {
					t.Fatalf("Deploy = %v with %d image(s) loaded, want %q", err, e.host.loaded, want)
				}
				if e.host.reconnected == 0 || e.host.locks != 0 {
					t.Fatalf("%d reconnects, %d lock(s) still held", e.host.reconnected, e.host.locks)
				}
			})
		})
	}
}

// After the commit, failures leave the release live and say how to retry.
func TestDeploy_FollowUpFailures(t *testing.T) {
	e := newEnv()
	s := liveSite(t, "laravel", e)
	compose := laravelWithSidecar + "  scheduler:\n    image: ${APP_IMAGE}\n    command: php artisan schedule:work\n"
	if err := os.WriteFile(filepath.Join(s.Project, "docker-compose.deploy.yml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}
	e.host.serveHealth(t, http.StatusOK)
	e.host.failOn = "--profile sidecars up -d --no-deps queue"

	_, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true})
	if !errors.Is(err, deploy.ErrFollowUp) || !strings.Contains(err.Error(), "is live on green") {
		t.Fatalf("Deploy = %v, want ErrFollowUp", err)
	}
	if hint := ui.Hint(err); !strings.Contains(hint, "updating queue: ssh -p 22 deploy@203.0.113.10 ") || !strings.Contains(hint, "--profile sidecars up -d") {
		t.Fatalf("hint %q", hint)
	}
	if !strings.Contains(e.host.allCmds(), "--profile sidecars up -d --no-deps scheduler") {
		t.Fatal("the failed queue kept the scheduler from moving to the new release")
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
		"kept running":       {false, "--quiet-pull --no-recreate redis"},
		"--recreate-backing": {true, "--env-file shared/.env.next up -d --wait --wait-timeout 120 --quiet-pull redis"},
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

// Required keys may live only in the server's shared/.env, so CI needs no app secrets.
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

// DEPLOY_ENV_UNSET deletes keys from the server's shared/.env, printing names only.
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

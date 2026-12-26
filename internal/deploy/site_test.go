package deploy_test

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/geneowak/local-deploy/internal/deploy"
	"github.com/geneowak/local-deploy/internal/ui"
)

// Deploy needs init, and says so before building anything.
func TestDeploy_RequiresInit(t *testing.T) {
	s := scaffoldSite(t, "spa")
	e := newEnv()
	_, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true})
	if !errors.Is(err, deploy.ErrPreflight) || !strings.Contains(err.Error(), "not set up") || !strings.Contains(ui.Hint(err), "init") {
		t.Fatalf("Deploy before init = %v (hint %q)", err, ui.Hint(err))
	}
	if len(e.docker.builds) != 0 {
		t.Fatal("deploy built an image for a site that is not set up")
	}
}

// Commands refuse a site set up for another driver; init switches it after asking.
func TestAppTypeMismatch(t *testing.T) {
	s := scaffoldSite(t, "spa")
	e := newEnv()
	st := activeState(s)
	st.AppType = "laravel"
	mustSaveState(t, e.host, s, st)

	_, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true})
	if err == nil || !strings.Contains(err.Error(), "set up as a laravel app") || !strings.Contains(ui.Hint(err), "init") {
		t.Fatalf("Deploy = %v (hint %q)", err, ui.Hint(err))
	}
	if _, err := deploy.Status(t.Context(), e.deps(""), s); err == nil {
		t.Fatal("Status accepted a site of another driver")
	}

	// init asks before switching; without a terminal it refuses.
	if err := deploy.Init(t.Context(), e.deps(""), s, deploy.InitOptions{}); !errors.Is(err, ui.ErrNotInteractive) {
		t.Fatalf("Init without confirmation = %v", err)
	}
	// The site-wide confirmation comes first; then the switch is confirmed too.
	if err := deploy.Init(t.Context(), e.deps("y\ny\n"), s, deploy.InitOptions{}); err != nil {
		t.Fatalf("confirmed Init: %v", err)
	}
	got := mustLoadState(t, e.host, s)
	if got.AppType != "spa" || got.ActiveImage != st.ActiveImage || got.DeployUser != s.Config.User {
		t.Fatalf("state after the switch: %+v", got)
	}
}

// A site directory holding another domain's state is never touched.
func TestForeignStateIsRefused(t *testing.T) {
	s := scaffoldSite(t, "spa")
	e := newEnv()
	st := activeState(s)
	st.Domain = "other.example.com"
	st.Status = deploy.StatusDestroyed
	mustSaveState(t, e.host, s, st)

	for name, run := range map[string]func() error{
		"init": func() error { return deploy.Init(t.Context(), e.deps(""), s, deploy.InitOptions{Force: true}) },
		"deploy": func() error {
			_, err := deploy.Deploy(t.Context(), e.deps(""), s, deploy.DeployOptions{Force: true})
			return err
		},
		"destroy": func() error { return deploy.Destroy(t.Context(), e.deps(""), s, deploy.DestroyOptions{Force: true}) },
		"cleanup": func() error { return deploy.Cleanup(t.Context(), e.deps(""), s, deploy.CleanupOptions{Force: true}) },
	} {
		if err := run(); err == nil || !strings.Contains(err.Error(), "belongs to other.example.com") {
			t.Errorf("%s = %v, want a refusal", name, err)
		}
	}
	for _, cmd := range e.host.sudoCmds {
		if strings.Contains(cmd, "rm -rf "+quoteWord(s.Config.AppDeployDir())) {
			t.Fatalf("cleanup deleted another site's directory: %s", cmd)
		}
	}
}

func quoteWord(s string) string { return "'" + s + "'" }

func TestInit_KeepsLivePorts(t *testing.T) {
	s := scaffoldSite(t, "spa")
	e := newEnv()
	live := activeState(s)
	live.Release = &deploy.Release{Origin: deploy.Origin{Commit: "1a2b3c4d"}}
	mustSaveState(t, e.host, s, live)
	s.Config.BluePort, s.Config.GreenPort = 9000, 9001
	err := deploy.Init(t.Context(), e.deps(""), s, deploy.InitOptions{Force: true})
	if err == nil || !strings.Contains(err.Error(), "cannot change") {
		t.Fatalf("Init changing a live site's ports = %v", err)
	}
	s.Config.BluePort, s.Config.GreenPort = 0, 0
	e.host.serveHealth(t, http.StatusOK)
	if err := deploy.Init(t.Context(), e.deps(""), s, deploy.InitOptions{Force: true}); err != nil {
		t.Fatalf("re-running Init: %v", err)
	}
	if st := mustLoadState(t, e.host, s); st.Status != deploy.StatusActive || st.ActiveSlot != deploy.Blue || st.Release == nil || st.Release.Commit != "1a2b3c4d" {
		t.Fatalf("re-running init lost the live release: %+v", st)
	}
	// The host's DEPLOY_PATH belongs to the local-deploy group, set up before the reconnect.
	if !strings.Contains(strings.Join(e.host.sudoCmds, "\n"), "chown root:local-deploy '/opt/deployments' && chmod 2775") {
		t.Fatalf("init did not prepare DEPLOY_PATH:\n%s", strings.Join(e.host.sudoCmds, "\n"))
	}
}

// Behind port forwarding sshd listens on another port than DEPLOY_PORT. The firewall must
// allow both, or init locks everybody out.
func TestInit_FirewallKeepsSSHOpen(t *testing.T) {
	for _, tc := range []struct{ sshdPort, want string }{
		{"22", "ufw allow 22/tcp && ufw allow 80/tcp"},
		{"2222", "ufw allow 22/tcp && ufw allow 2222/tcp && ufw allow 80/tcp"},
		{"", "ufw allow 22/tcp && ufw allow 80/tcp"},
	} {
		s := scaffoldSite(t, "spa")
		s.Config.UFW = true
		e := newEnv()
		e.host.sshdPort = tc.sshdPort
		if err := deploy.Init(t.Context(), e.deps(""), s, deploy.InitOptions{Force: true}); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(e.host.sudoCmds, "\n"); !strings.Contains(got, tc.want) {
			t.Errorf("sshd on port %q: no %q in:\n%s", tc.sshdPort, tc.want, got)
		}
	}
}

func TestCheck_BeforeInit(t *testing.T) {
	s := scaffoldSite(t, "spa")
	e := newEnv()
	e.proxy.active = true
	if err := deploy.Check(t.Context(), e.deps(""), s, deploy.CheckOptions{}); err != nil {
		t.Fatalf("Check before init: %v", err)
	}
	if !strings.Contains(e.out.String(), "init` would use ports 8080/8081") {
		t.Fatalf("check output:\n%s", e.out.String())
	}
}

func TestInit_InstallsHelper(t *testing.T) {
	for name, tc := range map[string]struct {
		opts      deploy.InitOptions
		privilege string
		helper    bool
	}{
		"default":          {deploy.InitOptions{Force: true}, "auto", true},
		"--no-helper":      {deploy.InitOptions{Force: true, NoHelper: true}, "auto", false},
		"privilege sudo":   {deploy.InitOptions{Force: true}, "sudo", false},
		"privilege helper": {deploy.InitOptions{Force: true}, "helper", true},
	} {
		t.Run(name, func(t *testing.T) {
			s := scaffoldSite(t, "laravel")
			s.Config.Privilege = tc.privilege
			e := newEnv()
			if err := deploy.Init(t.Context(), e.deps(""), s, tc.opts); err != nil {
				t.Fatal(err)
			}
			sudo := strings.Join(e.host.sudoCmds, "\n")
			installed := strings.Contains(sudo, "'deploy ALL=(root) NOPASSWD: /usr/local/libexec/local-deploy/helper'")
			if installed != tc.helper {
				t.Fatalf("helper installed = %v, want %v", installed, tc.helper)
			}
			if tc.helper && (!strings.Contains(sudo, `visudo -cf "$r"`) || !strings.Contains(sudo, "/etc/sudoers.d/local-deploy-deploy")) {
				t.Fatalf("the sudoers rule is not checked with visudo:\n%s", sudo)
			}
			// The helper's list of deploy paths is kept in every mode.
			if !strings.Contains(sudo, "grep -qxF -- '/opt/deployments' /etc/local-deploy/deploy-paths || printf '%s\\n' '/opt/deployments' >> /etc/local-deploy/deploy-paths") {
				t.Fatalf("DEPLOY_PATH not registered:\n%s", sudo)
			}
			// Docker comes from Docker's apt repository, not a piped install script.
			if !strings.Contains(sudo, "https://download.docker.com/linux/$ID") || strings.Contains(sudo, "get.docker.com") {
				t.Fatal("init does not install Docker from the apt repository")
			}
			// Data paths are prepared by the helper, after state.json exists for it to check.
			if len(e.host.privileged) == 0 || !strings.HasPrefix(e.host.privileged[0], "prepare-path /opt/deployments example_com data/storage ") {
				t.Fatalf("helper calls: %v", e.host.privileged)
			}
		})
	}
}

func TestCheckAndStatus_ReportPrivilege(t *testing.T) {
	s := scaffoldSite(t, "spa")
	e := newEnv()
	e.proxy.active = true
	mustSaveState(t, e.host, s, activeState(s))
	if err := deploy.Check(t.Context(), e.deps(""), s, deploy.CheckOptions{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.out.String(), "privileged actions work (helper;") || !slices.Contains(e.host.privileged, "version") {
		t.Fatalf("check output:\n%s", e.out.String())
	}
	report, err := deploy.Status(t.Context(), e.deps(""), s)
	if err != nil || report.Privilege != "helper" || !strings.Contains(report.Text(), "Privileges:  helper") {
		t.Fatalf("Status = %+v, %v", report, err)
	}
}

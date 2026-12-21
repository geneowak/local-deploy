package deploy_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/geneowak/local-deploy/internal/deploy"
	"github.com/geneowak/local-deploy/internal/ui"
)

func TestCIReady(t *testing.T) {
	e := newEnv()
	s := scaffoldSite(t, "spa")
	s.AppEnv = map[string]string{"VITE_API_URL": "https://api.example.com", "SECRET": "x"}

	initSite(t, e, s)
	if _, err := deploy.CIReady(t.Context(), e.deps(""), s); !errors.Is(err, deploy.ErrPreflight) || !strings.Contains(ui.Hint(err), "deploy once") {
		t.Fatalf("CIReady before a deploy = %v", err)
	}

	mustSaveState(t, e.host, s, activeState(s))
	r, err := deploy.CIReady(t.Context(), e.deps(""), s)
	if err != nil {
		t.Fatal(err)
	}
	if r.Privilege != "helper" || r.State.BluePort != 8080 || len(r.BuildArgs) != 1 || r.BuildArgs[0] != "VITE_API_URL" {
		t.Fatalf("readiness = %+v", r)
	}
}

// The CI key goes into authorized_keys next to the user's own lines; rotate and revoke
// touch only this site's CI keys.
func TestCIKeys_InstallRotateRevoke(t *testing.T) {
	e := newEnv()
	s := liveSite(t, "spa", e)
	st := mustLoadState(t, e.host, s)
	const own = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl alice@laptop" // no trailing newline
	e.host.files[".ssh/authorized_keys"] = own

	first, err := deploy.InstallCIKey(t.Context(), e.deps(""), s, st, false)
	if err != nil {
		t.Fatal(err)
	}
	got := e.host.file(".ssh/authorized_keys")
	if got != own+"\n"+first.Line+"\n" || !strings.HasPrefix(first.Line, `restrict,port-forwarding,permitopen="127.0.0.1:8080",permitopen="127.0.0.1:8081" ssh-ed25519 `) ||
		!strings.Contains(string(first.PrivateKey), "OPENSSH PRIVATE KEY") {
		t.Fatalf("authorized_keys:\n%s", got)
	}
	if e.host.locks != 0 {
		t.Fatal("the authorized_keys lock was not released")
	}

	e.clock = e.clock.Add(48 * time.Hour)
	second, err := deploy.InstallCIKey(t.Context(), e.deps(""), s, st, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Removed) != 1 || e.host.file(".ssh/authorized_keys") != own+"\n"+second.Line+"\n" {
		t.Fatalf("rotate removed %+v; authorized_keys:\n%s", second.Removed, e.host.file(".ssh/authorized_keys"))
	}
	keys, err := deploy.CIKeys(t.Context(), e.deps(""), s)
	if err != nil || len(keys) != 1 || keys[0].Date != e.clock.UTC().Format(time.DateOnly) {
		t.Fatalf("CIKeys = %+v, %v", keys, err)
	}

	if _, err := deploy.RevokeCIKeys(t.Context(), e.deps(""), s, "1999-01-01"); err == nil || !strings.Contains(ui.Hint(err), "ci list") {
		t.Fatalf("revoking a date with no key = %v", err)
	}
	removed, err := deploy.RevokeCIKeys(t.Context(), e.deps(""), s, "")
	if err != nil || len(removed) != 1 || e.host.file(".ssh/authorized_keys") != own+"\n" {
		t.Fatalf("revoke all = %+v, %v; authorized_keys:\n%s", removed, err, e.host.file(".ssh/authorized_keys"))
	}
}

// The CI key names the site's ports; init warns when they change under it.
func TestInit_WarnsThatCIKeysNeedRotating(t *testing.T) {
	e := newEnv()
	s := scaffoldSite(t, "spa")
	st := activeState(s)
	st.Status, st.ActiveSlot, st.ActiveImage = deploy.StatusDestroyed, "", ""
	mustSaveState(t, e.host, s, st)
	if _, err := deploy.InstallCIKey(t.Context(), e.deps(""), s, st, false); err != nil {
		t.Fatal(err)
	}
	s.Config.BluePort, s.Config.GreenPort = 9000, 9001
	if err := deploy.Init(t.Context(), e.deps(""), s, deploy.InitOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.out.String(), "run `local-deploy ci rotate`") {
		t.Fatalf("no warning about the CI key:\n%s", e.out.String())
	}
}

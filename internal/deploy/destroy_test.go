package deploy_test

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/geneowak/local-deploy/internal/deploy"
	"github.com/geneowak/local-deploy/internal/ui"
)

// TestDestroyDeployCleanup checks that destroy is recoverable by deploy, and that cleanup
// only runs after destroy left nothing behind.
func TestDestroyDeployCleanup(t *testing.T) {
	e := newEnv()
	s := scaffoldSite(t, "spa")
	ctx := t.Context()
	domain := s.Config.Domain + "\n"
	st := activeState(s)
	st.SSLEnabled = true
	mustSaveState(t, e.host, s, st)
	e.proxy.siteExists, e.proxy.certExists, e.proxy.active = true, true, true
	e.host.imagesOut = "app_example_com-app:v1\n"

	err := deploy.Cleanup(ctx, e.deps(domain), s, deploy.CleanupOptions{})
	if !errors.Is(err, deploy.ErrPreflight) || !strings.Contains(err.Error(), "is active, not destroyed") || !strings.Contains(ui.Hint(err), "destroy") {
		t.Fatalf("cleanup before destroy = %v", err)
	}

	err = deploy.Destroy(ctx, e.deps("wrong.example.com\n"), s, deploy.DestroyOptions{})
	if !errors.Is(err, ui.ErrAborted) || !e.proxy.siteExists {
		t.Fatalf("destroy with the wrong domain = %v (site kept: %v)", err, e.proxy.siteExists)
	}
	err = deploy.Destroy(ctx, e.deps(""), s, deploy.DestroyOptions{ConfirmDomain: "wrong.example.com"})
	if !errors.Is(err, deploy.ErrPolicy) || !e.proxy.siteExists {
		t.Fatalf("destroy with the wrong --confirm-domain = %v (site kept: %v)", err, e.proxy.siteExists)
	}

	if err := deploy.Destroy(ctx, e.deps(domain), s, deploy.DestroyOptions{}); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	e.host.imagesOut = ""
	st = mustLoadState(t, e.host, s)
	if st.Status != deploy.StatusDestroyed || !st.SSLEnabled || e.proxy.siteExists || !e.proxy.certExists {
		t.Fatalf("after destroy: state %+v, site %v, cert %v", st, e.proxy.siteExists, e.proxy.certExists)
	}
	if history := e.host.file(s.Config.AppDeployDir() + "/history.jsonl"); !strings.Contains(history, `"action":"destroy"`) {
		t.Fatalf("destroy is not in the history: %q", history)
	}
	for cmd := range strings.Lines(e.host.allCmds()) {
		if strings.Contains(cmd, " down") && (strings.Contains(cmd, " -v") || strings.Contains(cmd, "--volumes")) {
			t.Fatalf("destroy removed volumes: %s", cmd)
		}
	}

	// One deploy restores the site, including HTTPS.
	e.host.serveHealth(t, http.StatusOK)
	if _, err := deploy.Deploy(ctx, e.deps(""), s, deploy.DeployOptions{Force: true}); err != nil {
		t.Fatalf("deploy after destroy: %v", err)
	}
	if last := e.proxy.applied[len(e.proxy.applied)-1]; !e.proxy.siteExists || !last.TLS {
		t.Fatalf("deploy after destroy did not restore the HTTPS site: %+v", last)
	}

	if err := deploy.Destroy(ctx, e.deps(""), s, deploy.DestroyOptions{Force: true}); err != nil {
		t.Fatalf("second Destroy: %v", err)
	}
	e.host.imagesOut = "app_example_com-app:leftover\n"
	if err := deploy.Cleanup(ctx, e.deps(domain), s, deploy.CleanupOptions{}); err == nil || !strings.Contains(err.Error(), "image(s) still exist") {
		t.Fatalf("cleanup with a leftover image = %v", err)
	}
	e.host.imagesOut = ""
	if err := deploy.Cleanup(ctx, e.deps(""), s, deploy.CleanupOptions{}); !errors.Is(err, ui.ErrNotInteractive) {
		t.Fatalf("non-interactive cleanup = %v", err)
	}
	if err := deploy.Cleanup(ctx, e.deps(domain), s, deploy.CleanupOptions{}); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if e.proxy.certExists || len(e.proxy.deletedCerts) != 1 {
		t.Fatalf("cleanup kept the certificate: %v", e.proxy.deletedCerts)
	}
	if sudo := strings.Join(e.host.sudoCmds, "\n"); !strings.Contains(sudo, "rm -rf '/opt/deployments/app_example_com'") {
		t.Fatalf("cleanup did not delete the site directory:\n%s", sudo)
	}
}

func TestCleanup_RefusesUnsafePaths(t *testing.T) {
	e := newEnv()
	for _, tc := range []struct{ deployPath, name string }{
		{"/", "example_com"},
		{"relative", "example_com"},
		{"/opt", ".."},
		{"/opt", "a/b"},
		{"/", "x"},
	} {
		s := scaffoldSite(t, "spa")
		s.Config.DeployPath, s.Config.SanitizedDomain = tc.deployPath, tc.name
		if err := deploy.Cleanup(t.Context(), e.deps(""), s, deploy.CleanupOptions{Force: true}); err == nil || !strings.Contains(err.Error(), "refusing") {
			t.Errorf("Cleanup(%q, %q) = %v", tc.deployPath, tc.name, err)
		}
	}
	if len(e.host.sudoCmds) != 0 {
		t.Fatalf("unsafe cleanup ran %v", e.host.sudoCmds)
	}
}

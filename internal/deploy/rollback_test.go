package deploy_test

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/geneowak/local-deploy/internal/deploy"
	"github.com/geneowak/local-deploy/internal/driver"
	"github.com/geneowak/local-deploy/internal/ui"
)

func TestEvaluateRollback(t *testing.T) {
	forbidden := &driver.Driver{Name: "laravel", Rollback: driver.RollbackPolicy{Mode: driver.RollbackForbidden, Reason: "migrations"}}
	guarded := &driver.Driver{Name: "go", Rollback: driver.RollbackPolicy{Mode: driver.RollbackGuarded, Reason: "migrations"}}
	allowed := &driver.Driver{Name: "spa"}

	tests := []struct {
		name                       string
		d                          *driver.Driver
		disabled, force            bool
		wantErr                    string
		wantStandard, wantMigrated bool
	}{
		{name: "forbidden even with force", d: forbidden, force: true, wantErr: "not available for laravel"},
		{name: "guarded by default", d: guarded, disabled: true, force: true, wantErr: "off by default"},
		{name: "guarded needs force", d: guarded, wantErr: "needs --force"},
		{name: "guarded allowed", d: guarded, force: true, wantMigrated: true},
		{name: "allowed asks", d: allowed, wantStandard: true},
		{name: "allowed forced", d: allowed, force: true},
		{name: "allowed but disabled", d: allowed, disabled: true, force: true, wantErr: "DEPLOY_DISABLE_ROLLBACK=true"},
		{name: "unknown mode", d: &driver.Driver{Rollback: driver.RollbackPolicy{Mode: 9}}, wantErr: "unknown rollback mode"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := deploy.EvaluateRollback(tt.d, tt.disabled, tt.force)
			if tt.wantErr != "" {
				refusal := tt.name != "unknown mode"
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) || errors.Is(err, deploy.ErrPolicy) != refusal {
					t.Fatalf("error = %v, want %q (a refusal: %v)", err, tt.wantErr, refusal)
				}
				return
			}
			if err != nil || got.ConfirmStandard != tt.wantStandard || got.ConfirmMigration != tt.wantMigrated {
				t.Fatalf("EvaluateRollback = %+v, %v", got, err)
			}
			if tt.wantMigrated && !strings.Contains(got.MigrationWarning, "migrated its database") {
				t.Fatalf("warning = %q", got.MigrationWarning)
			}
		})
	}
}

// rollbackSite returns a site with green (v2) live and blue (v1) as the previous release,
// with sidecars in the host's compose file.
func rollbackSite(t *testing.T, app string, e *env) deploy.Site {
	t.Helper()
	s := scaffoldSite(t, app)
	st := activeState(s)
	st.ActiveSlot, st.ActiveImage = deploy.Green, s.Config.SanitizedDomain+"-app:v2"
	st.PreviousSlot, st.PreviousImage = deploy.Blue, s.Config.SanitizedDomain+"-app:v1"
	st.Sidecars = []string{"worker"}
	mustSaveState(t, e.host, s, st)
	e.proxy.siteExists, e.proxy.active, e.proxy.live = true, true, 8081
	return s
}

func TestRollback_GuardedNeedsTerminalConfirmation(t *testing.T) {
	e := newEnv()
	s := rollbackSite(t, "go", e)
	e.host.serveHealth(t, http.StatusOK)
	decision, err := deploy.EvaluateRollback(s.Driver, false, true)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := deploy.Rollback(t.Context(), e.deps(""), s, decision); !errors.Is(err, ui.ErrNotInteractive) {
		t.Fatalf("non-interactive guarded rollback = %v", err)
	}
	if _, err := deploy.Rollback(t.Context(), e.deps("n\n"), s, decision); !errors.Is(err, ui.ErrAborted) {
		t.Fatalf("declined rollback = %v", err)
	}
	if !strings.Contains(e.out.String(), "migrated its database") {
		t.Fatalf("migration warning not shown:\n%s", e.out.String())
	}
	if len(e.proxy.switched) != 0 {
		t.Fatal("a declined rollback moved traffic")
	}

	if _, err := deploy.Rollback(t.Context(), e.deps("y\n"), s, decision); err != nil {
		t.Fatalf("confirmed rollback: %v", err)
	}
	st := mustLoadState(t, e.host, s)
	if st.ActiveSlot != deploy.Blue || st.ActiveImage != "api_example_com-app:v1" || st.PreviousSlot != deploy.Green {
		t.Fatalf("state after rollback: %+v", st)
	}
	if len(e.proxy.switched) != 1 || e.proxy.switched[0].Port != 8080 {
		t.Fatalf("switched = %+v, want port 8080", e.proxy.switched)
	}
	cmds := e.host.allCmds()
	for _, want := range []string{
		"APP_IMAGE=api_example_com-app:v1 docker compose --env-file shared/.env --profile sidecars up -d --no-deps worker",
		"--profile green stop app-green",
	} {
		if !strings.Contains(cmds, want) {
			t.Errorf("rollback did not run %q", want)
		}
	}
}

func TestRollback_UnhealthyPreviousReleaseKeepsTraffic(t *testing.T) {
	e := newEnv()
	s := rollbackSite(t, "spa", e)
	s.Config.HealthTimeout = 50_000_000 // 50ms
	e.host.serveHealth(t, http.StatusBadGateway)
	decision, _ := deploy.EvaluateRollback(s.Driver, false, true)

	_, err := deploy.Rollback(t.Context(), e.deps(""), s, decision)
	if !errors.Is(err, deploy.ErrRelease) || !strings.Contains(err.Error(), "traffic was not moved") {
		t.Fatalf("Rollback = %v", err)
	}
	if st := mustLoadState(t, e.host, s); st.ActiveSlot != deploy.Green || len(e.proxy.switched) != 0 {
		t.Fatalf("an unhealthy rollback changed the live release: %+v", st)
	}
}

// The previous release is recorded as soon as traffic moved: a sidecar that fails to start
// must not leave state.json naming the other slot, which the next deploy would replace.
func TestRollback_SidecarFailureKeepsStateTrue(t *testing.T) {
	e := newEnv()
	s := rollbackSite(t, "spa", e)
	e.host.serveHealth(t, http.StatusOK)
	e.host.failOn = "--profile sidecars up -d"
	decision, _ := deploy.EvaluateRollback(s.Driver, false, true)
	st, err := deploy.Rollback(t.Context(), e.deps(""), s, decision)
	if !errors.Is(err, deploy.ErrFollowUp) || !strings.Contains(ui.Hint(err), "up -d --no-deps worker") || st == nil {
		t.Fatalf("Rollback = %+v, %v (hint %q), want ErrFollowUp", st, err, ui.Hint(err))
	}
	if st := mustLoadState(t, e.host, s); st.ActiveSlot != deploy.Blue || e.proxy.live != 8080 {
		t.Fatalf("state says %s, traffic is on port %d", st.ActiveSlot, e.proxy.live)
	}
}

func TestRollback_FailuresMoveTrafficBack(t *testing.T) {
	for name, breakIt := range map[string]func(*env){
		"lost reply while switching": func(e *env) { e.proxy.lostReply = true },
		"state.json not saved":       func(e *env) { e.host.failWrite = "/state.json" },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv()
			s := rollbackSite(t, "spa", e)
			e.host.serveHealth(t, http.StatusOK)
			breakIt(e)
			decision, _ := deploy.EvaluateRollback(s.Driver, false, true)
			if _, err := deploy.Rollback(t.Context(), e.deps(""), s, decision); !errors.Is(err, deploy.ErrRelease) {
				t.Fatalf("Rollback = %v, want ErrRelease", err)
			}
			if st := mustLoadState(t, e.host, s); st.ActiveSlot != deploy.Green || e.proxy.live != 8081 {
				t.Fatalf("state says %s, traffic is on port %d", st.ActiveSlot, e.proxy.live)
			}
			if cmds := e.host.allCmds(); !strings.Contains(cmds, "stop app-blue") || strings.Contains(cmds, "stop app-green") {
				t.Fatalf("want only app-blue stopped:\n%s", cmds)
			}
		})
	}
}

func TestRollback_Refusals(t *testing.T) {
	e := newEnv()
	s := scaffoldSite(t, "spa")
	decision, _ := deploy.EvaluateRollback(s.Driver, false, true)

	if _, err := deploy.Rollback(t.Context(), e.deps(""), s, deploy.RollbackDecision{}); err == nil {
		t.Fatal("an unevaluated decision was accepted")
	}
	if _, err := deploy.Rollback(t.Context(), e.deps(""), s, decision); err == nil || !strings.Contains(err.Error(), "not set up") {
		t.Fatalf("rollback without state = %v", err)
	}
	mustSaveState(t, e.host, s, activeState(s))
	if _, err := deploy.Rollback(t.Context(), e.deps(""), s, decision); !errors.Is(err, deploy.ErrPreflight) || !strings.Contains(err.Error(), "no previous release") {
		t.Fatalf("rollback without a previous release = %v", err)
	}
}

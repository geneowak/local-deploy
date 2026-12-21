package deploy_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/geneowak/local-deploy/internal/deploy"
)

// CI-08: a release records where it came from, in its image tag, state.json and the
// site's history, and status shows them.
func TestTraceability(t *testing.T) {
	e := newEnv()
	s := liveSite(t, "spa", e)
	e.host.serveHealth(t, http.StatusOK)
	ci := deploy.Origin{Commit: "1a2b3c4d5e6f7a8b9c0d", Ref: "main", CIProvider: "github",
		CIRunURL: "https://github.com/acme/shop/actions/runs/42", Actor: "alice"}

	d := e.deps("")
	d.Origin = ci
	if _, err := deploy.Deploy(t.Context(), d, s, deploy.DeployOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	st := mustLoadState(t, e.host, s)
	if !strings.HasSuffix(st.ActiveImage, ":20261113-100000-1a2b3c4") {
		t.Fatalf("image %s: want the timestamp and short commit", st.ActiveImage)
	}
	if st.Release == nil || st.Release.Origin != ci || !st.Release.DeployedAt.Equal(e.clock) || st.PreviousRelease != nil {
		t.Fatalf("release = %+v, previous %+v", st.Release, st.PreviousRelease)
	}

	// A local deploy from uncommitted changes.
	e.clock = e.clock.Add(time.Hour)
	local := deploy.Origin{Commit: "ffffffffffff", Ref: "main", Dirty: true, Actor: "bob"}
	d.Origin = local
	if _, err := deploy.Deploy(t.Context(), d, s, deploy.DeployOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	st = mustLoadState(t, e.host, s)
	if !strings.HasSuffix(st.ActiveImage, ":20261113-110000-dirty") || st.Release.Origin != local || st.PreviousRelease.Origin != ci {
		t.Fatalf("after the second deploy: image %s, release %+v, previous %+v", st.ActiveImage, st.Release, st.PreviousRelease)
	}

	// Rollback swaps the records and logs who ran it, without the local commit.
	decision, err := deploy.EvaluateRollback(s.Driver, false, true)
	if err != nil {
		t.Fatal(err)
	}
	d.Origin = deploy.Origin{Commit: "0000000", Actor: "carol"}
	if _, err := deploy.Rollback(t.Context(), d, s, decision); err != nil {
		t.Fatal(err)
	}
	st = mustLoadState(t, e.host, s)
	if st.Release.Origin != ci || st.PreviousRelease.Origin != local {
		t.Fatalf("after rollback: release %+v, previous %+v", st.Release, st.PreviousRelease)
	}

	r, err := deploy.Status(t.Context(), d, s)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.History) != 3 || r.History[0].Action != "deploy" || r.History[0].Origin != ci ||
		r.History[2].Action != "rollback" || r.History[2].Origin != (deploy.Origin{Actor: "carol"}) || r.History[2].Image != st.ActiveImage {
		t.Fatalf("history = %+v", r.History)
	}
	text := r.Text()
	for _, want := range []string{
		"Deployed:    2026-11-13 10:00 UTC by alice, main@1a2b3c4d5e6f via github (https://github.com/acme/shop/actions/runs/42)",
		"rollback", "by bob, main@ffffffffffff (uncommitted changes)",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("status text lacks %q:\n%s", want, text)
		}
	}
}

// Status shows at most the last five entries.
func TestStatus_HistoryIsTheLastFive(t *testing.T) {
	e := newEnv()
	s := liveSite(t, "spa", e)
	var lines strings.Builder
	for i := range 7 {
		lines.WriteString(`{"time":"2026-11-13T10:00:00Z","action":"deploy","image":"v` + string(rune('1'+i)) + `"}` + "\n")
	}
	lines.WriteString("not json\n")
	e.host.files[s.Config.AppDeployDir()+"/history.jsonl"] = lines.String()
	r, err := deploy.Status(t.Context(), e.deps(""), s)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.History) != 4 || r.History[0].Image != "v4" || r.History[3].Image != "v7" {
		t.Fatalf("history = %+v", r.History) // the last five lines include the unreadable one
	}
}

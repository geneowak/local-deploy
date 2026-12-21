package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/geneowak/local-deploy/internal/deploy"
)

func TestOutputJSON(t *testing.T) {
	dir := project(t, "spa", "production")
	ci := map[string]string{"GITHUB_ACTIONS": "true", "DEPLOY_SSH_KNOWN_HOSTS": pinnedHost}

	// A refusal: stdout holds only the result; the error goes to stderr as an annotation.
	ta := newTestApp(t, dir, "", ci)
	code := ta.Main(t.Context(), []string{"destroy", "--force", "-o", "json"})
	var r result
	if err := json.Unmarshal(ta.out.Bytes(), &r); err != nil {
		t.Fatalf("stdout is not one JSON object: %v\n%s", err, ta.out.String())
	}
	if code != exitRefused || r.OK || r.ExitCode != exitRefused || r.Command != "destroy" ||
		r.Domain != "app.production.example.com" || !strings.Contains(r.Hint, "--confirm-domain") || r.Warnings == nil {
		t.Fatalf("exit %d, result %+v", code, r)
	}
	if !strings.Contains(ta.err.String(), "::error::in CI, `destroy` needs --confirm-domain\n") {
		t.Fatalf("stderr lacks the ::error:: annotation:\n%s", ta.err.String())
	}

	// Commands whose text output is their result do not take --output json.
	for _, args := range [][]string{{"logs", "-o", "json"}, {"version", "-o", "json"}, {"status", "-o", "yaml"}} {
		if code := newTestApp(t, dir, "", nil).Main(t.Context(), args); code != exitUsage {
			t.Errorf("%v = exit %d, want %d", args, code, exitUsage)
		}
	}
}

func TestResultOfARelease(t *testing.T) {
	origin := deploy.Origin{Commit: "1a2b3c4d5e6f7a8b", Ref: "main", Actor: "alice", CIProvider: "github"}
	inv := &invocation{command: "deploy", domain: "example.com", live: &deploy.State{
		ActiveSlot: deploy.Green, ActiveImage: "example_com-app:20261222-100000-1a2b3c4", PreviousImage: "example_com-app:v1",
		Release: &deploy.Release{Origin: origin, DeployedAt: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)},
	}}
	r := inv.result(nil, exitOK, 1500*time.Millisecond)
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"ok":true`, `"slot":"green"`, `"image":"example_com-app:20261222-100000-1a2b3c4"`, `"previous_image":"example_com-app:v1"`,
		`"commit":"1a2b3c4d5e6f7a8b"`, `"deployed_at":"2026-12-22T10:00:00Z"`, `"warnings":[]`, `"duration_ms":1500`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("JSON lacks %s:\n%s", want, raw)
		}
	}
	md := r.markdown()
	for _, want := range []string{"### ✅ `local-deploy deploy`: example.com", "`example_com-app:20261222-100000-1a2b3c4` on green", "`main@1a2b3c4d5e6f`", "| Duration | 1.5s |"} {
		if !strings.Contains(md, want) {
			t.Errorf("summary lacks %q:\n%s", want, md)
		}
	}
}

func TestGitHubJobSummary(t *testing.T) {
	dir := project(t, "spa", "production")
	summary := filepath.Join(t.TempDir(), "summary.md")
	env := map[string]string{"GITHUB_ACTIONS": "true", "GITHUB_STEP_SUMMARY": summary, "DEPLOY_SSH_KNOWN_HOSTS": pinnedHost}
	ta := newTestApp(t, dir, "", env)
	if code := ta.Main(t.Context(), []string{"deploy", "--force"}); code != exitPreflight {
		t.Fatalf("deploy on a host without the site = exit %d, want %d:\n%s", code, exitPreflight, ta.err.String())
	}
	md, err := os.ReadFile(summary)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(md), "### ❌ `local-deploy deploy` failed (exit code 4): app.production.example.com") ||
		!strings.Contains(string(md), "**Hint:** run `local-deploy init` first") {
		t.Fatalf("summary:\n%s", md)
	}
	if !strings.Contains(ta.err.String(), "::group::Validating project files\n") || !strings.Contains(ta.err.String(), "::endgroup::\n::error::") {
		t.Fatalf("stderr lacks the step groups, closed before the error:\n%s", ta.err.String())
	}
}

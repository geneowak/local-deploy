package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/geneowak/local-deploy/internal/deploy"
)

func TestOrigin(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	origin := func(env map[string]string) deploy.Origin {
		lookup := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
		inv := &invocation{App: &App{LookupEnv: lookup}, ci: ciProvider(lookup)}
		return inv.origin(t.Context(), dir)
	}
	local := map[string]string{"USER": "alice"}

	if got := origin(local); got != (deploy.Origin{Actor: "alice"}) {
		t.Fatalf("outside git: %+v", got)
	}

	git("init", "-q", "-b", "main")
	write(".gitignore", ".env.deploy*\n")
	git("add", ".")
	git("commit", "-q", "-m", "first")
	head := git("rev-parse", "HEAD")[:40]
	if got := origin(local); got != (deploy.Origin{Commit: head, Ref: "main", Actor: "alice"}) {
		t.Fatalf("clean checkout: %+v", got)
	}
	write(".env.deploy.production", "ignored")
	if got := origin(local); got.Dirty {
		t.Fatal("an ignored file made the checkout dirty")
	}
	write("new.txt", "untracked")
	if got := origin(local); !got.Dirty {
		t.Fatal("an untracked file did not make the checkout dirty")
	}

	github := map[string]string{
		"GITHUB_ACTIONS": "true", "GITHUB_SHA": "abc123", "GITHUB_REF_NAME": "v1.2.0", "GITHUB_ACTOR": "octocat",
		"GITHUB_SERVER_URL": "https://github.com", "GITHUB_REPOSITORY": "acme/shop", "GITHUB_RUN_ID": "42", "USER": "runner",
	}
	want := deploy.Origin{Commit: "abc123", Ref: "v1.2.0", Dirty: true, CIProvider: "github",
		CIRunURL: "https://github.com/acme/shop/actions/runs/42", Actor: "octocat"}
	if got := origin(github); got != want {
		t.Fatalf("GitHub Actions:\n got %+v\nwant %+v", got, want)
	}

	gitlab := map[string]string{
		"GITLAB_CI": "true", "CI_COMMIT_SHA": "def456", "CI_COMMIT_REF_NAME": "main", "GITLAB_USER_LOGIN": "tanuki",
		"CI_JOB_URL": "https://gitlab.com/acme/shop/-/jobs/7",
	}
	want = deploy.Origin{Commit: "def456", Ref: "main", Dirty: true, CIProvider: "gitlab",
		CIRunURL: "https://gitlab.com/acme/shop/-/jobs/7", Actor: "tanuki"}
	if got := origin(gitlab); got != want {
		t.Fatalf("GitLab CI:\n got %+v\nwant %+v", got, want)
	}
}

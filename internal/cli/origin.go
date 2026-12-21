package cli

import (
	"cmp"
	"context"
	"os/exec"
	"strings"

	"github.com/geneowak/local-deploy/internal/deploy"
)

// origin says where this run comes from (CI-08): the CI run or the local user, and the
// project's git commit. CI variables are read explicitly; git fills in what they leave out.
func (inv *invocation) origin(ctx context.Context, project string) deploy.Origin {
	env := func(key string) string {
		v, _ := inv.LookupEnv(key)
		return strings.TrimSpace(v)
	}
	o := deploy.Origin{CIProvider: inv.ci}
	switch inv.ci {
	case "github":
		o.Commit, o.Ref, o.Actor = env("GITHUB_SHA"), env("GITHUB_REF_NAME"), env("GITHUB_ACTOR")
		if server, repo, run := env("GITHUB_SERVER_URL"), env("GITHUB_REPOSITORY"), env("GITHUB_RUN_ID"); server != "" && repo != "" && run != "" {
			o.CIRunURL = server + "/" + repo + "/actions/runs/" + run
		}
	case "gitlab":
		o.Commit, o.Ref, o.Actor, o.CIRunURL = env("CI_COMMIT_SHA"), env("CI_COMMIT_REF_NAME"), env("GITLAB_USER_LOGIN"), env("CI_JOB_URL")
	}
	if o.Actor == "" {
		o.Actor = cmp.Or(env("USER"), env("USERNAME"))
	}

	git := func(args ...string) (string, bool) {
		out, err := exec.CommandContext(ctx, "git", append([]string{"-C", project}, args...)...).Output()
		return strings.TrimSpace(string(out)), err == nil
	}
	head, ok := git("rev-parse", "HEAD")
	if !ok { // not a git work tree, or no git
		return o
	}
	if o.Commit == "" {
		o.Commit = head
	}
	if o.Ref == "" {
		if ref, ok := git("rev-parse", "--abbrev-ref", "HEAD"); ok && ref != "HEAD" { // "HEAD" when detached
			o.Ref = ref
		}
	}
	// Changes in the project directory count, untracked files too, since the build context
	// may include them; ignored files do not.
	if status, ok := git("status", "--porcelain", "--", "."); ok && status != "" {
		o.Dirty = true
	}
	return o
}

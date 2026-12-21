package cli

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/geneowak/local-deploy/internal/deploy"
	"github.com/geneowak/local-deploy/internal/ui"
)

// ciProvider names the CI system the process runs in: "github", "gitlab", "ci" for another
// one that sets CI=true, or "" outside CI.
func ciProvider(lookupEnv func(string) (string, bool)) string {
	set := func(key string) bool {
		v, _ := lookupEnv(key)
		b, _ := strconv.ParseBool(v)
		return b
	}
	switch {
	case set("GITHUB_ACTIONS"):
		return "github"
	case set("GITLAB_CI"):
		return "gitlab"
	case set("CI"):
		return "ci"
	}
	return ""
}

// The rules for CI (PLAN-V2 §8.6). Outside CI they change nothing. In CI nothing ever
// prompts: --no-tty is the default.

// allowInCI refuses a command that needs a person at the server, such as init with its full
// sudo, unless --allow-ci was given.
func (inv *invocation) allowInCI(command string, allowed bool) error {
	if inv.ci == "" || allowed {
		return nil
	}
	return deploy.Refused(ui.WithHint(fmt.Errorf("`%s` does not run in CI by default: it needs full sudo or a decision about the server", command),
		"run it from your machine, or pass --allow-ci"))
}

// confirmDomainInCI requires --confirm-domain for a destructive command in CI, so that a
// pipeline line copied from another project cannot take this site down.
func (inv *invocation) confirmDomainInCI(command string, s deploy.Site, typed string) error {
	if inv.ci == "" || typed != "" {
		return nil
	}
	return deploy.Refused(ui.WithHint(fmt.Errorf("in CI, `%s` needs --confirm-domain", command),
		fmt.Sprintf("pass --confirm-domain=%s", s.Config.Domain)))
}

// requireHostPin fails in CI unless the server's host key is pinned: a runner has no
// known_hosts of its own and must never trust a key on first use (CI-02).
func (inv *invocation) requireHostPin(s deploy.Site) error {
	if inv.ci == "" || s.Config.KnownHosts != nil {
		return nil
	}
	return usageError{ui.WithHint(errors.New("in CI the server's host key must be pinned, but DEPLOY_SSH_KNOWN_HOSTS is not set"),
		"set DEPLOY_SSH_KNOWN_HOSTS or DEPLOY_SSH_KNOWN_HOSTS_FILE to the server's known_hosts line(s), for example from `ssh-keygen -F <host>` on your machine")}
}

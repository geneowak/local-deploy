package ci

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/geneowak/local-deploy/internal/config"
)

// Providers.
const (
	GitHub = "github"
	GitLab = "gitlab"
)

// Secret scopes on GitHub (Q-29). GitLab always scopes variables to the environment.
const (
	// ScopeEnvironment stores secrets in a GitHub Environment named after the environment:
	// public repositories, or private ones on paid plans.
	ScopeEnvironment = "environment"
	// ScopeRepository stores repository secrets with an environment suffix, such as
	// DEPLOY_SSH_KEY_PRODUCTION: every plan, but without per-environment protection.
	ScopeRepository = "repository"
)

// Setup is what a pipeline needs to deploy one environment of a site.
type Setup struct {
	Provider     string // GitHub or GitLab
	Scope        string // ScopeEnvironment or ScopeRepository; GitLab ignores it
	Env          string // the environment, such as "production"
	Config       string // the CI config: the env file without credentials
	Key          []byte // the CI deploy key (OpenSSH private key)
	KnownHosts   string // the server's known_hosts line(s)
	SudoPassword string // only for DEPLOY_PRIVILEGE=sudo with a password
}

// Secret is one value stored in the CI system.
type Secret struct {
	Name   string `json:"name"`  // as stored: DEPLOY_SSH_KEY, DEPLOY_SSH_KEY_PRODUCTION, …
	Value  string `json:"value"` // the content
	File   bool   `json:"file,omitempty"`
	Masked bool   `json:"masked,omitempty"`
}

// Secrets lists the values to store. On GitHub the workflow maps each to the variable
// local-deploy reads. On GitLab, multi-line values are File variables: the job gets the
// path of a file holding the value, which is what DEPLOY_CONFIG, DEPLOY_SSH_KEY_FILE and
// DEPLOY_SSH_KNOWN_HOSTS_FILE expect.
func (s Setup) Secrets() []Secret {
	if s.Provider == GitLab {
		list := []Secret{
			{Name: "DEPLOY_CONFIG", Value: s.Config, File: true},
			s.KeySecret(),
			{Name: "DEPLOY_SSH_KNOWN_HOSTS_FILE", Value: s.KnownHosts, File: true},
		}
		if s.SudoPassword != "" {
			list = append(list, Secret{Name: "DEPLOY_SUDO_PASSWORD", Value: s.SudoPassword, Masked: true})
		}
		return list
	}
	list := []Secret{
		{Name: s.name("DEPLOY_CONFIG"), Value: s.Config},
		s.KeySecret(),
		{Name: s.name("DEPLOY_SSH_KNOWN_HOSTS"), Value: s.KnownHosts},
	}
	if s.SudoPassword != "" {
		list = append(list, Secret{Name: s.name("DEPLOY_SUDO_PASSWORD"), Value: s.SudoPassword})
	}
	return list
}

// KeySecret is the secret that holds the deploy key, the one ci rotate replaces.
func (s Setup) KeySecret() Secret {
	if s.Provider == GitLab {
		return Secret{Name: "DEPLOY_SSH_KEY_FILE", Value: string(s.Key), File: true}
	}
	return Secret{Name: s.name("DEPLOY_SSH_KEY"), Value: string(s.Key)}
}

var nonWord = regexp.MustCompile(`[^A-Z0-9]+`)

// Suffix is the upper-case suffix of repository-scoped secret names: production gives
// PRODUCTION, eu-west gives EU_WEST.
func Suffix(env string) string {
	return strings.Trim(nonWord.ReplaceAllString(strings.ToUpper(env), "_"), "_")
}

func (s Setup) name(base string) string {
	if s.Scope == ScopeRepository {
		return base + "_" + Suffix(s.Env)
	}
	return base
}

// Command is a gh or glab command line; the secret's value goes to its stdin.
type Command struct {
	Name string
	Args []string
}

func (c Command) String() string { return c.Name + " " + strings.Join(c.Args, " ") }

// SetCommand returns the command that stores sec, reading its value from stdin.
func (s Setup) SetCommand(sec Secret) Command {
	if s.Provider == GitLab {
		args := []string{"variable", "set", sec.Name, "--scope", s.Env, "--protected"}
		if sec.File {
			args = append(args, "--type", "file")
		}
		if sec.Masked {
			args = append(args, "--masked")
		}
		return Command{Name: "glab", Args: args}
	}
	args := []string{"secret", "set", sec.Name}
	if s.Scope == ScopeEnvironment {
		args = append(args, "--env", s.Env)
	}
	return Command{Name: "gh", Args: args}
}

// UpdateCommand returns the command that replaces an existing GitLab variable; gh secret
// set replaces secrets itself.
func (s Setup) UpdateCommand(sec Secret) (Command, bool) {
	if s.Provider != GitLab {
		return Command{}, false
	}
	c := s.SetCommand(sec)
	c.Args[1] = "update"
	return c, true
}

// CreateEnvironmentCommand returns the gh command that creates the GitHub Environment, which
// GitHub refuses for private repositories on the Free plan.
func (s Setup) CreateEnvironmentCommand() Command {
	return Command{Name: "gh", Args: []string{"api", "--silent", "-X", "PUT", fmt.Sprintf("repos/{owner}/{repo}/environments/%s", s.Env)}}
}

// RepositoryScopeCaveats are printed whenever repository-scoped secrets are chosen (§8.10).
var RepositoryScopeCaveats = []string{
	"Every repository secret reaches any workflow run that someone with write access starts, on any branch: they can read these production credentials by pushing a workflow that prints them. Pull requests from forks get no secrets.",
	"Nothing enforces the `if:` conditions of the generated jobs: there is no approval gate and no branch or tag restriction.",
	"Mitigations: prefer DEPLOY_PRIVILEGE=helper, so no sudo password is stored; the CI key can only tunnel to this site's health ports; grant write access only to people trusted with production; run `local-deploy ci rotate` when a collaborator leaves.",
	"Once more than a small trusted team has write access, use GitHub Environments (a public repository or a paid plan) or GitLab's protected, environment-scoped variables.",
}

// ConfigOptions say what the CI config keeps of an env file.
type ConfigOptions struct {
	// Set replaces or adds DEPLOY_* values, such as the DEPLOY_HOST that ~/.ssh/config
	// resolved, since a runner has no ~/.ssh/config.
	Set map[string]string
	// KeepApp reports whether an app variable stays. Model A keeps only build args, so the
	// runtime secrets stay on the server; model B (--full) keeps all of them.
	KeepApp func(key string) bool
}

// Config reduces the env file's values to the CI config (PLAN-V2 §8.4): the DEPLOY_*
// settings without credentials, which CI keeps in secrets of their own, and the app
// variables that opts.KeepApp keeps. It returns the file and the keys it dropped.
func Config(values map[string]string, opts ConfigOptions) (content string, dropped []string) {
	out := map[string]string{}
	for k, v := range values {
		switch {
		case slices.Contains(config.CredentialKeys(), k):
			dropped = append(dropped, k)
		case strings.HasPrefix(k, "DEPLOY_"), opts.KeepApp != nil && opts.KeepApp(k):
			out[k] = v
		default:
			dropped = append(dropped, k)
		}
	}
	maps.Copy(out, opts.Set)
	slices.Sort(dropped)
	return config.FormatEnv(out), dropped
}

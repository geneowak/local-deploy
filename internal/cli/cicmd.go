package cli

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/geneowak/local-deploy/internal/ci"
	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/deploy"
	"github.com/geneowak/local-deploy/internal/ui"
)

// ciGuide is linked from everything the ci commands print.
const ciGuide = "https://github.com/geneowak/local-deploy/blob/main/docs/ci.md"

// ciReport is the "ci" part of the result of the ci commands.
type ciReport struct {
	Provider    string      `json:"provider,omitempty"`
	Scope       string      `json:"scope,omitempty"`
	Environment string      `json:"environment,omitempty"`
	Key         *ci.Key     `json:"key,omitempty"`     // the key setup or rotate installed
	Keys        []ci.Key    `json:"keys,omitempty"`    // list: the installed keys
	Removed     []ci.Key    `json:"removed,omitempty"` // rotate and revoke
	Workflow    string      `json:"workflow,omitempty"`
	Applied     bool        `json:"applied,omitempty"` // gh or glab stored the secrets
	Secrets     []ci.Secret `json:"secrets,omitempty"` // their values, when not applied
}

func (inv *invocation) ciCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "ci",
		Short: "Set up deploys from GitHub Actions or GitLab CI (optional)",
		Long: `Deploys from CI are optional: local deploys work the same without them.

Run these on your machine, after the first deploy. ` + "`ci setup`" + ` creates a deploy key that can
only reach this site, and prints the secrets a pipeline needs (or stores them with --apply).
Guide: ` + ciGuide,
	}
	c.AddCommand(inv.ciSetupCmd("setup"), inv.ciSetupCmd("rotate"), inv.ciListCmd(), inv.ciRevokeCmd())
	return c
}

type ciSetupOptions struct {
	provider, scope, privilege string
	full, writeWorkflow, apply bool
	force, allowCI             bool
}

func (inv *invocation) ciSetupCmd(name string) *cobra.Command {
	var opts ciSetupOptions
	c := &cobra.Command{
		Use:   name,
		Short: "Create a CI deploy key and the secrets for one environment",
		Long: `Creates a deploy key for this site and adds it to the deploy user's authorized_keys.
The key can run commands and open tunnels only to the site's two health ports.
Then it prints what to store in CI: the CI config (the env file without credentials
and, unless --full, without runtime variables, which stay on the server), the key and
the server's host key. The private key is shown once and saved nowhere.

--apply stores them with gh or glab instead, after asking. --write-workflow writes
.github/workflows/deploy-<env>.yml or .gitlab/deploy-<env>.yml.`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return inv.ciSetup(c, name == "rotate", opts)
		},
	}
	if name == "rotate" {
		c.Short = "Replace the site's CI deploy keys with a new one, and print or store the secrets again"
	}
	f := c.Flags()
	f.StringVar(&opts.provider, "provider", "", "github or gitlab (required)")
	f.StringVar(&opts.scope, "secret-scope", "auto", "GitHub only: environment, repository, or auto (environment where GitHub offers it)")
	f.StringVar(&opts.privilege, "privilege", "", "privilege mode for CI deploys, helper or sudo (default: DEPLOY_PRIVILEGE)")
	f.BoolVar(&opts.full, "full", false, "keep the app's runtime variables in the CI config (secrets model B)")
	f.BoolVar(&opts.writeWorkflow, "write-workflow", false, "write the workflow file for this environment")
	f.BoolVar(&opts.apply, "apply", false, "store the secrets with gh or glab")
	f.BoolVar(&opts.force, "force", false, "skip the confirmations")
	f.BoolVar(&opts.allowCI, "allow-ci", false, "run in CI, which ci commands refuse by default")
	return c
}

func (inv *invocation) ciSetup(c *cobra.Command, rotate bool, opts ciSetupOptions) error {
	ctx := c.Context()
	if err := inv.allowInCI(c.CommandPath(), opts.allowCI); err != nil {
		return err
	}
	if opts.provider != ci.GitHub && opts.provider != ci.GitLab {
		return usageError{fmt.Errorf("--provider must be github or gitlab, not %q", opts.provider)}
	}
	if !slices.Contains([]string{"auto", ci.ScopeEnvironment, ci.ScopeRepository}, opts.scope) {
		return usageError{fmt.Errorf("--secret-scope must be auto, environment or repository, not %q", opts.scope)}
	}
	overrides := map[string]string{}
	switch opts.privilege {
	case "":
	case "helper", "sudo":
		overrides["DEPLOY_PRIVILEGE"] = opts.privilege
	default:
		return usageError{fmt.Errorf("--privilege must be helper or sudo, not %q", opts.privilege)}
	}
	s, err := inv.site(ctx, overrides)
	if err != nil {
		return err
	}
	cfg := s.Config
	if cfg.Jump != nil {
		return usageError{ui.WithHint(errors.New("CI deploys through a ProxyJump host are not supported"),
			"give the runner direct SSH access to the server; see the network section of "+ciGuide)}
	}
	env, ok := inv.environment()
	if !ok {
		return usageError{fmt.Errorf("cannot tell the environment from %s: pass -e <env>", filepath.Base(inv.envFile))}
	}

	return inv.connected(ctx, s, func(conn Conn, d deploy.Deps) error {
		ready, err := deploy.CIReady(ctx, d, s)
		if err != nil {
			return err
		}
		content, err := inv.ciConfig(s, ready, overrides, opts.full)
		if err != nil {
			return err
		}
		question := fmt.Sprintf("Add a CI deploy key for %s to %s@%s?", cfg.Domain, cfg.User, cfg.Host)
		if rotate {
			question = fmt.Sprintf("Replace the CI deploy keys of %s on %s@%s with a new one? Pipelines fail until they get the new key.", cfg.Domain, cfg.User, cfg.Host)
		}
		if err := deploy.Confirm(d, opts.force, question); err != nil {
			return err
		}

		setup := ci.Setup{Provider: opts.provider, Scope: ci.ScopeEnvironment, Env: env, Config: content, KnownHosts: conn.HostKeyLine() + "\n"}
		if ready.Privilege == "sudo" {
			if setup.SudoPassword, err = conn.SudoPassword(ctx); err != nil {
				return err
			}
		}
		if opts.provider == ci.GitHub {
			setup.Scope = inv.secretScope(ctx, opts.scope, env)
			if setup.Scope == ci.ScopeRepository {
				for _, caveat := range ci.RepositoryScopeCaveats {
					d.Console.Warnf("%s", caveat)
				}
				d.Console.Infof("How to protect them: %s#protecting-your-secrets", ciGuide)
			}
		}

		// The workflow first: once the key exists, a failure would lose its private half.
		report := &ciReport{Provider: setup.Provider, Scope: setup.Scope, Environment: env}
		if opts.writeWorkflow {
			if report.Workflow, err = inv.writeWorkflow(s, setup, ready); err != nil {
				return err
			}
			d.Console.Successf("Wrote %s", report.Workflow)
		}

		key, err := deploy.InstallCIKey(ctx, d, s, ready.State, rotate)
		if err != nil {
			return err
		}
		setup.Key = key.PrivateKey
		report.Key, report.Removed = &key.Key, key.Removed
		inv.ciReport = report
		if opts.apply {
			if err := inv.applySecrets(ctx, d, setup, opts.force); err != nil {
				return ui.WithHint(fmt.Errorf("store the secrets: %w", err),
					"the new key is installed; fix the problem and run `local-deploy ci rotate --apply`, or `local-deploy ci revoke` to remove it")
			}
			report.Applied = true
			d.Console.Successf("Stored %d secrets with %s", len(setup.Secrets()), setup.SetCommand(setup.KeySecret()).Name)
			return nil
		}
		report.Secrets = setup.Secrets()
		if inv.output != "json" {
			inv.printSecrets(setup)
		}
		return nil
	})
}

// environment names the environment for CI: -e, or the suffix of the env file's name.
func (inv *invocation) environment() (string, bool) {
	if inv.env != "" {
		return inv.env, true
	}
	name, ok := strings.CutPrefix(filepath.Base(inv.envFile), config.EnvFilePrefix)
	return name, ok && name != ""
}

// ciConfig reduces the site's env file to the CI config and says which keys it holds.
// set adds DEPLOY_* values, such as --privilege; full keeps the runtime variables.
func (inv *invocation) ciConfig(s deploy.Site, ready *deploy.CIReadiness, set map[string]string, full bool) (string, error) {
	values, err := config.ParseEnvFile(inv.envFile)
	if err != nil {
		return "", err
	}
	// A runner has no ~/.ssh/config, so it gets the address and port that it resolved.
	set, cfg := maps.Clone(set), s.Config
	if cfg.HostName != "" && cfg.HostName != cfg.Host {
		set["DEPLOY_HOST"] = cfg.HostName
	}
	if _, ok := values["DEPLOY_PORT"]; ok || cfg.Port != 22 {
		set["DEPLOY_PORT"] = strconv.Itoa(cfg.Port)
	}
	content, dropped := ci.Config(values, ci.ConfigOptions{Set: set, KeepApp: func(k string) bool {
		return full || slices.Contains(ready.BuildArgs, k)
	}})
	kept, err := config.ParseEnvBytes([]byte(content))
	if err != nil {
		return "", err
	}
	inv.con.Infof("The CI config holds %s.", strings.Join(slices.Sorted(maps.Keys(kept)), ", "))
	if len(dropped) > 0 {
		inv.con.Infof("It leaves out %s: credentials get secrets of their own, and runtime variables stay in the server's shared/.env.",
			strings.Join(dropped, ", "))
	}
	return content, nil
}

// secretScope resolves --secret-scope auto: GitHub Environments for public
// repositories, and for private ones that already have the environment. Environments on
// private repositories need a paid plan, so otherwise the secrets get a suffix instead.
func (inv *invocation) secretScope(ctx context.Context, flag, env string) string {
	if flag != "auto" {
		return flag
	}
	visibility, err := inv.Exec(ctx, "gh", []string{"repo", "view", "--json", "visibility", "--jq", ".visibility"}, nil)
	if err != nil {
		inv.con.Warnf("Could not ask GitHub about the repository (%v), so the secrets go into the GitHub Environment %q. "+
			"For a private repository on GitHub Free, pass --secret-scope repository.", err, env)
		return ci.ScopeEnvironment
	}
	if strings.TrimSpace(string(visibility)) == "PUBLIC" {
		return ci.ScopeEnvironment
	}
	if _, err := inv.Exec(ctx, "gh", []string{"api", "--silent", "repos/{owner}/{repo}/environments/" + env}, nil); err == nil {
		return ci.ScopeEnvironment
	}
	inv.con.Infof("The repository is private and has no GitHub Environment %q (they need a paid plan on private repositories), "+
		"so the secrets are repository secrets with the _%s suffix. If your plan has Environments, pass --secret-scope environment.", env, ci.Suffix(env))
	return ci.ScopeRepository
}

func (inv *invocation) writeWorkflow(s deploy.Site, setup ci.Setup, ready *deploy.CIReadiness) (string, error) {
	info, _ := debug.ReadBuildInfo()
	release := releaseVersion(info)
	w := ci.Workflow{
		Provider: setup.Provider, Scope: setup.Scope, Env: setup.Env,
		Version: release, ActionRef: release,
		ARM64: ready.Platform == "linux/arm64",
		Sudo:  setup.SudoPassword != "",
	}
	switch {
	case release != "" && commit != "":
		w.ActionRef = commit + " # " + release
	case release == "":
		w.Version, w.ActionRef = "latest", "main"
		inv.con.Warnf("This is a development build, so the workflow installs the latest release. Pin it to a version before relying on it.")
	}
	content, err := w.Render()
	if err != nil {
		return "", err
	}
	name := filepath.Join(s.Project, filepath.FromSlash(w.Path()))
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(name, content, 0o644); err != nil {
		return "", err
	}
	if setup.Provider == ci.GitLab {
		inv.con.Infof("Include it from .gitlab-ci.yml:\n  include:\n    - local: %s", w.Path())
	}
	return w.Path(), nil
}

// applySecrets stores the secrets with gh or glab, after asking. Values go over stdin, so
// they never appear in a command line.
func (inv *invocation) applySecrets(ctx context.Context, d deploy.Deps, setup ci.Setup, force bool) error {
	var cmds []ci.Command
	if setup.Provider == ci.GitHub && setup.Scope == ci.ScopeEnvironment {
		find, create := setup.EnvironmentCommands()
		if out, err := inv.Exec(ctx, find.Name, find.Args, nil); err != nil {
			if !strings.Contains(string(out), "HTTP 404") {
				return fmt.Errorf("look up the GitHub Environment %q: %w%s", setup.Env, err, details(out))
			}
			cmds = append(cmds, create)
		}
	}
	createEnvironment := len(cmds) > 0
	for _, sec := range setup.Secrets() {
		cmds = append(cmds, setup.SetCommand(sec))
	}
	lines := make([]string, len(cmds))
	for i, c := range cmds {
		lines[i] = "  " + c.String()
	}
	if err := deploy.Confirm(d, force, "Run these commands? Secret values go over stdin.\n"+strings.Join(lines, "\n")+"\n"); err != nil {
		return err
	}
	if createEnvironment {
		c := cmds[0]
		if out, err := inv.Exec(ctx, c.Name, c.Args, nil); err != nil {
			return fmt.Errorf("create the GitHub Environment %q: %w%s", setup.Env, err, details(out))
		}
		d.Console.Warnf("The new GitHub Environment %q has no rules yet, so a workflow on any branch can use its secrets. "+
			"Limit it to the branch or tags you deploy from: %s#protecting-your-secrets", setup.Env, ciGuide)
	}
	for _, sec := range setup.Secrets() {
		c := setup.SetCommand(sec)
		out, err := inv.Exec(ctx, c.Name, c.Args, []byte(sec.Value))
		if update, ok := setup.UpdateCommand(sec); err != nil && ok { // the GitLab variable exists
			out, err = inv.Exec(ctx, update.Name, update.Args, []byte(sec.Value))
		}
		if err != nil {
			return fmt.Errorf("%s: %w%s", c.Name+" "+strings.Join(c.Args[:3], " "), err, details(out))
		}
	}
	return nil
}

func details(out []byte) string {
	if s := strings.TrimSpace(string(out)); s != "" {
		return " (" + s + ")"
	}
	return ""
}

// printSecrets prints the secrets and how to store them. It is the only time the private
// key is shown.
func (inv *invocation) printSecrets(setup ci.Setup) {
	w := inv.Out
	where := "as GitLab CI/CD variables (Settings > CI/CD > Variables), protected and scoped to the environment " + strconv.Quote(setup.Env) +
		".\nTurn off \"Expand variable reference\" for each, or GitLab changes every value that has a $"
	if setup.Provider == ci.GitHub {
		where = "as repository secrets (Settings > Secrets and variables > Actions)"
		if setup.Scope == ci.ScopeEnvironment {
			where = "as secrets of the GitHub Environment " + strconv.Quote(setup.Env) + " (Settings > Environments)"
		}
	}
	fmt.Fprintf(w, "Store these values %s.\nThe private key is shown only now and is saved nowhere.\n", where)
	for _, sec := range setup.Secrets() {
		kind := ""
		switch {
		case sec.File:
			kind = " (type File)"
		case sec.Masked:
			kind = " (masked)"
		}
		fmt.Fprintf(w, "\n=== %s%s ===\n%s\n", sec.Name, kind, strings.TrimRight(sec.Value, "\n"))
	}
	fmt.Fprintf(w, "=== end ===\n\n`--apply` stores them for you, passing each value on stdin:\n")
	for _, sec := range setup.Secrets() {
		fmt.Fprintf(w, "  %s\n", setup.SetCommand(sec))
	}
	fmt.Fprintf(w, "Clear the private key from your terminal's scrollback afterwards. Guide: %s\n", ciGuide)
}

func (inv *invocation) ciListCmd() *cobra.Command {
	var allowCI bool
	c := &cobra.Command{
		Use:   "list",
		Short: "Show the CI deploy keys installed for the site",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			if err := inv.allowInCI("ci list", allowCI); err != nil {
				return err
			}
			s, err := inv.site(c.Context(), nil)
			if err != nil {
				return err
			}
			return inv.remote(c.Context(), s, func(d deploy.Deps) error {
				keys, err := deploy.CIKeys(c.Context(), d, s)
				if err != nil {
					return err
				}
				inv.ciReport = &ciReport{Keys: keys}
				if inv.output == "json" {
					return nil
				}
				if len(keys) == 0 {
					fmt.Fprintf(inv.Out, "%s has no CI deploy keys. Create one with `local-deploy ci setup`.\n", s.Config.Domain)
					return nil
				}
				tw := tabwriter.NewWriter(inv.Out, 0, 4, 2, ' ', 0)
				fmt.Fprintln(tw, "CREATED\tFINGERPRINT\tRESTRICTIONS")
				for _, k := range keys {
					fmt.Fprintf(tw, "%s\t%s\t%s\n", k.Date, k.Fingerprint, k.Options)
				}
				return tw.Flush()
			})
		},
	}
	c.Flags().BoolVar(&allowCI, "allow-ci", false, "run in CI, which ci commands refuse by default")
	return c
}

func (inv *invocation) ciRevokeCmd() *cobra.Command {
	var all, allowCI bool
	c := &cobra.Command{
		Use:   "revoke [<yyyy-mm-dd> | --all]",
		Short: "Remove the site's CI deploy keys created on a date, or all of them",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			if err := inv.allowInCI("ci revoke", allowCI); err != nil {
				return err
			}
			if all == (len(args) == 1) {
				return usageError{errors.New("give the date of the keys to revoke (see `local-deploy ci list`), or --all")}
			}
			date := ""
			if len(args) == 1 {
				date = args[0]
			}
			s, err := inv.site(c.Context(), nil)
			if err != nil {
				return err
			}
			return inv.remote(c.Context(), s, func(d deploy.Deps) error {
				removed, err := deploy.RevokeCIKeys(c.Context(), d, s, date)
				if err != nil {
					return err
				}
				inv.ciReport = &ciReport{Removed: removed}
				d.Console.Successf("Removed %d CI deploy key(s) of %s; pipelines using them can no longer connect", len(removed), s.Config.Domain)
				return nil
			})
		},
	}
	c.Flags().BoolVar(&all, "all", false, "remove every CI key of the site")
	c.Flags().BoolVar(&allowCI, "allow-ci", false, "run in CI, which ci commands refuse by default")
	return c
}

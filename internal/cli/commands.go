package cli

import (
	"errors"
	"fmt"
	"regexp"
	"runtime/debug"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/deploy"
	"github.com/geneowak/local-deploy/internal/drivers"
	"github.com/geneowak/local-deploy/internal/setup"
	"github.com/geneowak/local-deploy/internal/ui"
)

// version is the release version, set at build time with
// -ldflags "-X github.com/geneowak/local-deploy/internal/cli.version=v1.2.3".
var version string

// commit is the full commit ID of the release, set the same way as version. The workflows
// that `ci setup` writes pin the Action to it.
var commit string

func (a *App) newRoot() (*invocation, *cobra.Command) {
	inv := &invocation{App: a, ci: ciProvider(a.LookupEnv)}
	root := &cobra.Command{
		Use:   "local-deploy",
		Short: "Zero-downtime Docker Compose deploys from your machine to a server over SSH",
		Long: `local-deploy builds your app's Docker image locally, sends it to your server over SSH
and switches traffic to it with no downtime.

Each environment is one file in the project: .env.deploy.<env>, for example
.env.deploy.production. Choose it with -e <env>; with a single environment, -e is optional.
Never commit these files: they hold server details and secrets.`,
		SilenceUsage:      true,
		SilenceErrors:     true,
		PersistentPreRunE: func(c *cobra.Command, _ []string) error { return inv.start(c) },
		CompletionOptions: cobra.CompletionOptions{HiddenDefaultCmd: true},
	}
	root.SetIn(a.In)
	root.SetOut(a.Out)
	root.SetErr(a.Err)
	f := root.PersistentFlags()
	f.StringVarP(&inv.env, "env", "e", "", "environment: loads .env.deploy.<env>")
	f.StringVarP(&inv.configFile, "config", "c", "", "env file to load instead of .env.deploy.<env>")
	f.BoolVarP(&inv.verbose, "verbose", "v", false, "stream docker build output")
	f.StringVarP(&inv.output, "output", "o", "text", "text, or json: a result object on stdout when the command ends")
	f.BoolVar(&inv.noTTY, "no-tty", inv.ci != "", "never prompt; plain output (default in CI)")
	// Pipelines queue behind each other; people at a terminal would rather know at once.
	lockWait := time.Duration(0)
	if inv.ci != "" {
		lockWait = 10 * time.Minute
	}
	f.DurationVar(&inv.lockTimeout, "lock-timeout", lockWait, "wait this long for another operation on the site to finish (10m in CI)")

	root.AddGroup(&cobra.Group{ID: "project", Title: "Project:"}, &cobra.Group{ID: "server", Title: "Server:"})
	for _, c := range []*cobra.Command{inv.setupCmd(), inv.driversCmd()} {
		c.GroupID = "project"
		root.AddCommand(c)
	}
	for _, c := range []*cobra.Command{
		inv.checkCmd(), inv.initCmd(), inv.deployCmd(), inv.statusCmd(), inv.rollbackCmd(),
		inv.sslCmd(), inv.logsCmd(), inv.destroyCmd(), inv.cleanupCmd(), inv.ciCmd(),
	} {
		c.GroupID = "server"
		root.AddCommand(c)
	}
	root.AddCommand(inv.versionCmd(), inv.upgradeCmd())
	return inv, root
}

func (inv *invocation) setupCmd() *cobra.Command {
	var opts setup.Options
	c := &cobra.Command{
		Use:       "setup <app>",
		Short:     "Add a Dockerfile, compose file and .env.deploy.example for an app driver",
		Args:      cobra.ExactArgs(1),
		ValidArgs: drivers.Names(),
		RunE: func(c *cobra.Command, args []string) error {
			d, ok := drivers.Lookup(args[0])
			if !ok {
				return usageError{ui.WithHint(fmt.Errorf("unknown app driver %q", args[0]), "run `local-deploy drivers` to list the drivers")}
			}
			dir := inv.Dir
			if dir == "" {
				dir = "."
			}
			opts.Driver, opts.ProjectDir = d, dir
			opts.ConfirmOverwrite = func(conflicts []string) (bool, error) {
				fmt.Fprintf(inv.Err, "These files exist and will be replaced:\n  %s\n", strings.Join(conflicts, "\n  "))
				return inv.prompt.Confirm("Replace them?")
			}
			res, err := setup.Run(opts)
			if err != nil {
				return err
			}
			for _, f := range res.WrittenFiles {
				fmt.Fprintf(inv.Out, "created %s\n", f)
			}
			if res.GitignoreUpdated {
				fmt.Fprintln(inv.Out, "updated .gitignore to keep .env.deploy.* files out of git")
			}
			fmt.Fprintf(inv.Out, "\nNext: copy %[1]sexample to %[1]sproduction, fill it in, then run `local-deploy check`.\n", config.EnvFilePrefix)
			return nil
		},
	}
	c.Flags().BoolVar(&opts.Force, "force", false, "replace existing files (after confirming)")
	c.Flags().BoolVar(&opts.WithNginx, "with-nginx", false, "also copy the nginx templates to .deploy/nginx for editing")
	return c
}

func (inv *invocation) driversCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "drivers",
		Short: "List the app drivers",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			w := tabwriter.NewWriter(inv.Out, 0, 4, 2, ' ', 0)
			for _, d := range drivers.Builtin {
				fmt.Fprintf(w, "%s\t%s\n", d.Name, d.Description)
			}
			return w.Flush()
		},
	}
}

func (inv *invocation) versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the version",
		Args:  cobra.NoArgs,
		Run: func(*cobra.Command, []string) {
			info, _ := debug.ReadBuildInfo()
			fmt.Fprintln(inv.Out, versionString(info))
		},
	}
}

// releaseTag matches release versions such as v0.1.0 or v1.2.0-rc.1. It does not match the
// pseudo-versions Go gives untagged commits (v0.0.0-20261222101500-1a2b3c4d5e6f), whose
// suffix has a second "-", nor "+dirty" builds.
var releaseTag = regexp.MustCompile(`^v\d+\.\d+\.\d+(-[0-9A-Za-z.]+)?$`)

// releaseVersion is the release this binary was built from: the version set at build time,
// or the module version of `go install …@v0.1.0`. It is "" for a development build.
func releaseVersion(info *debug.BuildInfo) string {
	v := version
	if v == "" && info != nil {
		v = info.Main.Version
	}
	if !releaseTag.MatchString(v) {
		return ""
	}
	return v
}

// versionString describes the build: the release version, or the module version for
// `go install` builds, plus the VCS revision when known.
func versionString(info *debug.BuildInfo) string {
	v, rev, dirty := version, "", false
	if info != nil {
		if v == "" {
			v = info.Main.Version
		}
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				dirty = s.Value == "true"
			}
		}
	}
	if v == "" || v == "(devel)" {
		v = "dev"
	}
	out := "local-deploy " + v
	if rev = rev[:min(12, len(rev))]; rev != "" && !strings.Contains(v, rev) { // pseudo-versions already name it
		out += " (" + rev
		if dirty {
			out += ", modified"
		}
		out += ")"
	}
	return out
}

func (inv *invocation) checkCmd() *cobra.Command {
	var opts deploy.CheckOptions
	c := &cobra.Command{
		Use:   "check",
		Short: "Validate the project and check the server, changing nothing",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			s, err := inv.site(c.Context(), overrides(c, map[string]string{"platform": "DEPLOY_PLATFORM"}))
			if err != nil {
				return err
			}
			return inv.remote(c.Context(), s, func(d deploy.Deps) error { return deploy.Check(c.Context(), d, s, opts) })
		},
	}
	c.Flags().String("platform", "", "build platform: auto, linux/amd64, linux/arm64 or linux/arm/v7")
	c.Flags().BoolVar(&opts.AllowPublicPorts, "allow-public-ports", false, "allow backing services to publish ports beyond 127.0.0.1")
	return c
}

func (inv *invocation) initCmd() *cobra.Command {
	var opts deploy.InitOptions
	var allowCI bool
	c := &cobra.Command{
		Use:   "init",
		Short: "Prepare the server: Docker, nginx, Certbot, firewall and the site directory",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			if err := inv.allowInCI("init", allowCI); err != nil {
				return err
			}
			s, err := inv.site(c.Context(), overrides(c, map[string]string{"ufw": "DEPLOY_UFW"}))
			if err != nil {
				return err
			}
			return inv.remote(c.Context(), s, func(d deploy.Deps) error { return deploy.Init(c.Context(), d, s, opts) })
		},
	}
	c.Flags().BoolVar(&opts.Force, "force", false, "do not ask for confirmation")
	c.Flags().Bool("ufw", true, "enable the UFW firewall, allowing SSH, 80 and 443 (--ufw=false to skip)")
	c.Flags().BoolVar(&opts.NoHelper, "no-helper", false, "do not install the privileged helper; deploys then need sudo (DEPLOY_PRIVILEGE=sudo)")
	c.Flags().BoolVar(&allowCI, "allow-ci", false, "run in CI, which init refuses by default")
	return c
}

func (inv *invocation) deployCmd() *cobra.Command {
	var opts deploy.DeployOptions
	c := &cobra.Command{
		Use:   "deploy",
		Short: "Build, ship and switch traffic to a new release",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			s, err := inv.site(c.Context(), overrides(c, map[string]string{
				"platform":      "DEPLOY_PLATFORM",
				"transfer":      "DEPLOY_TRANSFER_MODE",
				"ssl-email":     "DEPLOY_SSL_EMAIL",
				"keep-releases": "DEPLOY_KEEP_RELEASES",
			}))
			if err != nil {
				return err
			}
			opts.Verbose = inv.verbose
			return inv.remote(c.Context(), s, func(d deploy.Deps) error {
				var err error
				inv.live, err = deploy.Deploy(c.Context(), d, s, opts)
				return err
			})
		},
	}
	c.Flags().BoolVar(&opts.Force, "force", false, "do not ask for confirmation")
	c.Flags().String("platform", "", "build platform: auto, linux/amd64, linux/arm64 or linux/arm/v7")
	c.Flags().String("transfer", "", "image transfer: stream or file (resumable)")
	c.Flags().BoolVar(&opts.SetupSSL, "setup-ssl", false, "enable HTTPS after the deploy")
	c.Flags().String("ssl-email", "", "Let's Encrypt account email")
	c.Flags().BoolVar(&opts.AllowPublicPorts, "allow-public-ports", false, "allow backing services to publish ports beyond 127.0.0.1")
	c.Flags().BoolVar(&opts.RecreateBacking, "recreate-backing", false, "recreate backing services whose configuration changed (restarts them)")
	c.Flags().Int("keep-releases", config.DefaultKeepReleases, "number of release images to keep on the server")
	c.Flags().StringArrayVar(&opts.CacheFrom, "cache-from", nil, "build cache source, passed to docker build; for example type=gha (repeatable)")
	c.Flags().StringArrayVar(&opts.CacheTo, "cache-to", nil, "build cache destination, passed to docker build; for example type=gha,mode=max (repeatable)")
	return c
}

func (inv *invocation) statusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show the live release, slot health, containers and certificate",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			s, err := inv.site(c.Context(), nil)
			if err != nil {
				return err
			}
			return inv.remote(c.Context(), s, func(d deploy.Deps) error {
				r, err := deploy.Status(c.Context(), d, s)
				if err != nil {
					return err
				}
				if inv.output == "json" {
					inv.status = r
					return nil
				}
				_, err = fmt.Fprintln(inv.Out, ui.NewConsole(inv.Out, inv.noTTY).RenderCard(s.Config.Domain, r.Text()))
				return err
			})
		},
	}
}

func (inv *invocation) rollbackCmd() *cobra.Command {
	var force bool
	c := &cobra.Command{
		Use:   "rollback",
		Short: "Move traffic back to the previous release, if the app driver allows it",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			s, err := inv.site(c.Context(), nil)
			if err != nil {
				return err
			}
			// Decide before connecting, so a refused rollback fails without touching the server.
			decision, err := deploy.EvaluateRollback(s.Driver, s.Config.DisableRollback, force)
			if err != nil {
				return err
			}
			return inv.remote(c.Context(), s, func(d deploy.Deps) error {
				var err error
				inv.live, err = deploy.Rollback(c.Context(), d, s, decision)
				return err
			})
		},
	}
	c.Flags().BoolVar(&force, "force", false, "do not ask for confirmation; required for app drivers that guard rollback")
	return c
}

func (inv *invocation) sslCmd() *cobra.Command {
	var opts deploy.SSLOptions
	var allowCI bool
	c := &cobra.Command{
		Use:   "ssl",
		Short: "Get a Let's Encrypt certificate and serve the site over HTTPS",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			if err := inv.allowInCI("ssl", allowCI); err != nil {
				return err
			}
			s, err := inv.site(c.Context(), overrides(c, map[string]string{"email": "DEPLOY_SSL_EMAIL"}))
			if err != nil {
				return err
			}
			return inv.remote(c.Context(), s, func(d deploy.Deps) error { return deploy.SSL(c.Context(), d, s, opts) })
		},
	}
	c.Flags().BoolVar(&opts.Force, "force", false, "do not ask for confirmation")
	c.Flags().String("email", "", "Let's Encrypt account email")
	c.Flags().BoolVar(&allowCI, "allow-ci", false, "run in CI, which ssl refuses by default")
	return c
}

func (inv *invocation) logsCmd() *cobra.Command {
	var opts deploy.LogsOptions
	c := &cobra.Command{
		Use:   "logs",
		Short: "Show container logs from the server",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			if opts.Tail < 0 {
				return usageError{errors.New("--tail must not be negative")}
			}
			if opts.All && opts.Service != "" {
				return usageError{errors.New("pass --service or --all, not both")}
			}
			s, err := inv.site(c.Context(), nil)
			if err != nil {
				return err
			}
			opts.Stdout, opts.Stderr = inv.Out, inv.Err
			return inv.remote(c.Context(), s, func(d deploy.Deps) error { return deploy.Logs(c.Context(), d, s, opts) })
		},
	}
	c.Flags().BoolVarP(&opts.Follow, "follow", "f", false, "keep streaming new lines")
	c.Flags().IntVar(&opts.Tail, "tail", 100, "number of recent lines per container")
	c.Flags().StringVar(&opts.Service, "service", "", "compose service to show, such as redis or queue (default: the live slot)")
	c.Flags().BoolVar(&opts.All, "all", false, "show every service")
	return c
}

func (inv *invocation) destroyCmd() *cobra.Command {
	var opts deploy.DestroyOptions
	c := &cobra.Command{
		Use:   "destroy",
		Short: "Take the site offline, keeping its data, so that deploy can restore it",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			s, err := inv.site(c.Context(), nil)
			if err != nil {
				return err
			}
			if err := inv.confirmDomainInCI("destroy", s, opts.ConfirmDomain); err != nil {
				return err
			}
			return inv.remote(c.Context(), s, func(d deploy.Deps) error { return deploy.Destroy(c.Context(), d, s, opts) })
		},
	}
	c.Flags().BoolVar(&opts.Force, "force", false, "do not ask to type the domain")
	c.Flags().StringVar(&opts.ConfirmDomain, "confirm-domain", "", "the site's domain, instead of typing it; required in CI")
	return c
}

func (inv *invocation) cleanupCmd() *cobra.Command {
	var opts deploy.CleanupOptions
	c := &cobra.Command{
		Use:   "cleanup",
		Short: "After destroy, permanently delete the site's volumes, data and certificates",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			s, err := inv.site(c.Context(), nil)
			if err != nil {
				return err
			}
			if err := inv.confirmDomainInCI("cleanup", s, opts.ConfirmDomain); err != nil {
				return err
			}
			if inv.ci != "" && !s.Config.AllowCICleanup {
				return deploy.Refused(ui.WithHint(errors.New("`cleanup` deletes the site's data and does not run in CI by default"),
					"set DEPLOY_ALLOW_CI_CLEANUP=true in the env file, or run it from your machine"))
			}
			return inv.remote(c.Context(), s, func(d deploy.Deps) error { return deploy.Cleanup(c.Context(), d, s, opts) })
		},
	}
	c.Flags().BoolVar(&opts.Force, "force", false, "do not ask to type the domain")
	c.Flags().StringVar(&opts.ConfirmDomain, "confirm-domain", "", "the site's domain, instead of typing it; required in CI")
	return c
}

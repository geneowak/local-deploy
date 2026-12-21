package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/drivers"
	_ "github.com/geneowak/local-deploy/internal/drivers/go"
	_ "github.com/geneowak/local-deploy/internal/drivers/laravel"
	_ "github.com/geneowak/local-deploy/internal/drivers/spa"
)

var (
	Version   = "dev"
	Commit    = "none"
	BuildDate = "unknown"
)

// GlobalOptions holds root-level CLI flags and stdio streams shared across all <app-type> subcommands.
type GlobalOptions struct {
	Env        string
	ConfigPath string
	Verbose    bool
	NoTTY      bool
	ProjectDir string
	In         io.Reader
	Out        io.Writer
	ErrOut     io.Writer
}

// Stdin returns the configured input reader or os.Stdin.
func (g *GlobalOptions) Stdin() io.Reader {
	if g.In != nil {
		return g.In
	}
	return os.Stdin
}

// Stdout returns the configured output writer or os.Stdout.
func (g *GlobalOptions) Stdout() io.Writer {
	if g.Out != nil {
		return g.Out
	}
	return os.Stdout
}

// Stderr returns the configured error writer or os.Stderr.
func (g *GlobalOptions) Stderr() io.Writer {
	if g.ErrOut != nil {
		return g.ErrOut
	}
	return os.Stderr
}

// ResolveProjectDir returns the configured project directory or os.Getwd().
func (g *GlobalOptions) ResolveProjectDir() (string, error) {
	if g.ProjectDir != "" {
		return g.ProjectDir, nil
	}
	return os.Getwd()
}

// overrides are the command-line flags that adjust a loaded config.
type overrides struct {
	Platform         string
	TransferMode     string
	SSLEmail         string
	KeepReleases     *int
	UFW              *bool
	AllowPublicPorts bool
	Force            bool
	SetupSSL         bool
}

func (o overrides) settings() map[string]string {
	m := map[string]string{
		"DEPLOY_PLATFORM":      o.Platform,
		"DEPLOY_TRANSFER_MODE": o.TransferMode,
		"DEPLOY_SSL_EMAIL":     o.SSLEmail,
	}
	if o.KeepReleases != nil {
		m["DEPLOY_KEEP_RELEASES"] = strconv.Itoa(*o.KeepReleases)
	}
	if o.UFW != nil {
		m["DEPLOY_UFW"] = strconv.FormatBool(*o.UFW)
	}
	return m
}

// LoadDeployConfig loads and validates the target env file for the given driver and CLI overrides.
func (g *GlobalOptions) LoadDeployConfig(driver drivers.AppDriver, o overrides) (*config.Config, map[string]string, string, error) {
	projectDir, err := g.ResolveProjectDir()
	if err != nil {
		return nil, nil, "", fmt.Errorf("resolve working directory: %w", err)
	}
	envPath, err := config.ResolvePath(projectDir, g.Env, g.ConfigPath)
	if err != nil {
		return nil, nil, "", err
	}
	settings := o.settings()
	settings["DEPLOY_APP"] = driver.Name() // the app type still comes from the command in this CLI version
	f, err := config.Load(context.Background(), envPath, config.Options{Defaults: driver.Defaults(), Overrides: settings})
	if err != nil {
		return nil, nil, "", err
	}
	for _, w := range f.Warnings {
		fmt.Fprintln(g.Stderr(), "warning:", w)
	}
	f.Config.AllowPublicPorts, f.Config.Force, f.Config.SetupSSL = o.AllowPublicPorts, o.Force, o.SetupSSL
	return f.Config, f.AppEnv, projectDir, nil
}

// ExecuteContext runs the default root CLI command tree with context cancellation support.
func ExecuteContext(ctx context.Context) error {
	root := NewRootCommand(nil, DefaultHandlers())
	return root.ExecuteContext(ctx)
}

// NewRootCommand constructs a fresh Cobra command tree for all registered AppDrivers.
// Accepting GlobalOptions and CommandHandlers makes CLI flag parsing and routing 100% unit-testable.
func NewRootCommand(opts *GlobalOptions, handlers CommandHandlers) *cobra.Command {
	if opts == nil {
		opts = &GlobalOptions{}
	}

	rootCmd := &cobra.Command{
		Use:           "local-deploy",
		Short:         "Agentless zero-downtime Docker Compose deployments over SSH",
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRun: func(c *cobra.Command, _ []string) {
			if opts.In == nil {
				opts.In = c.InOrStdin()
			}
			if opts.Out == nil {
				opts.Out = c.OutOrStdout()
			}
			if opts.ErrOut == nil {
				opts.ErrOut = c.ErrOrStderr()
			}
		},
	}

	defaultNoTTY := opts.NoTTY || os.Getenv("CI") == "true"
	pflags := rootCmd.PersistentFlags()
	pflags.StringVarP(&opts.Env, "env", "e", "", "Environment name loading .env.deploy.<env> (defaults to .env.deploy)")
	pflags.StringVarP(&opts.ConfigPath, "config", "c", "", "Explicit path to deploy env file (overrides --env)")
	pflags.BoolVarP(&opts.Verbose, "verbose", "v", false, "Stream verbose underlying build and SSH command output")
	pflags.BoolVar(&opts.NoTTY, "no-tty", defaultNoTTY, "Disable interactive TUI animations")

	rootCmd.AddCommand(&cobra.Command{
		Use:   "version",
		Short: "Print local-deploy version and build metadata",
		Args:  cobra.NoArgs,
		Run: func(c *cobra.Command, _ []string) {
			fmt.Fprintf(c.OutOrStdout(), "local-deploy %s (commit: %s, built: %s)\n", Version, Commit, BuildDate)
		},
	})

	for _, drv := range drivers.All() {
		rootCmd.AddCommand(buildAppCommand(drv, opts, handlers))
	}

	return rootCmd
}

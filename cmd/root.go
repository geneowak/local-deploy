package cmd

import (
	"context"
	"fmt"
	"io"
	"os"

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

// LoadDeployConfig loads and validates the target .env.deploy file for the given driver and CLI overrides.
func (g *GlobalOptions) LoadDeployConfig(driver drivers.AppDriver, overrides config.CLIOverrides) (*config.Config, map[string]string, string, error) {
	projectDir, err := g.ResolveProjectDir()
	if err != nil {
		return nil, nil, "", fmt.Errorf("resolve working directory: %w", err)
	}
	envPath := config.ResolveEnvFilePath(projectDir, g.Env, g.ConfigPath)
	cfg, appEnv, err := config.LoadFile(envPath, driver.Defaults(), overrides)
	if err != nil {
		return nil, nil, "", err
	}
	return cfg, appEnv, projectDir, nil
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

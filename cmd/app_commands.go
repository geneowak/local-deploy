package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/drivers"
	"github.com/geneowak/local-deploy/internal/setup"
	"github.com/geneowak/local-deploy/internal/ui"
)

type SetupFlags struct {
	Force     bool
	WithNginx bool
}

type StatusFlags struct {
	JSON bool
}

type LogsFlags struct {
	Follow  bool
	Tail    int
	Service string
	All     bool
}

// CommandHandlers decouples Cobra flag binding and pre-checks from concrete command implementations
// introduced across Phases 2–6.
type CommandHandlers struct {
	Setup    func(ctx context.Context, drv drivers.AppDriver, global *GlobalOptions, flags SetupFlags) error
	Check    func(ctx context.Context, drv drivers.AppDriver, global *GlobalOptions, cfg *config.Config, appEnv map[string]string, projectDir string) error
	Init     func(ctx context.Context, drv drivers.AppDriver, global *GlobalOptions, cfg *config.Config, appEnv map[string]string, projectDir string) error
	Deploy   func(ctx context.Context, drv drivers.AppDriver, global *GlobalOptions, cfg *config.Config, appEnv map[string]string, projectDir string) error
	Status   func(ctx context.Context, drv drivers.AppDriver, global *GlobalOptions, cfg *config.Config, flags StatusFlags) error
	Rollback func(ctx context.Context, drv drivers.AppDriver, global *GlobalOptions, cfg *config.Config, decision drivers.RollbackDecision) error
	SSL      func(ctx context.Context, drv drivers.AppDriver, global *GlobalOptions, cfg *config.Config) error
	Logs     func(ctx context.Context, drv drivers.AppDriver, global *GlobalOptions, cfg *config.Config, flags LogsFlags) error
	Destroy  func(ctx context.Context, drv drivers.AppDriver, global *GlobalOptions, cfg *config.Config) error
	Cleanup  func(ctx context.Context, drv drivers.AppDriver, global *GlobalOptions, cfg *config.Config) error
}

// DefaultHandlers returns the production handler table (wired progressively across Phases 2–6).
func DefaultHandlers() CommandHandlers {
	notImplemented := func(name string) error {
		return fmt.Errorf("subcommand %q is scheduled for a subsequent implementation phase", name)
	}
	return CommandHandlers{
		Setup: runDefaultSetup,
		Check: func(_ context.Context, _ drivers.AppDriver, _ *GlobalOptions, _ *config.Config, _ map[string]string, _ string) error {
			return notImplemented("check")
		},
		Init: func(_ context.Context, _ drivers.AppDriver, _ *GlobalOptions, _ *config.Config, _ map[string]string, _ string) error {
			return notImplemented("init")
		},
		Deploy: func(_ context.Context, _ drivers.AppDriver, _ *GlobalOptions, _ *config.Config, _ map[string]string, _ string) error {
			return notImplemented("deploy")
		},
		Status: func(_ context.Context, _ drivers.AppDriver, _ *GlobalOptions, _ *config.Config, _ StatusFlags) error {
			return notImplemented("status")
		},
		Rollback: func(_ context.Context, _ drivers.AppDriver, _ *GlobalOptions, _ *config.Config, _ drivers.RollbackDecision) error {
			return notImplemented("rollback")
		},
		SSL: func(_ context.Context, _ drivers.AppDriver, _ *GlobalOptions, _ *config.Config) error {
			return notImplemented("ssl")
		},
		Logs: func(_ context.Context, _ drivers.AppDriver, _ *GlobalOptions, _ *config.Config, _ LogsFlags) error {
			return notImplemented("logs")
		},
		Destroy: func(_ context.Context, _ drivers.AppDriver, _ *GlobalOptions, _ *config.Config) error {
			return notImplemented("destroy")
		},
		Cleanup: func(_ context.Context, _ drivers.AppDriver, _ *GlobalOptions, _ *config.Config) error {
			return notImplemented("cleanup")
		},
	}
}

func buildAppCommand(drv drivers.AppDriver, global *GlobalOptions, h CommandHandlers) *cobra.Command {
	appCmd := &cobra.Command{
		Use:   drv.Name(),
		Short: drv.Description(),
	}

	appCmd.AddCommand(
		newSetupCmd(drv, global, h),
		newCheckCmd(drv, global, h),
		newInitCmd(drv, global, h),
		newDeployCmd(drv, global, h),
		newStatusCmd(drv, global, h),
		newRollbackCmd(drv, global, h),
		newSSLCmd(drv, global, h),
		newLogsCmd(drv, global, h),
		newDestroyCmd(drv, global, h),
		newCleanupCmd(drv, global, h),
	)

	return appCmd
}

func newSetupCmd(drv drivers.AppDriver, global *GlobalOptions, h CommandHandlers) *cobra.Command {
	var flags SetupFlags
	cmd := &cobra.Command{
		Use:   "setup",
		Short: fmt.Sprintf("Scaffold reference Dockerfile, Compose, and .env.deploy.example for %s", drv.Name()),
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return h.Setup(c.Context(), drv, global, flags)
		},
	}
	cmd.Flags().BoolVar(&flags.Force, "force", false, "Prompt to overwrite conflicting files instead of aborting")
	cmd.Flags().BoolVar(&flags.WithNginx, "with-nginx", false, "Also scaffold editable host Nginx templates into .deploy/nginx/")
	return cmd
}

func newCheckCmd(drv drivers.AppDriver, global *GlobalOptions, h CommandHandlers) *cobra.Command {
	var platform string
	var allowPublicPorts bool
	cmd := &cobra.Command{
		Use:   "check",
		Short: "Run read-only pre-flight audit of local files, build args, Compose ports, and remote host",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			cfg, appEnv, projectDir, err := global.LoadDeployConfig(drv, config.CLIOverrides{
				Platform:         platform,
				AllowPublicPorts: allowPublicPorts,
			})
			if err != nil {
				return err
			}
			return h.Check(c.Context(), drv, global, cfg, appEnv, projectDir)
		},
	}
	cmd.Flags().StringVar(&platform, "platform", "", "Override target Docker platform (e.g. auto, linux/amd64, linux/arm64)")
	cmd.Flags().BoolVar(&allowPublicPorts, "allow-public-ports", false, "Allow non-127.0.0.1 host port bindings on backing services")
	return cmd
}

func newInitCmd(drv drivers.AppDriver, global *GlobalOptions, h CommandHandlers) *cobra.Command {
	var force bool
	var enableUFW bool
	var disableUFW bool
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Provision server idempotently (Docker, Nginx, Certbot, UFW, ports, and initial site)",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			ufwSet := c.Flags().Changed("ufw")
			noUFWSet := c.Flags().Changed("no-ufw")
			if ufwSet && noUFWSet {
				return errors.New("cannot pass both --ufw and --no-ufw")
			}
			var ufwOverride *bool
			if ufwSet {
				ufwOverride = &enableUFW
			} else if noUFWSet {
				val := !disableUFW
				ufwOverride = &val
			}

			cfg, appEnv, projectDir, err := global.LoadDeployConfig(drv, config.CLIOverrides{
				Force: force,
				UFW:   ufwOverride,
			})
			if err != nil {
				return err
			}
			return h.Init(c.Context(), drv, global, cfg, appEnv, projectDir)
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "Skip interactive confirmation prompt")
	cmd.Flags().BoolVar(&enableUFW, "ufw", true, "Configure UFW firewall rules (22/80/443)")
	cmd.Flags().BoolVar(&disableUFW, "no-ufw", false, "Skip UFW configuration (for Cloud Security Groups)")
	return cmd
}

func newDeployCmd(drv drivers.AppDriver, global *GlobalOptions, h CommandHandlers) *cobra.Command {
	var (
		force            bool
		platform         string
		transfer         string
		setupSSL         bool
		sslEmail         string
		allowPublicPorts bool
		keepReleases     int
	)
	cmd := &cobra.Command{
		Use:   "deploy",
		Short: "Build image locally, stream over SSH, verify health, and switch blue-green traffic",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			var keepPtr *int
			if c.Flags().Changed("keep-releases") {
				keepPtr = &keepReleases
			}
			cfg, appEnv, projectDir, err := global.LoadDeployConfig(drv, config.CLIOverrides{
				Force:            force,
				Platform:         platform,
				TransferMode:     transfer,
				SetupSSL:         setupSSL,
				SSLEmail:         sslEmail,
				AllowPublicPorts: allowPublicPorts,
				KeepReleases:     keepPtr,
			})
			if err != nil {
				return err
			}
			return h.Deploy(c.Context(), drv, global, cfg, appEnv, projectDir)
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "Skip interactive confirmation prompt")
	cmd.Flags().StringVar(&platform, "platform", "", "Override target Docker platform (auto, linux/amd64, linux/arm64)")
	cmd.Flags().StringVar(&transfer, "transfer", "", "Image transfer mode: stream or file")
	cmd.Flags().BoolVar(&setupSSL, "setup-ssl", false, "Provision Let's Encrypt HTTPS after successful deploy")
	cmd.Flags().StringVar(&sslEmail, "ssl-email", "", "Override Let's Encrypt notification email")
	cmd.Flags().BoolVar(&allowPublicPorts, "allow-public-ports", false, "Allow non-127.0.0.1 host port bindings on backing services")
	cmd.Flags().IntVar(&keepReleases, "keep-releases", config.DefaultKeepReleases, "Number of recent app image tags to retain")
	return cmd
}

func newStatusCmd(drv drivers.AppDriver, global *GlobalOptions, h CommandHandlers) *cobra.Command {
	var flags StatusFlags
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Inspect active blue/green slots, container health, Compose services, and SSL expiry",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			cfg, _, _, err := global.LoadDeployConfig(drv, config.CLIOverrides{})
			if err != nil {
				return err
			}
			return h.Status(c.Context(), drv, global, cfg, flags)
		},
	}
	cmd.Flags().BoolVar(&flags.JSON, "json", false, "Emit status report as structured JSON")
	return cmd
}

func newRollbackCmd(drv drivers.AppDriver, global *GlobalOptions, h CommandHandlers) *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "rollback",
		Short: "Revert traffic to the previous slot (subject to driver migration-safety policy)",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			// Check unconditional driver rollback blocks (e.g. Laravel) even before requiring SSH/config if possible,
			// while still loading config when present so guarded drivers inspect DEPLOY_DISABLE_ROLLBACK.
			if mode, _ := drv.RollbackPolicy(); mode == drivers.RollbackForbidden {
				_, err := drivers.EvaluateRollback(drv, &config.Config{Force: force})
				return err
			}

			cfg, _, _, err := global.LoadDeployConfig(drv, config.CLIOverrides{Force: force})
			if err != nil {
				return err
			}
			decision, err := drivers.EvaluateRollback(drv, cfg)
			if err != nil {
				return err
			}
			return h.Rollback(c.Context(), drv, global, cfg, decision)
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "Acknowledge rollback confirmation (required alongside DEPLOY_DISABLE_ROLLBACK=false for guarded drivers)")
	return cmd
}

func newSSLCmd(drv drivers.AppDriver, global *GlobalOptions, h CommandHandlers) *cobra.Command {
	var force bool
	var email string
	cmd := &cobra.Command{
		Use:   "ssl",
		Short: "Provision Let's Encrypt TLS certificate and switch Nginx site to HTTPS",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			cfg, _, _, err := global.LoadDeployConfig(drv, config.CLIOverrides{
				Force:    force,
				SSLEmail: email,
			})
			if err != nil {
				return err
			}
			return h.SSL(c.Context(), drv, global, cfg)
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "Skip interactive confirmation prompt")
	cmd.Flags().StringVar(&email, "email", "", "Override Let's Encrypt registration email")
	return cmd
}

func newLogsCmd(drv drivers.AppDriver, global *GlobalOptions, h CommandHandlers) *cobra.Command {
	var flags LogsFlags
	cmd := &cobra.Command{
		Use:   "logs",
		Short: "Stream remote container logs over SSH",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			if flags.Service != "" && flags.All {
				return errors.New("cannot pass both --service and --all")
			}
			if flags.Tail < 0 {
				return errors.New("--tail must be >= 0")
			}
			cfg, _, _, err := global.LoadDeployConfig(drv, config.CLIOverrides{})
			if err != nil {
				return err
			}
			return h.Logs(c.Context(), drv, global, cfg, flags)
		},
	}
	cmd.Flags().BoolVarP(&flags.Follow, "follow", "f", false, "Follow log output continuously")
	cmd.Flags().IntVar(&flags.Tail, "tail", 100, "Number of trailing log lines to show")
	cmd.Flags().StringVar(&flags.Service, "service", "", "Target a specific backing/sidecar service (e.g. redis, queue)")
	cmd.Flags().BoolVar(&flags.All, "all", false, "Stream logs across all Compose services")
	return cmd
}

func newDestroyCmd(drv drivers.AppDriver, global *GlobalOptions, h CommandHandlers) *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "destroy",
		Short: "Recoverable teardown: remove containers, app images, and active Nginx configs while keeping volumes and SSL",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			cfg, _, _, err := global.LoadDeployConfig(drv, config.CLIOverrides{Force: force})
			if err != nil {
				return err
			}
			return h.Destroy(c.Context(), drv, global, cfg)
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "Bypass interactive typed-domain confirmation (CI use only)")
	return cmd
}

func newCleanupCmd(drv drivers.AppDriver, global *GlobalOptions, h CommandHandlers) *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "cleanup",
		Short: "Permanent purge (must run after destroy): delete Docker volumes, SSL certs, and deployment files",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			cfg, _, _, err := global.LoadDeployConfig(drv, config.CLIOverrides{Force: force})
			if err != nil {
				return err
			}
			return h.Cleanup(c.Context(), drv, global, cfg)
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "Bypass interactive typed-domain confirmation (CI use only)")
	return cmd
}

func runDefaultSetup(_ context.Context, drv drivers.AppDriver, global *GlobalOptions, flags SetupFlags) error {
	projectDir, err := global.ResolveProjectDir()
	if err != nil {
		return fmt.Errorf("resolve working directory: %w", err)
	}

	out := global.Stdout()
	in := global.Stdin()

	res, err := setup.Run(setup.Options{
		Driver:     drv,
		ProjectDir: projectDir,
		Force:      flags.Force,
		WithNginx:  flags.WithNginx,
		ConfirmOverwrite: func(conflicts []string) (bool, error) {
			if global.NoTTY {
				return false, errors.New("cannot prompt to overwrite existing files when --no-tty / CI mode is active")
			}
			fmt.Fprintf(out, "Existing file(s) will be overwritten:\n  - %s\n", strings.Join(conflicts, "\n  - "))
			return ui.ConfirmYesNo(in, out, "Overwrite existing files?")
		},
	})
	if err != nil {
		return err
	}

	fmt.Fprintf(out, "Scaffolded %d %s deployment file(s):\n", len(res.WrittenFiles), drv.Name())
	for _, f := range res.WrittenFiles {
		fmt.Fprintf(out, "  + %s\n", f)
	}
	if res.GitignoreUpdated {
		fmt.Fprintln(out, "Updated .gitignore with .env.deploy* protection rules.")
	}
	return nil
}

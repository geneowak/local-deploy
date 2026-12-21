package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/driver"
	"github.com/geneowak/local-deploy/internal/proxy"
	"github.com/geneowak/local-deploy/internal/transport"
	"github.com/geneowak/local-deploy/internal/ui"
)

// RollbackOptions configures `local-deploy <app> rollback`.
type RollbackOptions struct {
	Driver     *driver.Driver
	Config     *config.Config
	ProjectDir string // for .deploy/nginx overrides
	Client     HostClient
	Proxy      proxy.Proxy
	Console    *ui.Console
	In         io.Reader
	NoTTY      bool
}

// RunRollback enforces the driver's migration-safety rollback policy and, when permitted,
// performs a zero-downtime revert to the previous slot and syncs any ${APP_IMAGE} sidecars.
func RunRollback(ctx context.Context, opts RollbackOptions) error {
	decision, err := EvaluateRollback(opts.Driver, opts.Config.DisableRollback, opts.Config.Force)
	if err != nil {
		return err
	}

	con := opts.Console
	if con == nil {
		con = ui.NewConsole(nil, true)
	}
	revProxy := opts.Proxy
	if revProxy == nil {
		revProxy = proxy.NewNginx(opts.Client)
	}

	if decision.ConfirmMigration {
		if opts.NoTTY {
			return errors.New("guarded rollback requires interactive confirmation of database migration risks and cannot run with --no-tty")
		}
		con.Warnf("%s", decision.MigrationWarning)
		ok, cErr := ui.ConfirmYesNo(opts.In, con.Writer(), "Proceed with rollback despite potential database migration incompatibility?")
		if cErr != nil {
			return cErr
		}
		if !ok {
			return ui.ErrAborted
		}
	} else if decision.ConfirmStandard {
		if opts.NoTTY {
			return errors.New("refusing interactive `rollback` prompt when --no-tty / CI mode is active; pass --force to confirm")
		}
		prompt := fmt.Sprintf("Roll back %s on %s to the previous release?", opts.Config.Domain, opts.Config.Host)
		ok, cErr := ui.ConfirmYesNo(opts.In, con.Writer(), prompt)
		if cErr != nil {
			return cErr
		}
		if !ok {
			return ui.ErrAborted
		}
	}

	appDir := opts.Config.AppDeployDir()
	lock, err := opts.Client.AcquireLock(ctx, path.Join(appDir, ".deploy.lock"))
	if err != nil {
		return err
	}
	defer lock.Release()

	state, err := LoadState(ctx, opts.Client, appDir)
	if err != nil {
		return err
	}
	if state == nil || state.Status != StatusActive {
		return fmt.Errorf("no active deployment found for %s to roll back", opts.Config.Domain)
	}
	if state.PreviousSlot == "" || state.PreviousImage == "" {
		return fmt.Errorf("no previous release recorded in state.json for %s; deploy forward instead", opts.Config.Domain)
	}

	targetSlot := state.PreviousSlot
	targetImage := state.PreviousImage
	targetPort := state.SlotPort(targetSlot)
	targetService := "app-" + targetSlot

	con.Stepf("Starting rollback slot %s (%s) on 127.0.0.1:%d", targetService, targetImage, targetPort)
	startCmd := fmt.Sprintf(
		"cd %s && APP_IMAGE=%s docker compose --env-file shared/.env --profile %s up -d --no-deps %s",
		transport.ShellQuote(appDir),
		transport.ShellQuote(targetImage),
		targetSlot,
		targetService,
	)
	if _, err := opts.Client.Run(ctx, startCmd); err != nil {
		return fmt.Errorf("start rollback slot %s: %w", targetService, err)
	}

	con.Stepf("Polling HTTP health on rollback slot (127.0.0.1:%d%s)", targetPort, opts.Config.HealthPath)
	latency, err := PollHealth(ctx, opts.Client.DialTCP, PollOptions{
		Port:         targetPort,
		Path:         opts.Config.HealthPath,
		InitialDelay: opts.Config.HealthInitialDelay,
		Interval:     opts.Config.HealthInterval,
		Timeout:      opts.Config.HealthTimeout,
	})
	if err != nil {
		stopCmd := fmt.Sprintf(
			"cd %s && APP_IMAGE=%s docker compose --env-file shared/.env --profile %s stop %s >/dev/null 2>&1 || true",
			transport.ShellQuote(appDir),
			transport.ShellQuote(targetImage),
			targetSlot,
			targetService,
		)
		_, _ = opts.Client.Run(context.Background(), stopCmd)
		return fmt.Errorf("rollback health check failed (live traffic untouched): %w", err)
	}
	con.Successf("Rollback slot %s healthy (%s)", targetSlot, latency.Round(time.Millisecond))

	con.Stepf("Switching %s upstream back to %s (port %d)", "nginx", targetSlot, targetPort)
	site := proxySite(opts.Config, Templates(opts.Driver, opts.Config, opts.ProjectDir), targetPort, state.SSLEnabled)
	if err := revProxy.SwitchUpstream(ctx, site); err != nil {
		return err
	}

	// Sync any Smart Hybrid Sidecars (`profiles: ["sidecars"]`) to the rollback image tag.
	composeYAML, exists, err := ReadRemoteFileIfExists(ctx, opts.Client, path.Join(appDir, "docker-compose.yml"))
	if err == nil && exists && strings.Contains(composeYAML, "- sidecars") {
		con.Stepf("Rolling back sidecar services to %s", targetImage)
		sidecarCmd := fmt.Sprintf(
			"cd %s && APP_IMAGE=%s docker compose --env-file shared/.env --profile sidecars up -d",
			transport.ShellQuote(appDir),
			transport.ShellQuote(targetImage),
		)
		if _, sErr := opts.Client.Run(ctx, sidecarCmd); sErr != nil {
			return fmt.Errorf("sync sidecars during rollback: %w", sErr)
		}
	}

	outgoingSlot := state.ActiveSlot
	outgoingImage := state.ActiveImage

	state.ActiveSlot = targetSlot
	state.ActiveImage = targetImage
	state.PreviousSlot = outgoingSlot
	state.PreviousImage = outgoingImage
	if err := SaveState(ctx, opts.Client, appDir, state); err != nil {
		return err
	}

	if outgoingSlot != "" && outgoingSlot != targetSlot {
		stopOutgoing := fmt.Sprintf(
			"cd %s && APP_IMAGE=%s docker compose --env-file shared/.env --profile %s stop app-%s >/dev/null 2>&1 || true",
			transport.ShellQuote(appDir),
			transport.ShellQuote(outgoingImage),
			outgoingSlot,
			outgoingSlot,
		)
		_, _ = opts.Client.Run(ctx, stopOutgoing)
	}

	con.Successf("Rollback complete: %s is now serving %s on slot %s", opts.Config.Domain, targetImage, targetSlot)
	return nil
}

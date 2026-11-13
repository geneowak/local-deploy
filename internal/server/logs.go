package server

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/transport"
)

// LogsOptions configures `local-deploy <app> logs`.
type LogsOptions struct {
	Config  *config.Config
	Client  HostClient
	Follow  bool
	Tail    int
	Service string
	All     bool
	Stdout  io.Writer
	Stderr  io.Writer
}

// RunLogs streams Docker Compose logs over SSH.
// Defaults to the currently active `app-<slot>` container unless Service or All is set.
func RunLogs(ctx context.Context, opts LogsOptions) error {
	stdout := opts.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}

	appDir := opts.Config.AppDeployDir()
	state, err := LoadState(ctx, opts.Client, appDir)
	if err != nil {
		return err
	}
	if state == nil {
		return fmt.Errorf("no deployment found for %s on %s", opts.Config.Domain, opts.Config.Host)
	}

	targetService := ""
	if opts.All {
		targetService = ""
	} else if opts.Service != "" {
		targetService = opts.Service
	} else {
		if state.ActiveSlot == "" {
			return fmt.Errorf("no active slot running for %s; pass --service <name> or --all", opts.Config.Domain)
		}
		targetService = "app-" + state.ActiveSlot
	}

	followFlag := ""
	if opts.Follow {
		followFlag = " -f"
	}
	svcArg := ""
	if targetService != "" {
		svcArg = " " + transport.ShellQuote(targetService)
	}

	cmd := fmt.Sprintf(
		"cd %s && APP_IMAGE=%s docker compose --env-file shared/.env --profile blue --profile green --profile sidecars logs --tail %d%s%s",
		transport.ShellQuote(appDir),
		transport.ShellQuote(nonEmptyOrPlaceholder(state.ActiveImage)),
		opts.Tail,
		followFlag,
		svcArg,
	)

	if err := opts.Client.RunStreaming(ctx, cmd, nil, stdout, stderr); err != nil {
		return fmt.Errorf("stream remote logs: %w", err)
	}
	return nil
}

func nonEmptyOrPlaceholder(s string) string {
	if s == "" {
		return "unused"
	}
	return s
}

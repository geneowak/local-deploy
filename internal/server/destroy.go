package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/drivers"
	"github.com/geneowak/local-deploy/internal/proxy"
	"github.com/geneowak/local-deploy/internal/transport"
	"github.com/geneowak/local-deploy/internal/ui"
)

// DestroyOptions configures recoverable site teardown (`local-deploy <app> destroy`).
type DestroyOptions struct {
	Driver  drivers.AppDriver
	Config  *config.Config
	Client  HostClient
	Proxy   proxy.ReverseProxy
	Console *ui.Console
	In      io.Reader
	NoTTY   bool
}

// RunDestroy performs a recoverable teardown of a deployed application:
//   - Requires typing the exact DEPLOY_DOMAIN interactively (unless --force is passed for CI).
//   - Stops and removes all project containers and Compose networks WITHOUT deleting Docker volumes.
//   - Removes all `<sanitized-domain>-app:*` Docker images.
//   - Removes active host Nginx site & upstream configs so the host never serves 502 responses.
//   - Preserves Docker volumes, `data/`, `shared/.env`, `state.json` (`status: "destroyed"`), and Let's Encrypt certs
//     so running `local-deploy <app> deploy` restores the site in a single command.
func RunDestroy(ctx context.Context, opts DestroyOptions) error {
	con := opts.Console
	if con == nil {
		con = ui.NewConsole(nil, true)
	}
	revProxy := opts.Proxy
	if revProxy == nil {
		var err error
		revProxy, err = proxy.New(opts.Config.WebServer)
		if err != nil {
			return err
		}
	}

	if !opts.Config.Force {
		if opts.NoTTY {
			return errors.New("refusing interactive `destroy` domain confirmation when --no-tty / CI mode is active; pass --force to confirm")
		}
		warning := strings.Join([]string{
			fmt.Sprintf("WARNING: You are about to take %s (%s) offline on %s.", opts.Config.Domain, opts.Driver.Name(), opts.Config.Host),
			"  Will be REMOVED:   running/stopped containers, Compose network, app Docker images, and active Nginx configs.",
			"  Will be PRESERVED: persistent Docker volumes, data/, shared/.env, state.json, and Let's Encrypt SSL certs.",
			fmt.Sprintf("  (You can restore this app afterward with `local-deploy %s deploy`, or permanently purge everything with `local-deploy %s cleanup`.)", opts.Driver.Name(), opts.Driver.Name()),
		}, "\n")

		confirmed, err := ui.ConfirmTypedDomain(opts.In, con.Writer(), warning, opts.Config.Domain)
		if err != nil {
			return err
		}
		if !confirmed {
			return fmt.Errorf("%w: domain confirmation did not match %q", ui.ErrAborted, opts.Config.Domain)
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
	if state == nil {
		return fmt.Errorf("no deployment state found for %s on %s", opts.Config.Domain, opts.Config.Host)
	}

	con.Stepf("Stopping and removing Compose containers for %s (preserving volumes)", opts.Config.Domain)
	downCmd := fmt.Sprintf(
		"if [ -f %s ]; then cd %s && APP_IMAGE=unused docker compose --env-file shared/.env --profile blue --profile green --profile sidecars down --remove-orphans; fi && "+
			"ids=$(docker ps -aq --filter label=com.docker.compose.project=%s) && if [ -n \"$ids\" ]; then docker rm -f $ids; fi",
		transport.ShellQuote(path.Join(appDir, "docker-compose.yml")),
		transport.ShellQuote(appDir),
		transport.ShellQuote(opts.Config.SanitizedDomain),
	)
	if _, err := opts.Client.Run(ctx, downCmd); err != nil {
		return fmt.Errorf("remove project containers: %w", err)
	}

	con.Stepf("Removing %s-app:* Docker images", opts.Config.SanitizedDomain)
	images := listAppImages(ctx, opts.Client, opts.Config.SanitizedDomain)
	if len(images) > 0 {
		var quoted []string
		for _, img := range images {
			quoted = append(quoted, transport.ShellQuote(img))
		}
		if _, err := opts.Client.Run(ctx, "docker image rm -f "+strings.Join(quoted, " ")); err != nil {
			return fmt.Errorf("remove app Docker images: %w", err)
		}
	}

	con.Stepf("Removing active %s site and upstream configs", revProxy.Name())
	if err := revProxy.RemoveSite(ctx, opts.Client, opts.Config.SanitizedDomain); err != nil {
		return err
	}

	state.Status = StatusDestroyed
	state.ActiveSlot = ""
	state.ActiveImage = ""
	state.PreviousSlot = ""
	state.PreviousImage = ""
	if err := SaveState(ctx, opts.Client, appDir, state); err != nil {
		return err
	}

	con.Successf(
		"Destroyed runtime resources for %s. Persistent volumes, data/, shared/.env, and SSL certs were preserved.",
		opts.Config.Domain,
	)
	return nil
}

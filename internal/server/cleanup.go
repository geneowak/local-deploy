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

// CleanupOptions configures irreversible site purge (`local-deploy <app> cleanup`).
type CleanupOptions struct {
	Driver  drivers.AppDriver
	Config  *config.Config
	Client  HostClient
	Proxy   proxy.ReverseProxy
	Console *ui.Console
	In      io.Reader
	NoTTY   bool
}

// RunCleanup permanently deletes all remaining volumes, certificates, secrets, and deployment files
// for a domain. It strictly requires `destroy` to have been run first and aborts immediately if any
// containers, app images, active Nginx configs, or non-destroyed state.json remain.
func RunCleanup(ctx context.Context, opts CleanupOptions) error {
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

	appDir, err := verifiedCleanupDir(opts.Config)
	if err != nil {
		return err
	}

	// 1. Strict pre-flight check: every artifact managed by `destroy` MUST already be cleared.
	if err := verifyDestroyCompleted(ctx, opts.Client, revProxy, opts.Driver, opts.Config, appDir); err != nil {
		return err
	}

	// 2. High-severity warning + typed domain confirmation (unless --force is explicitly passed).
	if !opts.Config.Force {
		if opts.NoTTY {
			return errors.New("refusing interactive `cleanup` domain confirmation when --no-tty / CI mode is active; pass --force to confirm")
		}
		warning := strings.Join([]string{
			fmt.Sprintf("DANGER: PERMANENT IRREVERSIBLE DATA LOSS FOR %s ON %s!", opts.Config.Domain, opts.Config.Host),
			"  The following will be PERMANENTLY DELETED and CANNOT be recovered:",
			"    - Named Docker volumes (databases, Redis data, etc.)",
			fmt.Sprintf("    - Persistent files in %s/data/", appDir),
			fmt.Sprintf("    - Runtime secrets in %s/shared/.env", appDir),
			fmt.Sprintf("    - Let's Encrypt TLS certificates for %s", opts.Config.Domain),
			fmt.Sprintf("    - Entire deployment directory %s", appDir),
		}, "\n")

		confirmed, cErr := ui.ConfirmTypedDomain(opts.In, con.Writer(), warning, opts.Config.Domain)
		if cErr != nil {
			return cErr
		}
		if !confirmed {
			return fmt.Errorf("%w: domain confirmation did not match %q", ui.ErrAborted, opts.Config.Domain)
		}
	}

	con.Stepf("Removing named Docker volumes for project %s", opts.Config.SanitizedDomain)
	volCmd := fmt.Sprintf(
		"vols=$(docker volume ls -q --filter label=com.docker.compose.project=%s) && if [ -n \"$vols\" ]; then docker volume rm -f $vols; fi",
		transport.ShellQuote(opts.Config.SanitizedDomain),
	)
	if _, err := opts.Client.Run(ctx, volCmd); err != nil {
		return fmt.Errorf("remove project Docker volumes: %w", err)
	}

	con.Stepf("Deleting Let's Encrypt certificates for %s (if present)", opts.Config.Domain)
	if err := revProxy.DeleteCert(ctx, opts.Client, opts.Config.Domain); err != nil {
		return err
	}

	con.Stepf("Deleting deployment directory %s", appDir)
	if _, err := opts.Client.RunSudo(ctx, "rm -rf "+transport.ShellQuote(appDir)); err != nil {
		return fmt.Errorf("remove deployment directory %q: %w", appDir, err)
	}

	con.Successf("Cleanup complete: all volumes, certificates, and files for %s have been permanently removed.", opts.Config.Domain)
	return nil
}

func verifyDestroyCompleted(
	ctx context.Context,
	client HostClient,
	revProxy proxy.ReverseProxy,
	drv drivers.AppDriver,
	cfg *config.Config,
	appDir string,
) error {
	destroyHint := fmt.Sprintf("run `local-deploy %s destroy` first before running `cleanup`", drv.Name())

	state, err := LoadState(ctx, client, appDir)
	if err != nil {
		return err
	}
	if state == nil {
		return fmt.Errorf("nothing to clean up: no deployment state found at %s (if never destroyed, %s)", appDir, destroyHint)
	}
	if state.Status != StatusDestroyed {
		return fmt.Errorf(
			"cleanup blocked: deployment %q currently has status %q (must be %q); %s",
			cfg.Domain, state.Status, StatusDestroyed, destroyHint,
		)
	}

	containerOut, err := client.Run(
		ctx,
		fmt.Sprintf("docker ps -aq --filter label=com.docker.compose.project=%s", transport.ShellQuote(cfg.SanitizedDomain)),
	)
	if err != nil {
		return fmt.Errorf("check remaining project containers: %w", err)
	}
	if strings.TrimSpace(containerOut) != "" {
		return fmt.Errorf("cleanup blocked: project containers still exist for %q; %s", cfg.Domain, destroyHint)
	}

	remainingImages := listAppImages(ctx, client, cfg.SanitizedDomain)
	if len(remainingImages) > 0 {
		return fmt.Errorf(
			"cleanup blocked: %d app Docker image(s) (%s) still exist; %s",
			len(remainingImages), strings.Join(remainingImages, ", "), destroyHint,
		)
	}

	sitePresent, err := revProxy.SiteFilesExist(ctx, client, cfg.SanitizedDomain)
	if err != nil {
		return err
	}
	if sitePresent {
		return fmt.Errorf("cleanup blocked: %s site/upstream configuration files still exist for %q; %s", revProxy.Name(), cfg.Domain, destroyHint)
	}

	return nil
}

// verifiedCleanupDir defends against accidental root/system path deletion before calling `sudo rm -rf`.
func verifiedCleanupDir(cfg *config.Config) (string, error) {
	base := path.Clean(strings.TrimSpace(cfg.DeployPath))
	sub := strings.TrimSpace(cfg.SanitizedDomain)
	if base == "" || base == "/" || !strings.HasPrefix(base, "/") {
		return "", fmt.Errorf("refusing cleanup on unsafe DEPLOY_PATH %q", cfg.DeployPath)
	}
	if sub == "" || strings.Contains(sub, "/") || sub == "." || sub == ".." {
		return "", fmt.Errorf("refusing cleanup on unsafe sanitized domain %q", sub)
	}
	full := path.Join(base, sub)
	if strings.Count(full, "/") < 2 {
		return "", fmt.Errorf("refusing cleanup on shallow path %q", full)
	}
	return full, nil
}

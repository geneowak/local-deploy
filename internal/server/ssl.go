package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/drivers"
	"github.com/geneowak/local-deploy/internal/proxy"
	"github.com/geneowak/local-deploy/internal/ui"
)

// SSLOptions configures standalone Let's Encrypt HTTPS provisioning (`local-deploy <app> ssl`).
type SSLOptions struct {
	Driver     drivers.AppDriver
	Config     *config.Config
	ProjectDir string
	Client     HostClient
	Proxy      proxy.ReverseProxy
	Console    *ui.Console
	In         io.Reader
	NoTTY      bool
}

// RunSSL provisions Let's Encrypt TLS certificates for DEPLOY_DOMAIN (and aliases)
// and switches the host reverse proxy configuration to HTTPS.
func RunSSL(ctx context.Context, opts SSLOptions) error {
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

	appDir := opts.Config.AppDeployDir()
	state, err := LoadState(ctx, opts.Client, appDir)
	if err != nil {
		return err
	}
	if state == nil || state.Status != StatusActive || state.ActiveHostPort() == 0 {
		return fmt.Errorf(
			"cannot provision SSL before an active deployment exists for %s; run `local-deploy %s deploy` first",
			opts.Config.Domain, opts.Driver.Name(),
		)
	}

	if !opts.Config.Force {
		if opts.NoTTY {
			return errors.New("refusing interactive `ssl` prompt when --no-tty / CI mode is active; pass --force to confirm")
		}
		prompt := fmt.Sprintf("Provision Let's Encrypt HTTPS certificate for %s (email: %s)?", opts.Config.Domain, opts.Config.SSLEmail)
		ok, err := ui.ConfirmYesNo(opts.In, con.Writer(), prompt)
		if err != nil {
			return err
		}
		if !ok {
			return ui.ErrAborted
		}
	}

	lock, err := opts.Client.AcquireLock(ctx, path.Join(appDir, ".deploy.lock"))
	if err != nil {
		return err
	}
	defer lock.Release()

	return executeSSLSetup(ctx, opts.Client, revProxy, opts.Driver, opts.Config, opts.ProjectDir, state, con)
}

func executeSSLSetup(
	ctx context.Context,
	client HostClient,
	revProxy proxy.ReverseProxy,
	drv drivers.AppDriver,
	cfg *config.Config,
	projectDir string,
	state *State,
	con *ui.Console,
) error {
	activePort := state.ActiveHostPort()
	if activePort == 0 {
		return errors.New("cannot configure SSL without an active application slot port")
	}

	con.Stepf("Provisioning Let's Encrypt SSL certificate for %s", cfg.Domain)
	site := buildSiteConfig(drv, cfg, projectDir, activePort, true)
	if err := revProxy.SetupSSL(ctx, client, site); err != nil {
		return err
	}

	state.SSLEnabled = true
	if err := SaveState(ctx, client, cfg.AppDeployDir(), state); err != nil {
		return err
	}
	con.Successf("HTTPS enabled and %s reloaded for %s", revProxy.Name(), cfg.Domain)
	return nil
}

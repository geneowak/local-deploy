package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/geneowak/local-deploy/internal/compose"
	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/driver"
	"github.com/geneowak/local-deploy/internal/proxy"
	"github.com/geneowak/local-deploy/internal/transport"
	"github.com/geneowak/local-deploy/internal/ui"
)

// InitOptions configures idempotent server provisioning for `local-deploy <app> init`.
type InitOptions struct {
	Driver     *driver.Driver
	Config     *config.Config
	AppEnv     map[string]string
	ProjectDir string
	Client     HostClient
	Proxy      proxy.Proxy
	Console    *ui.Console
	In         io.Reader
	NoTTY      bool
}

// RunInit bootstraps a server idempotently: installs Docker + Compose plugin + Nginx + Certbot,
// adds DEPLOY_USER to the docker group (reconnecting SSH immediately), optionally configures UFW,
// creates deployment directories, allocates blue/green ports, writes state.json, and activates HTTP Nginx.
func RunInit(ctx context.Context, opts InitOptions) error {
	con := opts.Console
	if con == nil {
		con = ui.NewConsole(nil, true)
	}
	revProxy := opts.Proxy
	if revProxy == nil {
		revProxy = proxy.NewNginx(opts.Client)
	}

	if !opts.Config.Force {
		if opts.NoTTY {
			return errors.New("refusing interactive `init` prompt when --no-tty / CI mode is active; pass --force to confirm")
		}
		prompt := fmt.Sprintf("Provision server %s (%s) for domain %s?", opts.Config.Host, opts.Config.User, opts.Config.Domain)
		ok, err := ui.ConfirmYesNo(opts.In, con.Writer(), prompt)
		if err != nil {
			return err
		}
		if !ok {
			return ui.ErrAborted
		}
	}

	con.Stepf("Verifying sudo access on %s", opts.Config.Host)
	if _, err := opts.Client.RunSudo(ctx, "true"); err != nil {
		return err
	}

	con.Stepf("Ensuring Docker Engine and Compose plugin are installed")
	if err := installDockerIdempotent(ctx, opts.Client, opts.Config.User); err != nil {
		return err
	}
	if err := opts.Client.Reconnect(ctx); err != nil {
		return fmt.Errorf("reconnect SSH after updating docker group membership: %w", err)
	}
	con.Successf("Docker Engine and group membership ready")

	con.Stepf("Ensuring %s and Certbot are installed", "nginx")
	if err := revProxy.Install(ctx); err != nil {
		return err
	}
	con.Successf("Host reverse proxy (%s) ready", "nginx")

	if opts.Config.UFW {
		con.Stepf("Configuring UFW firewall rules (ports %d, 80, 443)", opts.Config.Port)
		if err := configureUFW(ctx, opts.Client, opts.Config.Port); err != nil {
			return err
		}
		con.Successf("UFW enabled")
	}

	appDir := opts.Config.AppDeployDir()
	con.Stepf("Preparing deployment directories under %s", appDir)
	// The site directory and its top-level directories belong to the deploy user. Ownership is
	// set on these directories only, never recursively, so files that containers created under
	// data/ keep their owners (H-04).
	dirs := []string{appDir, path.Join(appDir, "shared"), path.Join(appDir, "data"), path.Join(appDir, ".nginx-staging")}
	quoted := make([]string, len(dirs))
	for i, d := range dirs {
		quoted[i] = transport.ShellQuote(d)
	}
	owner := transport.ShellQuote(opts.Config.User)
	prepCmd := fmt.Sprintf("mkdir -p %[1]s && chown %[2]s:%[2]s %[1]s && chmod 0700 %[3]s %[4]s",
		strings.Join(quoted, " "), owner, quoted[1], quoted[3])
	if _, err := opts.Client.RunSudo(ctx, prepCmd); err != nil {
		return fmt.Errorf("prepare deployment directories: %w", err)
	}

	bindPaths := inspectOptionalLocalComposeBinds(ctx, opts.Config, opts.AppEnv, opts.ProjectDir)
	if err := preparePaths(ctx, opts.Client, opts.Config, hostPaths(opts.Driver, bindPaths)); err != nil {
		return err
	}

	existingState, err := LoadState(ctx, opts.Client, appDir)
	if err != nil {
		return err
	}
	bluePort, greenPort, err := AllocateAndValidatePorts(ctx, opts.Client, opts.Config, existingState)
	if err != nil {
		return err
	}

	st := &State{
		AppType:         opts.Driver.Name,
		WebServer:       opts.Config.WebServer,
		Status:          StatusInitialized,
		Domain:          opts.Config.Domain,
		DomainAliases:   opts.Config.DomainAliases,
		RedirectAliases: opts.Config.RedirectAliases,
		SanitizedDomain: opts.Config.SanitizedDomain,
		BluePort:        bluePort,
		GreenPort:       greenPort,
		ContainerPort:   opts.Config.ContainerPort,
	}
	activePort := bluePort
	if existingState != nil && existingState.Status == StatusActive {
		st.Status = StatusActive
		st.ActiveSlot = existingState.ActiveSlot
		st.ActiveImage = existingState.ActiveImage
		st.PreviousSlot = existingState.PreviousSlot
		st.PreviousImage = existingState.PreviousImage
		st.SSLEnabled = existingState.SSLEnabled
		if p := existingState.ActiveHostPort(); p > 0 {
			activePort = p
		}
	}

	if err := SaveState(ctx, opts.Client, appDir, st); err != nil {
		return err
	}

	con.Stepf("Writing initial %s configuration for %s (upstream port %d)", "nginx", opts.Config.Domain, activePort)
	site := proxySite(opts.Config, Templates(opts.Driver, opts.Config, opts.ProjectDir), activePort, st.SSLEnabled)
	if err := revProxy.ApplySite(ctx, site); err != nil {
		return err
	}

	con.Successf("Server initialized for %s (blue=%d, green=%d)", opts.Config.Domain, bluePort, greenPort)
	return nil
}

func installDockerIdempotent(ctx context.Context, client HostClient, deployUser string) error {
	script := strings.Join([]string{
		"export DEBIAN_FRONTEND=noninteractive",
		"if ! command -v docker >/dev/null 2>&1 || ! docker compose version >/dev/null 2>&1; then " +
			"apt-get update -qq && apt-get install -y -qq ca-certificates curl gnupg && " +
			"curl -fsSL https://get.docker.com | sh; " +
			"fi",
		"systemctl enable --now docker",
		fmt.Sprintf("usermod -aG docker %s", transport.ShellQuote(deployUser)),
	}, " && ")

	if _, err := client.RunSudo(ctx, script); err != nil {
		return fmt.Errorf("install Docker Engine: %w", err)
	}
	return nil
}

func configureUFW(ctx context.Context, client HostClient, sshPort int) error {
	script := strings.Join([]string{
		"export DEBIAN_FRONTEND=noninteractive",
		"if ! command -v ufw >/dev/null 2>&1; then apt-get update -qq && apt-get install -y -qq ufw; fi",
		fmt.Sprintf("ufw allow %d/tcp", sshPort),
		"ufw allow 80/tcp",
		"ufw allow 443/tcp",
		"ufw --force enable",
	}, " && ")

	if _, err := client.RunSudo(ctx, script); err != nil {
		return fmt.Errorf("configure UFW firewall: %w", err)
	}
	return nil
}

func inspectOptionalLocalComposeBinds(ctx context.Context, cfg *config.Config, appEnv map[string]string, projectDir string) []string {
	if projectDir == "" {
		return nil
	}
	composePath := filepath.Join(projectDir, filepath.FromSlash(cfg.ComposeFile))
	if _, err := os.Stat(composePath); err != nil {
		return nil
	}
	insp, err := compose.ValidateFile(ctx, composePath, compose.ValidationOptions{
		ProjectName:      cfg.SanitizedDomain,
		WorkingDir:       projectDir,
		AppEnv:           appEnv,
		AllowPublicPorts: true,
	})
	if err != nil {
		return nil
	}
	return insp.BindMountPaths
}

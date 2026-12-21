package deploy

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/geneowak/local-deploy/internal/compose"
	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/ui"
)

// InitOptions are the command-line options of `init`.
type InitOptions struct {
	Force bool // skip the confirmation
}

// portsLockWait bounds the wait for another site's init on the same host; port
// allocation holds that lock for a moment only.
const portsLockWait = 30 * time.Second

// Init prepares the host for the site. It is idempotent: it installs Docker, the Compose
// plugin, nginx and Certbot if missing, makes DEPLOY_PATH writable for the deploy user,
// optionally configures UFW, then creates the site directory, allocates the slot ports,
// writes state.json and serves the site over HTTP. Re-running it is also how a site
// switches to another app driver.
func Init(ctx context.Context, d Deps, s Site, opts InitOptions) error {
	con, cfg, h := d.Console, s.Config, d.Host
	if err := confirm(d, opts.Force, fmt.Sprintf("Set up %s@%s for %s?", cfg.User, cfg.Host, cfg.Domain)); err != nil {
		return err
	}

	con.Stepf("Checking sudo on %s", cfg.Host)
	if _, err := h.RunSudo(ctx, "true"); err != nil {
		return fmt.Errorf("sudo: %w", err)
	}

	// Host-wide steps come first: the reconnect below would drop a held lock's session.
	con.Stepf("Installing Docker Engine and the Compose plugin if missing")
	if err := installDocker(ctx, h, cfg.User); err != nil {
		return err
	}
	con.Stepf("Preparing %s for the %s group", cfg.DeployPath, deployGroup)
	if err := prepareDeployPath(ctx, h, cfg); err != nil {
		return err
	}
	// New group memberships (docker, local-deploy) apply to new SSH sessions only.
	if err := h.Reconnect(ctx); err != nil {
		return fmt.Errorf("reconnect after joining the docker group: %w", err)
	}
	con.Stepf("Installing nginx and Certbot if missing")
	if err := d.Proxy.Install(ctx); err != nil {
		return err
	}
	if cfg.UFW {
		con.Stepf("Enabling UFW (allowing ports %d, 80 and 443)", cfg.Port)
		if err := configureUFW(ctx, h, cfg.Port); err != nil {
			return err
		}
	}

	held, err := lock(ctx, d, s)
	if err != nil {
		return err
	}
	defer held.Release()

	existing, err := LoadState(ctx, h, s.dir())
	if err != nil {
		return err
	}
	if existing != nil {
		if err := existing.belongsTo(s); err != nil {
			return err
		}
		if existing.AppType != s.Driver.Name {
			question := fmt.Sprintf("%s was set up as a %s app. Switch it to %s?", cfg.Domain, existing.AppType, s.Driver.Name)
			if err := confirm(d, opts.Force, question); err != nil {
				return err
			}
		}
	}

	siteDir := s.dir()
	con.Stepf("Creating %s", siteDir)
	// The deploy user owns the site directory (the lock created it). Root is used only to
	// hand the driver's data paths to the container user, never recursively (H-04).
	if _, err := h.Run(ctx, fmt.Sprintf("mkdir -p %[1]s/shared %[1]s/data %[1]s/.nginx-staging && chmod 0700 %[1]s/shared %[1]s/.nginx-staging", quote(siteDir))); err != nil {
		return fmt.Errorf("create site directories: %w", err)
	}
	if err := preparePaths(ctx, h, cfg, hostPaths(s.Driver, composeBindMounts(ctx, s))); err != nil {
		return err
	}

	st, err := saveSiteState(ctx, d, s, existing)
	if err != nil {
		return err
	}
	upstream := st.BluePort
	if p := st.ActivePort(); p > 0 {
		upstream = p
	}
	con.Stepf("Writing the nginx site for %s (upstream port %d)", cfg.Domain, upstream)
	if err := d.Proxy.ApplySite(ctx, s.proxySite(upstream, st.SSLEnabled)); err != nil {
		return err
	}
	con.Successf("Host ready for %s (blue=%d, green=%d)", cfg.Domain, st.BluePort, st.GreenPort)
	return nil
}

// saveSiteState allocates the site's ports and writes its state, keeping the live release
// of an existing site. It holds the host's ports lock, so two sites set up at the same time
// never get the same ports (M-07).
func saveSiteState(ctx context.Context, d Deps, s Site, existing *State) (*State, error) {
	cfg, h := s.Config, d.Host
	ports, err := h.Lock(ctx, path.Join(cfg.DeployPath, ".ports.lock"), portsLockWait)
	if err != nil {
		return nil, fmt.Errorf("take the host's ports lock: %w", err)
	}
	defer ports.Release()

	claimed, err := checkPeers(ctx, h, cfg)
	if err != nil {
		return nil, err
	}
	blue, green, err := allocatePorts(ctx, h, cfg, existing, claimed)
	if err != nil {
		return nil, err
	}
	st := &State{
		AppType:         s.Driver.Name,
		WebServer:       cfg.WebServer,
		DeployUser:      cfg.User,
		Status:          StatusInitialized,
		Domain:          cfg.Domain,
		DomainAliases:   cfg.DomainAliases,
		RedirectAliases: cfg.RedirectAliases,
		SanitizedDomain: cfg.SanitizedDomain,
		BluePort:        blue,
		GreenPort:       green,
		ContainerPort:   cfg.ContainerPort,
	}
	if existing != nil && existing.Status != StatusInitialized { // keep the releases and their slots
		if existing.Status == StatusActive && (blue != existing.BluePort || green != existing.GreenPort) {
			return nil, ui.WithHint(fmt.Errorf("the ports of live site %s cannot change (%d/%d to %d/%d)",
				cfg.Domain, existing.BluePort, existing.GreenPort, blue, green), "keep the current ports, or run `local-deploy destroy` first")
		}
		st.Status = existing.Status
		st.ActiveSlot, st.ActiveImage = existing.ActiveSlot, existing.ActiveImage
		st.PreviousSlot, st.PreviousImage = existing.PreviousSlot, existing.PreviousImage
		st.Sidecars, st.SSLEnabled = existing.Sidecars, existing.SSLEnabled
	}
	if err := SaveState(ctx, h, s.dir(), st); err != nil {
		return nil, err
	}
	return st, nil
}

// deployGroup owns DEPLOY_PATH, so the deploy user creates site directories and lock files
// without root (Q-18).
const deployGroup = "local-deploy"

func prepareDeployPath(ctx context.Context, h Host, cfg *config.Config) error {
	script := fmt.Sprintf("groupadd -f %[1]s && usermod -aG %[1]s %[2]s && mkdir -p %[3]s && chown root:%[1]s %[3]s && chmod 2775 %[3]s",
		deployGroup, quote(cfg.User), quote(cfg.DeployPath))
	if _, err := h.RunSudo(ctx, script); err != nil {
		return fmt.Errorf("prepare %s: %w", cfg.DeployPath, err)
	}
	return nil
}

func installDocker(ctx context.Context, h Host, user string) error {
	script := strings.Join([]string{
		"export DEBIAN_FRONTEND=noninteractive",
		"if ! command -v docker >/dev/null 2>&1 || ! docker compose version >/dev/null 2>&1; then " +
			"apt-get update -qq && apt-get install -y -qq ca-certificates curl gnupg && " +
			"curl -fsSL https://get.docker.com | sh; fi",
		"systemctl enable --now docker",
		"usermod -aG docker " + quote(user),
	}, " && ")
	if _, err := h.RunSudo(ctx, script); err != nil {
		return fmt.Errorf("install docker: %w", err)
	}
	return nil
}

func configureUFW(ctx context.Context, h Host, sshPort int) error {
	script := strings.Join([]string{
		"export DEBIAN_FRONTEND=noninteractive",
		"if ! command -v ufw >/dev/null 2>&1; then apt-get update -qq && apt-get install -y -qq ufw; fi",
		fmt.Sprintf("ufw allow %d/tcp", sshPort),
		"ufw allow 80/tcp",
		"ufw allow 443/tcp",
		"ufw --force enable",
	}, " && ")
	if _, err := h.RunSudo(ctx, script); err != nil {
		return fmt.Errorf("configure ufw: %w", err)
	}
	return nil
}

// composeBindMounts returns the bind-mount sources of the project's compose file, so init
// can create SQLite files before the first deploy. A missing or invalid file yields none;
// check and deploy report those errors.
func composeBindMounts(ctx context.Context, s Site) []string {
	if s.Project == "" {
		return nil
	}
	file := filepath.Join(s.Project, filepath.FromSlash(s.Config.ComposeFile))
	if _, err := os.Stat(file); err != nil {
		return nil
	}
	insp, err := compose.ValidateFile(ctx, file, compose.ValidationOptions{
		ProjectName:      s.Config.SanitizedDomain,
		WorkingDir:       s.Project,
		AppEnv:           s.AppEnv,
		AllowPublicPorts: true,
	})
	if err != nil {
		return nil
	}
	return insp.BindMountPaths
}

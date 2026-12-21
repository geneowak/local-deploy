package deploy

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/geneowak/local-deploy/internal/compose"
)

// InitOptions are the command-line options of `init`.
type InitOptions struct {
	Force bool // skip the confirmation
}

// Init prepares the host for the site. It is idempotent: it installs Docker, the Compose
// plugin, nginx and Certbot if missing, adds DEPLOY_USER to the docker group, optionally
// configures UFW, creates the site directories, allocates the slot ports, writes
// state.json and serves the site over HTTP.
func Init(ctx context.Context, d Deps, s Site, opts InitOptions) error {
	con, cfg := d.Console, s.Config
	if err := confirm(d, opts.Force, fmt.Sprintf("Set up %s@%s for %s?", cfg.User, cfg.Host, cfg.Domain)); err != nil {
		return err
	}

	con.Stepf("Checking sudo on %s", cfg.Host)
	if _, err := d.Host.RunSudo(ctx, "true"); err != nil {
		return fmt.Errorf("sudo: %w", err)
	}

	con.Stepf("Installing Docker Engine and the Compose plugin if missing")
	if err := installDocker(ctx, d.Host, cfg.User); err != nil {
		return err
	}
	// A new docker group membership only applies to new SSH sessions.
	if err := d.Host.Reconnect(ctx); err != nil {
		return fmt.Errorf("reconnect after joining the docker group: %w", err)
	}

	con.Stepf("Installing nginx and Certbot if missing")
	if err := d.Proxy.Install(ctx); err != nil {
		return err
	}

	if cfg.UFW {
		con.Stepf("Enabling UFW (allowing ports %d, 80 and 443)", cfg.Port)
		if err := configureUFW(ctx, d.Host, cfg.Port); err != nil {
			return err
		}
	}

	siteDir := s.dir()
	con.Stepf("Creating %s", siteDir)
	// The site directory and its top-level directories belong to the deploy user. Ownership
	// is set on these directories only, never recursively, so files that containers created
	// under data/ keep their owners (H-04).
	dirs := []string{siteDir, path.Join(siteDir, "shared"), path.Join(siteDir, "data"), path.Join(siteDir, ".nginx-staging")}
	quoted := make([]string, len(dirs))
	for i, dir := range dirs {
		quoted[i] = quote(dir)
	}
	owner := quote(cfg.User)
	prep := fmt.Sprintf("mkdir -p %[1]s && chown %[2]s:%[2]s %[1]s && chmod 0700 %[3]s %[4]s",
		strings.Join(quoted, " "), owner, quoted[1], quoted[3])
	if _, err := d.Host.RunSudo(ctx, prep); err != nil {
		return fmt.Errorf("create site directories: %w", err)
	}
	if err := preparePaths(ctx, d.Host, cfg, hostPaths(s.Driver, composeBindMounts(ctx, s))); err != nil {
		return err
	}

	existing, err := LoadState(ctx, d.Host, siteDir)
	if err != nil {
		return err
	}
	blue, green, err := AllocatePorts(ctx, d.Host, cfg, existing)
	if err != nil {
		return err
	}
	st := &State{
		AppType:         s.Driver.Name,
		WebServer:       cfg.WebServer,
		Status:          StatusInitialized,
		Domain:          cfg.Domain,
		DomainAliases:   cfg.DomainAliases,
		RedirectAliases: cfg.RedirectAliases,
		SanitizedDomain: cfg.SanitizedDomain,
		BluePort:        blue,
		GreenPort:       green,
		ContainerPort:   cfg.ContainerPort,
	}
	upstream := blue
	if existing != nil && existing.Status == StatusActive { // re-running init keeps the live release
		st.Status = StatusActive
		st.ActiveSlot, st.ActiveImage = existing.ActiveSlot, existing.ActiveImage
		st.PreviousSlot, st.PreviousImage = existing.PreviousSlot, existing.PreviousImage
		st.SSLEnabled = existing.SSLEnabled
		if p := st.ActivePort(); p > 0 {
			upstream = p
		}
	}
	if err := SaveState(ctx, d.Host, siteDir, st); err != nil {
		return err
	}

	con.Stepf("Writing the nginx site for %s (upstream port %d)", cfg.Domain, upstream)
	if err := d.Proxy.ApplySite(ctx, s.proxySite(upstream, st.SSLEnabled)); err != nil {
		return err
	}
	con.Successf("Host ready for %s (blue=%d, green=%d)", cfg.Domain, blue, green)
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

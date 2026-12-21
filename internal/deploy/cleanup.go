package deploy

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/ui"
)

// CleanupOptions are the command-line options of `cleanup`.
type CleanupOptions struct {
	Force         bool   // skip typing the domain
	ConfirmDomain string // the domain, typed in advance; it must match
}

// Cleanup permanently deletes what Destroy kept: Docker volumes, the certificates and the
// site directory with data/ and shared/.env. It refuses to run unless Destroy has run and
// nothing of the site is left running.
func Cleanup(ctx context.Context, d Deps, s Site, opts CleanupOptions) error {
	con, cfg, h := d.Console, s.Config, d.Host
	siteDir, err := cleanupDir(cfg)
	if err != nil {
		return err
	}
	held, err := lock(ctx, d, s)
	if err != nil {
		return err
	}
	defer held.Release()
	if err := checkDestroyed(ctx, d, s); err != nil {
		return mark(ErrPreflight, err)
	}

	warning := strings.Join([]string{
		fmt.Sprintf("This PERMANENTLY deletes all data of %s on %s:", cfg.Domain, cfg.Host),
		"  - the site's Docker volumes (databases, caches)",
		fmt.Sprintf("  - %s, including data/ and shared/.env", siteDir),
		fmt.Sprintf("  - the TLS certificates for %s", cfg.Domain),
		"It cannot be undone.",
	}, "\n")
	if err := confirmTyped(d, s, opts.Force, opts.ConfirmDomain, warning); err != nil {
		return err
	}

	con.Stepf("Removing Docker volumes")
	volumes := fmt.Sprintf(`vols=$(docker volume ls -q --filter label=com.docker.compose.project=%s) && if [ -n "$vols" ]; then docker volume rm -f $vols; fi`,
		quote(cfg.SanitizedDomain))
	if _, err := h.Run(ctx, volumes); err != nil {
		return fmt.Errorf("remove volumes: %w", err)
	}

	con.Stepf("Deleting the certificates for %s", cfg.Domain)
	if err := d.Proxy.DeleteCertificate(ctx, s.proxySite(0, false)); err != nil {
		return err
	}

	con.Stepf("Deleting %s", siteDir)
	if _, err := h.RunSudo(ctx, "rm -rf "+quote(siteDir)); err != nil {
		return fmt.Errorf("delete %s: %w", siteDir, err)
	}
	con.Successf("Everything of %s was deleted.", cfg.Domain)
	return nil
}

// checkDestroyed fails unless the site is marked destroyed and has no containers, images
// or nginx site left.
func checkDestroyed(ctx context.Context, d Deps, s Site) error {
	cfg, h := s.Config, d.Host
	blocked := func(format string, args ...any) error {
		return ui.WithHint(fmt.Errorf("cleanup: "+format, args...), "run `local-deploy destroy` first")
	}

	st, err := LoadState(ctx, h, s.dir())
	if err != nil {
		return err
	}
	if st == nil {
		return blocked("no site state in %s", s.dir())
	}
	// Never delete a directory that belongs to another domain (C-03).
	if err := st.belongsTo(s); err != nil {
		return err
	}
	if st.Status != StatusDestroyed {
		return blocked("%s is %s, not %s", cfg.Domain, st.Status, StatusDestroyed)
	}
	out, err := h.Run(ctx, "docker ps -aq --filter label=com.docker.compose.project="+quote(cfg.SanitizedDomain))
	if err != nil {
		return fmt.Errorf("list containers: %w", err)
	}
	if strings.TrimSpace(out) != "" {
		return blocked("containers of %s still exist", cfg.Domain)
	}
	if images := appImages(ctx, h, cfg); len(images) > 0 {
		return blocked("%d image(s) still exist: %s", len(images), strings.Join(images, ", "))
	}
	proxyStatus, err := d.Proxy.Status(ctx, s.proxySite(0, false))
	if err != nil {
		return err
	}
	if proxyStatus.SiteConfigured {
		return blocked("the nginx site of %s still exists", cfg.Domain)
	}
	return nil
}

// cleanupDir returns the site directory, refusing anything that could make `rm -rf` hit a
// system directory.
func cleanupDir(cfg *config.Config) (string, error) {
	base := path.Clean(strings.TrimSpace(cfg.DeployPath))
	name := strings.TrimSpace(cfg.SanitizedDomain)
	if base == "/" || !strings.HasPrefix(base, "/") {
		return "", fmt.Errorf("refusing to clean up under DEPLOY_PATH %q", cfg.DeployPath)
	}
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
		return "", fmt.Errorf("refusing to clean up site directory %q", name)
	}
	dir := path.Join(base, name)
	if strings.Count(dir, "/") < 2 {
		return "", fmt.Errorf("refusing to clean up shallow path %q", dir)
	}
	return dir, nil
}

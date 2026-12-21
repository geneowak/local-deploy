package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/driver"
	"github.com/geneowak/local-deploy/internal/proxy"
)

// Templates returns the driver's nginx templates overlaid with the project's overrides in
// DEPLOY_NGINX_TEMPLATE_DIR, if that directory exists. Every command that renders nginx
// files uses this, so overrides apply consistently (M-03).
func Templates(d *driver.Driver, cfg *config.Config, projectDir string) fs.FS {
	if projectDir == "" {
		return d.Templates
	}
	dir := filepath.Join(projectDir, filepath.FromSlash(cfg.NginxTemplateDir))
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return d.Templates
	}
	return proxy.WithOverrides(d.Templates, os.DirFS(dir))
}

func proxySite(cfg *config.Config, templates fs.FS, port int, tls bool) proxy.Site {
	return proxy.Site{
		Domain:            cfg.Domain,
		Name:              cfg.SanitizedDomain,
		Aliases:           cfg.DomainAliases,
		RedirectAliases:   cfg.RedirectAliases,
		Port:              port,
		ClientMaxBodySize: cfg.ClientMaxBodySize,
		TLS:               tls,
		Templates:         templates,
		StagingDir:        path.Join(cfg.AppDeployDir(), ".nginx-staging"),
	}
}

// sqliteSuffixes mark bind-mounted files that must exist before `docker compose up`;
// otherwise Docker creates a root-owned directory in their place.
var sqliteSuffixes = []string{".sqlite", ".sqlite3", ".db"}

// hostPaths returns the driver's Paths plus a File path for every SQLite-like bind mount
// under ./data in the compose file.
func hostPaths(d *driver.Driver, bindSources []string) []driver.Path {
	paths := append([]driver.Path(nil), d.Paths...)
	for _, src := range bindSources {
		rel := path.Clean(src)
		if !strings.HasPrefix(rel, "data/") {
			continue
		}
		for _, suffix := range sqliteSuffixes {
			if strings.HasSuffix(strings.ToLower(rel), suffix) {
				paths = append(paths, driver.Path{Rel: rel, Kind: driver.File, Mode: 0o664})
				break
			}
		}
	}
	return paths
}

// preparePaths creates paths under the site directory and gives each one, not its
// contents, to the container user (H-04). Parent directories that do not exist yet are
// created owned by root; drivers list the directories the container writes into.
func preparePaths(ctx context.Context, client HostClient, cfg *config.Config, paths []driver.Path) error {
	if len(paths) == 0 {
		return nil
	}
	appDir := cfg.AppDeployDir()
	var steps []string
	for _, p := range paths {
		if err := p.Validate(); err != nil {
			return err
		}
		target := quote(path.Join(appDir, p.Rel))
		if p.Kind == driver.File {
			steps = append(steps, fmt.Sprintf("mkdir -p %s && touch %s", quote(path.Join(appDir, path.Dir(p.Rel))), target))
		} else {
			steps = append(steps, "mkdir -p "+target)
		}
		// -h: never follow a symlink planted in data/ to chown something else.
		steps = append(steps, fmt.Sprintf("chown -h %d:%d %s && chmod %04o %s", cfg.ContainerUID, cfg.ContainerGID, target, p.Mode, target))
	}
	if _, err := client.RunSudo(ctx, "set -e; "+strings.Join(steps, "; ")); err != nil {
		return fmt.Errorf("prepare data paths: %w", err)
	}
	return nil
}

// RollbackDecision says which confirmation a permitted rollback needs.
type RollbackDecision struct {
	ConfirmStandard  bool   // a plain "roll back?" prompt (skipped with --force)
	ConfirmMigration bool   // the migration-risk prompt, which --force does not skip
	MigrationWarning string // shown before the migration-risk prompt
}

// EvaluateRollback applies the driver's rollback policy, DEPLOY_DISABLE_ROLLBACK and --force.
func EvaluateRollback(d *driver.Driver, disabled, force bool) (RollbackDecision, error) {
	switch d.Rollback.Mode {
	case driver.RollbackForbidden:
		return RollbackDecision{}, fmt.Errorf("rollback is not available for %s apps: %s", d.Name, d.Rollback.Reason)
	case driver.RollbackGuarded:
		if disabled {
			return RollbackDecision{}, fmt.Errorf("rollback is blocked for %s apps by default (%s). If every release works with the previous release's schema, "+
				"set DEPLOY_DISABLE_ROLLBACK=false and pass --force; otherwise deploy a fix forward", d.Name, d.Rollback.Reason)
		}
		if !force {
			return RollbackDecision{}, errors.New("rollback with DEPLOY_DISABLE_ROLLBACK=false also needs --force, to acknowledge the database migration risk")
		}
		return RollbackDecision{
			ConfirmMigration: true,
			MigrationWarning: fmt.Sprintf("If this %s app migrated its database on start, the previous release may fail or corrupt data.", d.Name),
		}, nil
	case driver.RollbackAllowed:
		if disabled {
			return RollbackDecision{}, errors.New("rollback is disabled by DEPLOY_DISABLE_ROLLBACK=true; deploy a fix forward instead")
		}
		return RollbackDecision{ConfirmStandard: !force}, nil
	default:
		return RollbackDecision{}, fmt.Errorf("unknown rollback mode %v", d.Rollback.Mode)
	}
}

// ConfigDefaults maps a driver's defaults onto the config package's fallbacks.
func ConfigDefaults(d *driver.Driver) config.Defaults {
	return config.Defaults{
		ContainerPort:     d.Defaults.ContainerPort,
		ContainerUID:      d.Defaults.ContainerUID,
		ContainerGID:      d.Defaults.ContainerGID,
		HealthPath:        d.Defaults.HealthPath,
		ClientMaxBodySize: d.Defaults.ClientMaxBodySize,
		StopGracePeriod:   d.Defaults.StopGracePeriod,
		DisableRollback:   d.Rollback.Mode != driver.RollbackAllowed,
	}
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

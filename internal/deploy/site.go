// Package deploy runs zero-downtime releases of one site on one host.
//
// Each command (Init, Check, Deploy, Rollback, SSL, Status, Logs, Destroy, Cleanup) is a
// function taking the external systems it talks to (Deps) and the site it operates on
// (Site). The cli package builds both; tests pass fakes. The package never reads flags,
// env files or the terminal directly.
package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/docker"
	"github.com/geneowak/local-deploy/internal/driver"
	"github.com/geneowak/local-deploy/internal/helper"
	"github.com/geneowak/local-deploy/internal/proxy"
	"github.com/geneowak/local-deploy/internal/ui"
)

// Host runs commands on the deployment host. The cli package adapts *remote.Client to it.
type Host interface {
	Run(ctx context.Context, command string) (string, error)
	// RunSudo runs a command with full root. Only init, ssl and cleanup use it; everything
	// else goes through Privileged.
	RunSudo(ctx context.Context, command string) (string, error)
	// Privileged runs one of the helper's validated actions as root (see internal/helper).
	Privileged(ctx context.Context, action string, args []string, stdin []byte) (string, error)
	// PrivilegeMode reports how Privileged elevates: "helper", "sudo-nopasswd" or "sudo".
	PrivilegeMode(ctx context.Context) (string, error)
	RunStreaming(ctx context.Context, command string, stdin io.Reader, stdout, stderr io.Writer) error
	// ReadFile fails with an error matching fs.ErrNotExist when the file does not exist.
	ReadFile(ctx context.Context, name string) ([]byte, error)
	WriteFile(ctx context.Context, name string, data []byte, perm fs.FileMode) error
	DialTCP(ctx context.Context, addr string) (net.Conn, error)
	// Platform returns the host's Docker platform, such as "linux/amd64".
	Platform(ctx context.Context) (string, error)
	// Lock takes an exclusive lock on the file name, waiting up to wait if another
	// operation holds it (0: fail at once).
	Lock(ctx context.Context, name string, wait time.Duration) (Lock, error)
	// Reconnect replaces the connection, for example to pick up new group membership.
	Reconnect(ctx context.Context) error
}

// Lock is an exclusive lock held on the host.
type Lock interface {
	// Err returns an error once the lock has been lost, for example because the SSH
	// connection dropped. Commands check it before changing what serves traffic.
	Err() error
	Release() error
}

// Docker is the local Docker daemon. docker.CLI satisfies it.
type Docker interface {
	CheckDaemon(ctx context.Context) (platform string, err error)
	Build(ctx context.Context, spec docker.BuildSpec, out io.Writer) error
	docker.Exporter
}

// Deps are the external systems a command talks to, and the context it runs in. Every
// field is required, except Origin and LockTimeout.
type Deps struct {
	Host    Host
	Proxy   proxy.Proxy
	Docker  Docker
	Console *ui.Console // progress output (stderr)
	Prompt  *ui.Prompter
	Now     func() time.Time

	// Origin is where the command runs from; deploys record it in state.json and the
	// site's history.
	Origin Origin

	// LockTimeout is how long to wait for another operation on the site to finish
	// (0: fail at once).
	LockTimeout time.Duration
}

// Site is everything known about the deployment being operated on, resolved once per
// command from the env file and the project directory.
type Site struct {
	Driver    *driver.Driver
	Config    *config.Config
	AppEnv    map[string]string // non-DEPLOY_* keys from the env file
	Project   string            // local project directory
	Templates fs.FS             // driver nginx templates with the project's overrides applied
}

// NewSite returns the Site for a loaded env file. The driver's nginx templates are overlaid
// with the files in the project's DEPLOY_NGINX_TEMPLATE_DIR, if it exists, so every command
// renders the same configuration (M-03).
func NewSite(d *driver.Driver, cfg *config.Config, appEnv map[string]string, project string) Site {
	s := Site{Driver: d, Config: cfg, AppEnv: appEnv, Project: project, Templates: d.Templates}
	if project != "" {
		dir := filepath.Join(project, filepath.FromSlash(cfg.NginxTemplateDir))
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			s.Templates = proxy.WithOverrides(d.Templates, os.DirFS(dir))
		}
	}
	return s
}

// dir is the site directory on the host.
func (s Site) dir() string { return s.Config.AppDeployDir() }

func (s Site) proxySite(port int, tls bool) proxy.Site {
	cfg := s.Config
	return proxy.Site{
		Domain:            cfg.Domain,
		Name:              cfg.SanitizedDomain,
		Aliases:           cfg.DomainAliases,
		RedirectAliases:   cfg.RedirectAliases,
		Port:              port,
		ClientMaxBodySize: cfg.ClientMaxBodySize,
		TLS:               tls,
		Templates:         s.Templates,
		Root:              cfg.DeployPath,
	}
}

// lock takes the site lock, so only one command changes the site at a time.
func lock(ctx context.Context, d Deps, s Site) (Lock, error) {
	if d.LockTimeout > 0 {
		d.Console.Stepf("Taking the site lock on %s (waiting up to %s)", s.Config.Host, d.LockTimeout)
	} else {
		d.Console.Stepf("Taking the site lock on %s", s.Config.Host)
	}
	return d.Host.Lock(ctx, path.Join(s.dir(), ".deploy.lock"), d.LockTimeout)
}

// Confirm asks question unless force is set. Without a terminal it fails with a hint to
// pass --force.
func Confirm(d Deps, force bool, question string) error {
	if force {
		return nil
	}
	ok, err := d.Prompt.Confirm(question)
	return answered(ok, err)
}

// confirmTyped asks the user to type the site's domain, unless force is set or typed,
// from --confirm-domain, is the domain already.
func confirmTyped(d Deps, s Site, force bool, typed, warning string) error {
	switch {
	case typed != "" && typed != s.Config.Domain:
		return Refused(fmt.Errorf("--confirm-domain %s does not match the site's domain %s", typed, s.Config.Domain))
	case typed != "" || force:
		return nil
	}
	ok, err := d.Prompt.ConfirmTyped(warning, s.Config.Domain)
	if err == nil && !ok {
		return fmt.Errorf("%w: the domain did not match %q", ui.ErrAborted, s.Config.Domain)
	}
	return answered(ok, err)
}

func answered(ok bool, err error) error {
	switch {
	case errors.Is(err, ui.ErrNotInteractive):
		return ui.WithHint(err, "pass --force to proceed without a prompt")
	case err != nil:
		return err
	case !ok:
		return ui.ErrAborted
	}
	return nil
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

// preparePaths creates paths under the site's data/ with the helper's prepare-path action,
// which gives each one, not its contents, to the container user (H-04) and refuses
// symlinks. Parent directories that do not exist yet are created owned by root; drivers
// list the directories the container writes into.
func preparePaths(ctx context.Context, h Host, cfg *config.Config, paths []driver.Path) error {
	for _, p := range paths {
		if err := p.Validate(); err != nil {
			return err
		}
		kind := "dir"
		if p.Kind == driver.File {
			kind = "file"
		}
		args := []string{cfg.DeployPath, cfg.SanitizedDomain, p.Rel, kind,
			strconv.Itoa(cfg.ContainerUID), strconv.Itoa(cfg.ContainerGID), fmt.Sprintf("%04o", p.Mode)}
		if _, err := h.Privileged(ctx, helper.PreparePath, args, nil); err != nil {
			return fmt.Errorf("prepare %s: %w", p.Rel, err)
		}
	}
	return nil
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
		ReleaseCmd:        d.Defaults.ReleaseCommand,
	}
}

// quote returns s as a single POSIX shell word.
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

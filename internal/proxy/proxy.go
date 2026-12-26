// Package proxy configures the reverse proxy on the deployment host: one site per domain,
// an upstream that points at the live blue/green slot, and Let's Encrypt certificates.
//
// Nginx is the only implementation. It renders a driver's templates (overlaid with any
// project overrides) and hands the files, over stdin, to the host's privileged helper,
// which installs them, runs `nginx -t` and restores the previous files on failure.
package proxy

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"time"
)

// Template file names every template set provides.
const (
	UpstreamTemplate = "upstream.conf.tmpl"
	SiteHTTPTemplate = "site_http.conf.tmpl"
	SiteTLSTemplate  = "site_ssl.conf.tmpl"
)

// Templates lists the template files every driver must provide.
var Templates = []string{UpstreamTemplate, SiteHTTPTemplate, SiteTLSTemplate}

// Runner runs commands on the deployment host. *remote.Client satisfies it.
type Runner interface {
	Run(ctx context.Context, command string) (string, error)
	// RunSudo runs a command with full root, for host setup (`init`) and certbot (`ssl`).
	RunSudo(ctx context.Context, command string) (string, error)
	// Privileged runs one of the helper's validated actions as root (see internal/helper).
	Privileged(ctx context.Context, action string, args []string, stdin []byte) (string, error)
}

// Site is one site's proxy configuration.
type Site struct {
	Domain            string
	Name              string // file-system safe site name (the sanitized domain)
	Aliases           []string
	RedirectAliases   bool // redirect aliases to Domain instead of serving them
	Port              int  // host port of the live slot
	ClientMaxBodySize string
	TLS               bool   // render the HTTPS site template
	Templates         fs.FS  // the three template files; see WithOverrides
	Root              string // DEPLOY_PATH, which holds the site directory Root/Name
}

// Status describes the proxy on the host and the site's certificate.
type Status struct {
	ServiceActive  bool      `json:"service_active"`
	SiteConfigured bool      `json:"site_configured"`
	UpstreamPort   int       `json:"upstream_port,omitempty"` // the port that gets the site's traffic; 0 if unknown
	CertExists     bool      `json:"cert_exists"`
	CertExpiresAt  time.Time `json:"cert_expires_at,omitzero"`
}

// Proxy manages the reverse proxy on the host.
type Proxy interface {
	// Install installs the proxy and certbot if needed. It is idempotent.
	Install(ctx context.Context) error
	// ApplySite writes the site's upstream and site files and reloads the proxy.
	ApplySite(ctx context.Context, site Site) error
	// SwitchUpstream points the site's upstream at site.Port and reloads the proxy.
	SwitchUpstream(ctx context.Context, site Site) error
	// EnableTLS obtains or renews a certificate for the site's domains, then applies
	// the HTTPS site configuration. email may be empty.
	EnableTLS(ctx context.Context, site Site, email string) error
	// RemoveSite removes the site's files and reloads the proxy. Certificates are kept.
	RemoveSite(ctx context.Context, site Site) error
	// DeleteCertificate deletes the site's certificate, if there is one.
	DeleteCertificate(ctx context.Context, site Site) error
	// Status reports whether the proxy runs, whether the site is configured, and its
	// certificate. Only Domain, Name and Root of site are used.
	Status(ctx context.Context, site Site) (Status, error)
}

// WithOverrides returns a template set in which files present in overrides replace those
// in base. A nil overrides returns base.
func WithOverrides(base, overrides fs.FS) fs.FS {
	if overrides == nil {
		return base
	}
	return overlay{top: overrides, base: base}
}

type overlay struct{ top, base fs.FS }

func (o overlay) Open(name string) (fs.File, error) {
	f, err := o.top.Open(name)
	if err == nil {
		return f, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return o.base.Open(name)
}

// quote returns s as a single POSIX shell word.
func quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

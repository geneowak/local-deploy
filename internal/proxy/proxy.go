package proxy

import (
	"context"
	"fmt"
	"time"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/drivers"
)

// Runner is the minimal remote execution interface required by ReverseProxy implementations.
type Runner interface {
	Run(ctx context.Context, command string) (string, error)
	RunSudo(ctx context.Context, command string) (string, error)
}

// SiteConfig supplies domain, routing, and template resolution settings for a deployed site.
type SiteConfig struct {
	Driver            drivers.AppDriver
	ProjectDir        string
	NginxTemplateDir  string
	Domain            string
	SanitizedDomain   string
	DomainAliases     []string
	RedirectAliases   bool
	ActivePort        int
	HealthPath        string
	ClientMaxBodySize string
	SSLEmail          string
	EnableSSL         bool
}

// Status reports live reverse-proxy health and TLS certificate metadata for `status` and `check`.
type Status struct {
	ServiceActive  bool      `json:"service_active"`
	SiteConfigured bool      `json:"site_configured"`
	CertExists     bool      `json:"cert_exists"`
	CertExpiresAt  time.Time `json:"cert_expires_at,omitempty"`
}

// ReverseProxy isolates host webserver provisioning, blue/green upstream switching, SSL setup,
// and teardown so core server orchestration stays decoupled from Nginx specifics.
type ReverseProxy interface {
	Name() string
	ValidateTemplates(site SiteConfig) error
	Install(ctx context.Context, runner Runner, cfg *config.Config) error
	SetupSite(ctx context.Context, runner Runner, site SiteConfig) error
	SwitchUpstream(ctx context.Context, runner Runner, site SiteConfig) error
	SetupSSL(ctx context.Context, runner Runner, site SiteConfig) error
	RemoveSite(ctx context.Context, runner Runner, sanitizedDomain string) error
	SiteFilesExist(ctx context.Context, runner Runner, sanitizedDomain string) (bool, error)
	DeleteCert(ctx context.Context, runner Runner, primaryDomain string) error
	CheckStatus(ctx context.Context, runner Runner, primaryDomain, sanitizedDomain string) (Status, error)
}

// New returns the ReverseProxy implementation for webServerName ("nginx" in v1).
func New(webServerName string) (ReverseProxy, error) {
	switch webServerName {
	case "", config.DefaultWebServer:
		return NewNginx(), nil
	default:
		return nil, fmt.Errorf("unsupported webserver %q: only %q is supported in v1", webServerName, config.DefaultWebServer)
	}
}

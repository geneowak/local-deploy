package proxy

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"text/template"
	"time"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/transport"
)

const (
	upstreamTmplName = "upstream.conf.tmpl"
	siteHTTPTmplName = "site_http.conf.tmpl"
	siteSSLTmplName  = "site_ssl.conf.tmpl"
)

// Nginx implements ReverseProxy using host Nginx + Let's Encrypt Certbot.
type Nginx struct{}

func NewNginx() *Nginx {
	return &Nginx{}
}

func (n *Nginx) Name() string {
	return "nginx"
}

type templateData struct {
	Domain            string
	SanitizedDomain   string
	UnderscoreDomain  string
	DomainAliases     []string
	RedirectAliases   bool
	ServerNames       string
	AliasServerNames  string
	ActivePort        int
	HealthPath        string
	ClientMaxBodySize string
}

func buildTemplateData(site SiteConfig) templateData {
	aliasNames := strings.Join(site.DomainAliases, " ")
	serverNames := site.Domain
	if !site.RedirectAliases && aliasNames != "" {
		serverNames = site.Domain + " " + aliasNames
	}
	healthPath := site.HealthPath
	if healthPath == "" {
		healthPath = "/"
	}
	bodySize := site.ClientMaxBodySize
	if bodySize == "" {
		bodySize = config.DefaultClientMaxBodySize
	}

	return templateData{
		Domain:            site.Domain,
		SanitizedDomain:   site.SanitizedDomain,
		UnderscoreDomain:  strings.ReplaceAll(site.SanitizedDomain, "-", "_"),
		DomainAliases:     site.DomainAliases,
		RedirectAliases:   site.RedirectAliases,
		ServerNames:       serverNames,
		AliasServerNames:  aliasNames,
		ActivePort:        site.ActivePort,
		HealthPath:        healthPath,
		ClientMaxBodySize: bodySize,
	}
}

// ValidateTemplates dry-renders upstream, HTTP, and SSL templates (preferring any project-local
// .deploy/nginx/*.tmpl overrides before falling back to the driver's embedded templates).
func (n *Nginx) ValidateTemplates(site SiteConfig) error {
	for _, name := range []string{upstreamTmplName, siteHTTPTmplName, siteSSLTmplName} {
		if _, err := n.RenderTemplate(site, name); err != nil {
			return err
		}
	}
	return nil
}

// RenderTemplate renders a single named Nginx template for site, checking project-local overrides first.
func (n *Nginx) RenderTemplate(site SiteConfig, tmplName string) (string, error) {
	if site.Driver == nil {
		return "", errors.New("SiteConfig.Driver is required to render Nginx templates")
	}

	rawTmpl, sourceDesc, err := loadTemplateSource(site, tmplName)
	if err != nil {
		return "", err
	}

	parsed, err := template.New(tmplName).Option("missingkey=error").Parse(string(rawTmpl))
	if err != nil {
		return "", fmt.Errorf("parse %s: %w", sourceDesc, err)
	}

	var buf bytes.Buffer
	if err := parsed.Execute(&buf, buildTemplateData(site)); err != nil {
		return "", fmt.Errorf("render %s: %w", sourceDesc, err)
	}
	return buf.String(), nil
}

func loadTemplateSource(site SiteConfig, tmplName string) ([]byte, string, error) {
	if strings.TrimSpace(site.ProjectDir) != "" {
		tmplDir := strings.TrimSpace(site.NginxTemplateDir)
		if tmplDir == "" {
			tmplDir = config.DefaultNginxTemplateDir
		}
		overridePath := filepath.Join(site.ProjectDir, filepath.FromSlash(tmplDir), tmplName)
		if data, err := os.ReadFile(overridePath); err == nil {
			return data, fmt.Sprintf("project override %q", overridePath), nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, "", fmt.Errorf("read project Nginx override %q: %w", overridePath, err)
		}
	}

	embeddedFS, err := site.Driver.ProxyTemplates("nginx")
	if err != nil {
		return nil, "", err
	}
	data, err := fs.ReadFile(embeddedFS, tmplName)
	if err != nil {
		return nil, "", fmt.Errorf("read embedded %s/%s: %w", site.Driver.Name(), tmplName, err)
	}
	return data, fmt.Sprintf("embedded %s/%s", site.Driver.Name(), tmplName), nil
}

// Install idempotently installs nginx, certbot, and python3-certbot-nginx on Ubuntu/Debian hosts.
func (n *Nginx) Install(ctx context.Context, runner Runner, _ *config.Config) error {
	script := strings.Join([]string{
		"export DEBIAN_FRONTEND=noninteractive",
		"if ! command -v nginx >/dev/null 2>&1 || ! command -v certbot >/dev/null 2>&1; then " +
			"apt-get update -qq && apt-get install -y -qq nginx certbot python3-certbot-nginx; " +
			"fi",
		"mkdir -p /var/www/html/.well-known/acme-challenge",
		"rm -f /etc/nginx/sites-enabled/default",
		"systemctl enable --now nginx",
	}, " && ")

	if _, err := runner.RunSudo(ctx, script); err != nil {
		return fmt.Errorf("install nginx and certbot: %w", err)
	}
	return nil
}

// SetupSite renders and activates both the upstream block and the HTTP (or SSL) site config,
// backing up any prior files and automatically rolling back if `nginx -t` fails.
func (n *Nginx) SetupSite(ctx context.Context, runner Runner, site SiteConfig) error {
	upstreamContent, err := n.RenderTemplate(site, upstreamTmplName)
	if err != nil {
		return err
	}
	siteTmpl := siteHTTPTmplName
	if site.EnableSSL {
		siteTmpl = siteSSLTmplName
	}
	siteContent, err := n.RenderTemplate(site, siteTmpl)
	if err != nil {
		return err
	}

	upstreamPath := upstreamConfPath(site.SanitizedDomain)
	availPath := siteAvailablePath(site.SanitizedDomain)
	enabledPath := siteEnabledPath(site.SanitizedDomain)

	applyScript := buildSafeNginxApplyScript([]fileWriteSpec{
		{path: upstreamPath, content: upstreamContent},
		{path: availPath, content: siteContent},
	}, availPath, enabledPath)

	if _, err := runner.RunSudo(ctx, applyScript); err != nil {
		return fmt.Errorf("apply nginx site configuration for %s: %w", site.Domain, err)
	}
	return nil
}

// SwitchUpstream updates `/etc/nginx/conf.d/<sanitized-domain>-upstream.conf` to site.ActivePort,
// validates with `nginx -t` (restoring the previous upstream on failure), and reloads Nginx.
func (n *Nginx) SwitchUpstream(ctx context.Context, runner Runner, site SiteConfig) error {
	upstreamContent, err := n.RenderTemplate(site, upstreamTmplName)
	if err != nil {
		return err
	}
	upstreamPath := upstreamConfPath(site.SanitizedDomain)
	applyScript := buildSafeNginxApplyScript([]fileWriteSpec{
		{path: upstreamPath, content: upstreamContent},
	}, "", "")

	if _, err := runner.RunSudo(ctx, applyScript); err != nil {
		return fmt.Errorf("switch nginx upstream for %s to port %d: %w", site.Domain, site.ActivePort, err)
	}
	return nil
}

// SetupSSL provisions a Let's Encrypt certificate covering primary and alias domains via Certbot,
// then switches the site config to HTTPS with automatic backup restoration if `nginx -t` fails.
func (n *Nginx) SetupSSL(ctx context.Context, runner Runner, site SiteConfig) error {
	email := strings.TrimSpace(site.SSLEmail)
	if email == "" {
		email = "admin@" + site.Domain
	}

	var domainArgs []string
	domainArgs = append(domainArgs, "-d "+transport.ShellQuote(site.Domain))
	for _, alias := range site.DomainAliases {
		domainArgs = append(domainArgs, "-d "+transport.ShellQuote(alias))
	}

	certbotCmd := fmt.Sprintf(
		"certbot certonly --nginx --non-interactive --agree-tos --keep-until-expiring --expand --email %s %s",
		transport.ShellQuote(email),
		strings.Join(domainArgs, " "),
	)
	if _, err := runner.RunSudo(ctx, certbotCmd); err != nil {
		return fmt.Errorf("obtain Let's Encrypt certificate via certbot: %w", err)
	}

	site.EnableSSL = true
	return n.SetupSite(ctx, runner, site)
}

// RemoveSite removes active Nginx site and upstream files and reloads Nginx cleanly (used by `destroy`).
func (n *Nginx) RemoveSite(ctx context.Context, runner Runner, sanitizedDomain string) error {
	cmd := fmt.Sprintf(
		"rm -f %s %s %s && nginx -t && systemctl reload nginx",
		transport.ShellQuote(siteEnabledPath(sanitizedDomain)),
		transport.ShellQuote(siteAvailablePath(sanitizedDomain)),
		transport.ShellQuote(upstreamConfPath(sanitizedDomain)),
	)
	if _, err := runner.RunSudo(ctx, cmd); err != nil {
		return fmt.Errorf("remove nginx configs for %s: %w", sanitizedDomain, err)
	}
	return nil
}

// SiteFilesExist reports whether any host Nginx file for sanitizedDomain still exists on disk
// (used by `cleanup` to verify `destroy` was executed first, and by `deploy` to detect recovery).
func (n *Nginx) SiteFilesExist(ctx context.Context, runner Runner, sanitizedDomain string) (bool, error) {
	cmd := fmt.Sprintf(
		"if [ -e %s ] || [ -L %s ] || [ -e %s ] || [ -e %s ]; then echo PRESENT; else echo ABSENT; fi",
		transport.ShellQuote(siteEnabledPath(sanitizedDomain)),
		transport.ShellQuote(siteEnabledPath(sanitizedDomain)),
		transport.ShellQuote(siteAvailablePath(sanitizedDomain)),
		transport.ShellQuote(upstreamConfPath(sanitizedDomain)),
	)
	out, err := runner.Run(ctx, cmd)
	if err != nil {
		return false, fmt.Errorf("inspect nginx site files: %w", err)
	}
	return strings.TrimSpace(out) == "PRESENT", nil
}

// DeleteCert deletes the Let's Encrypt certificate lineage for primaryDomain if present (used by `cleanup`).
func (n *Nginx) DeleteCert(ctx context.Context, runner Runner, primaryDomain string) error {
	certPath := fmt.Sprintf("/etc/letsencrypt/live/%s/fullchain.pem", primaryDomain)
	cmd := fmt.Sprintf(
		"if [ -e %s ]; then certbot delete --non-interactive --cert-name %s; fi",
		transport.ShellQuote(certPath),
		transport.ShellQuote(primaryDomain),
	)
	if _, err := runner.RunSudo(ctx, cmd); err != nil {
		return fmt.Errorf("delete Let's Encrypt certificate for %s: %w", primaryDomain, err)
	}
	return nil
}

// CheckStatus queries Nginx daemon state, site file presence, and Let's Encrypt certificate expiry.
func (n *Nginx) CheckStatus(ctx context.Context, runner Runner, primaryDomain, sanitizedDomain string) (Status, error) {
	var st Status
	if out, err := runner.Run(ctx, "systemctl is-active nginx 2>/dev/null || true"); err == nil {
		st.ServiceActive = strings.TrimSpace(out) == "active"
	}

	exists, err := n.SiteFilesExist(ctx, runner, sanitizedDomain)
	if err != nil {
		return st, err
	}
	st.SiteConfigured = exists

	certPath := fmt.Sprintf("/etc/letsencrypt/live/%s/fullchain.pem", primaryDomain)
	certCmd := fmt.Sprintf(
		"if [ -f %s ]; then openssl x509 -enddate -noout -in %s; else echo NO_CERT; fi",
		transport.ShellQuote(certPath),
		transport.ShellQuote(certPath),
	)
	out, err := runner.RunSudo(ctx, certCmd)
	if err == nil {
		trimmed := strings.TrimSpace(out)
		if trimmed != "" && trimmed != "NO_CERT" {
			st.CertExists = true
			if exp, pErr := parseOpenSSLEndDate(trimmed); pErr == nil {
				st.CertExpiresAt = exp
			}
		}
	}
	return st, nil
}

func parseOpenSSLEndDate(line string) (time.Time, error) {
	raw := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "notAfter="))
	layouts := []string{
		"Jan _2 15:04:05 2006 MST",
		"Jan 2 15:04:05 2006 MST",
		time.RFC3339,
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized openssl enddate %q", line)
}

type fileWriteSpec struct {
	path    string
	content string
}

// buildSafeNginxApplyScript generates a single atomic shell transaction that:
//  1. Backs up existing target files (`*.local-deploy.bak`),
//  2. Decodes base64 config payloads into place (`0644`),
//  3. Optionally updates the sites-enabled symlink,
//  4. Validates via `nginx -t` (restoring backups automatically if validation fails!),
//  5. Reloads Nginx via `systemctl reload nginx` and cleans up backup files.
func buildSafeNginxApplyScript(writes []fileWriteSpec, symlinkTarget, symlinkLink string) string {
	var steps []string
	steps = append(steps, "set -e")

	var rollbackSteps []string
	var cleanupSteps []string

	for _, w := range writes {
		qPath := transport.ShellQuote(w.path)
		qBak := transport.ShellQuote(w.path + ".local-deploy.bak")
		qTmp := transport.ShellQuote(w.path + ".local-deploy.tmp")
		b64 := base64.StdEncoding.EncodeToString([]byte(w.content))

		steps = append(steps, fmt.Sprintf("if [ -f %s ]; then cp -p %s %s; else rm -f %s; fi", qPath, qPath, qBak, qBak))
		steps = append(steps, fmt.Sprintf("printf '%%s' '%s' | base64 -d > %s && chmod 0644 %s && mv -f %s %s", b64, qTmp, qTmp, qTmp, qPath))

		rollbackSteps = append(rollbackSteps, fmt.Sprintf("if [ -f %s ]; then mv -f %s %s; else rm -f %s; fi", qBak, qBak, qPath, qPath))
		cleanupSteps = append(cleanupSteps, fmt.Sprintf("rm -f %s", qBak))
	}

	if symlinkTarget != "" && symlinkLink != "" {
		qTarget := transport.ShellQuote(symlinkTarget)
		qLink := transport.ShellQuote(symlinkLink)
		steps = append(steps, fmt.Sprintf("ln -sfn %s %s", qTarget, qLink))
	}

	rollbackBlock := strings.Join(rollbackSteps, "; ")
	steps = append(steps, fmt.Sprintf("if ! nginx -t; then %s; exit 1; fi", rollbackBlock))
	steps = append(steps, "systemctl reload nginx")
	steps = append(steps, cleanupSteps...)

	return strings.Join(steps, " && ")
}

func upstreamConfPath(sanitizedDomain string) string {
	return "/etc/nginx/conf.d/" + sanitizedDomain + "-upstream.conf"
}

func siteAvailablePath(sanitizedDomain string) string {
	return "/etc/nginx/sites-available/" + sanitizedDomain + ".conf"
}

func siteEnabledPath(sanitizedDomain string) string {
	return "/etc/nginx/sites-enabled/" + sanitizedDomain + ".conf"
}

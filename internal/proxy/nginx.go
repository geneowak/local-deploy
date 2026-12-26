package proxy

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/geneowak/local-deploy/internal/helper"
)

// Nginx implements Proxy with the host's nginx and certbot (Ubuntu/Debian).
type Nginx struct {
	host Runner
}

// NewNginx returns an nginx Proxy that runs commands through host.
func NewNginx(host Runner) *Nginx {
	return &Nginx{host: host}
}

var _ Proxy = (*Nginx)(nil)

// Files are a site's rendered nginx configuration files.
type Files struct {
	Upstream string // installed as /etc/nginx/conf.d/<name>-upstream.conf
	Site     string // installed as /etc/nginx/sites-available/<name>.conf
}

// templateData is the contract between local-deploy and every nginx template, including
// project overrides. Fields may be added but never renamed or removed.
type templateData struct {
	Domain            string
	SanitizedDomain   string
	DomainAliases     []string
	RedirectAliases   bool
	ServerNames       string // names the app is served on: Domain, plus aliases unless they redirect
	AliasServerNames  string // all aliases, space separated
	ActivePort        int
	ClientMaxBodySize string
}

// Render renders the site's upstream file and its HTTP or HTTPS (site.TLS) site file.
func Render(site Site) (Files, error) {
	data := templateData{
		Domain:            site.Domain,
		SanitizedDomain:   site.Name,
		DomainAliases:     site.Aliases,
		RedirectAliases:   site.RedirectAliases,
		ServerNames:       site.Domain,
		AliasServerNames:  strings.Join(site.Aliases, " "),
		ActivePort:        site.Port,
		ClientMaxBodySize: site.ClientMaxBodySize,
	}
	if !site.RedirectAliases && len(site.Aliases) > 0 {
		data.ServerNames += " " + data.AliasServerNames
	}

	upstream, err := render(site.Templates, UpstreamTemplate, data)
	if err != nil {
		return Files{}, err
	}
	siteTemplate := SiteHTTPTemplate
	if site.TLS {
		siteTemplate = SiteTLSTemplate
	}
	siteConf, err := render(site.Templates, siteTemplate, data)
	if err != nil {
		return Files{}, err
	}
	return Files{Upstream: upstream, Site: siteConf}, nil
}

// ValidateTemplates renders the site with and without TLS, so template mistakes surface
// before anything touches the host.
func ValidateTemplates(site Site) error {
	for _, tls := range []bool{false, true} {
		site.TLS = tls
		if _, err := Render(site); err != nil {
			return err
		}
	}
	return nil
}

func render(templates fs.FS, name string, data templateData) (string, error) {
	if templates == nil {
		return "", errors.New("no nginx templates configured")
	}
	src, err := fs.ReadFile(templates, name)
	if err != nil {
		return "", fmt.Errorf("read nginx template: %w", err)
	}
	tmpl, err := template.New(name).Option("missingkey=error").Parse(string(src))
	if err != nil {
		return "", fmt.Errorf("parse nginx template: %w", err)
	}
	var out bytes.Buffer
	if err := tmpl.Execute(&out, data); err != nil {
		return "", fmt.Errorf("render nginx template: %w", err)
	}
	return out.String(), nil
}

// SharedConfig is installed once per host as /etc/nginx/conf.d/00-local-deploy.conf. It
// holds what every site shares: nginx rejects a variable defined twice, so the WebSocket
// map cannot live in each site's files.
const SharedConfig = `# Managed by local-deploy: shared by every site on this host.

# The Connection header sent upstream: "upgrade" for WebSocket requests, otherwise empty,
# which lets nginx reuse upstream keepalive connections.
map $http_upgrade $local_deploy_connection_upgrade {
    default upgrade;
    ''      '';
}

# Requests for a name that no site serves, such as a bare IP address or a destroyed site
# whose DNS still points here, get no response instead of another site's content.
# nginx 1.18 lacks ssl_reject_handshake, so HTTPS uses a self-signed certificate. The listen
# options match the sites' (http2), as nginx applies them per address.
server {
    listen 80 default_server;
    listen [::]:80 default_server;
    server_name _;
    return 444;
}

server {
    listen 443 ssl http2 default_server;
    listen [::]:443 ssl http2 default_server;
    server_name _;
    ssl_certificate     /etc/nginx/local-deploy/default.crt;
    ssl_certificate_key /etc/nginx/local-deploy/default.key;
    return 444;
}
`

const (
	sharedConfigPath = "/etc/nginx/conf.d/00-local-deploy.conf"
	defaultCertDir   = "/etc/nginx/local-deploy"
	// acmeWebroot serves /.well-known/acme-challenge/ in every site's port 80 server.
	acmeWebroot = "/var/www/html"
)

// Install installs nginx and certbot when missing, replaces the distribution's default
// site with the shared local-deploy configuration, and enables nginx.
func (n *Nginx) Install(ctx context.Context) error {
	script := strings.Join([]string{
		"export DEBIAN_FRONTEND=noninteractive",
		"if ! command -v nginx >/dev/null 2>&1 || ! command -v certbot >/dev/null 2>&1 || ! command -v openssl >/dev/null 2>&1; then " +
			"apt-get -o Acquire::Retries=3 update -qq && apt-get -o Acquire::Retries=3 install -y -qq nginx certbot openssl; fi",
		"mkdir -p " + acmeWebroot + "/.well-known/acme-challenge " + defaultCertDir,
		fmt.Sprintf("if [ ! -f %[1]s/default.crt ]; then openssl req -x509 -nodes -newkey rsa:2048 -days 3650 -subj /CN=local-deploy-default "+
			"-keyout %[1]s/default.key -out %[1]s/default.crt 2>/dev/null && chmod 600 %[1]s/default.key; fi", defaultCertDir),
		"rm -f /etc/nginx/sites-enabled/default",
		// The shared file, kept only if nginx accepts it (for example, no other default_server).
		fmt.Sprintf("if [ -f %[1]s ]; then cp -p %[1]s %[1]s.bak; fi", sharedConfigPath),
		fmt.Sprintf("printf '%%s' %s > %s", quote(SharedConfig), sharedConfigPath),
		fmt.Sprintf("if ! nginx -t; then if [ -f %[1]s.bak ]; then mv -f %[1]s.bak %[1]s; else rm -f %[1]s; fi; exit 1; fi", sharedConfigPath),
		"rm -f " + sharedConfigPath + ".bak",
		"systemctl enable nginx",
		// nginx -t passed, so a failed start is usually a port that another server holds;
		// the journal says which.
		"{ systemctl reload-or-restart nginx || { journalctl -u nginx -n 15 --no-pager -o cat >&2; " +
			"echo 'nginx did not start; is another web server using port 80 or 443? (ss -ltnp)' >&2; exit 1; }; }",
	}, " && ")
	if _, err := n.host.RunSudo(ctx, script); err != nil {
		return fmt.Errorf("install nginx and certbot: %w", err)
	}
	return nil
}

// ApplySite installs the upstream and site files and enables the site.
func (n *Nginx) ApplySite(ctx context.Context, site Site) error {
	files, err := Render(site)
	if err != nil {
		return err
	}
	if err := n.apply(ctx, site, files.Upstream, files.Site); err != nil {
		return fmt.Errorf("apply nginx configuration for %s: %w", site.Domain, err)
	}
	return nil
}

// SwitchUpstream installs only the upstream file, leaving the site file (HTTP or HTTPS) as is.
func (n *Nginx) SwitchUpstream(ctx context.Context, site Site) error {
	files, err := Render(site)
	if err != nil {
		return err
	}
	if err := n.apply(ctx, site, files.Upstream, ""); err != nil {
		return fmt.Errorf("switch nginx upstream for %s to port %d: %w", site.Domain, site.Port, err)
	}
	return nil
}

// apply sends the files to the helper's nginx-apply action as base64 lines on stdin, so
// their content never appears in a command line. The helper installs them, runs
// `nginx -t`, restores the previous files if it fails, and reloads nginx.
func (n *Nginx) apply(ctx context.Context, site Site, upstream, siteFile string) error {
	if site.Root == "" {
		return errors.New("no deploy path configured")
	}
	input := "upstream " + base64.StdEncoding.EncodeToString([]byte(upstream)) + "\n"
	if siteFile != "" {
		input += "site " + base64.StdEncoding.EncodeToString([]byte(siteFile)) + "\n"
	}
	_, err := n.host.Privileged(ctx, helper.NginxApply, []string{site.Root, site.Name}, []byte(input))
	return err
}

// EnableTLS runs certbot for the domain and its aliases, then applies the HTTPS site file.
// Certbot answers the HTTP challenge from the webroot the site templates serve, so it never
// edits nginx files; its deploy hook reloads nginx after every renewal. Without an
// email it registers without one.
func (n *Nginx) EnableTLS(ctx context.Context, site Site, email string) error {
	var cmd strings.Builder
	cmd.WriteString("certbot certonly --webroot -w " + acmeWebroot +
		" --non-interactive --agree-tos --keep-until-expiring --deploy-hook 'systemctl reload nginx'" +
		// One certificate per site, under the name the templates use, whatever its aliases
		// are. Without these, dropping an alias would create a second one, <domain>-0001.
		" --cert-name " + quote(site.Domain) + " --renew-with-new-domains")
	if email != "" {
		cmd.WriteString(" --email " + quote(email))
	} else {
		cmd.WriteString(" --register-unsafely-without-email")
	}
	for _, d := range append([]string{site.Domain}, site.Aliases...) {
		cmd.WriteString(" -d " + quote(d))
	}
	if _, err := n.host.RunSudo(ctx, cmd.String()); err != nil {
		return fmt.Errorf("obtain a Let's Encrypt certificate with certbot: %w", err)
	}
	site.TLS = true
	return n.ApplySite(ctx, site)
}

// RemoveSite deletes the site's nginx files and reloads nginx.
func (n *Nginx) RemoveSite(ctx context.Context, site Site) error {
	if _, err := n.host.Privileged(ctx, helper.NginxRemove, []string{site.Root, site.Name}, nil); err != nil {
		return fmt.Errorf("remove nginx configuration for %s: %w", site.Domain, err)
	}
	return nil
}

// DeleteCertificate deletes the certificate lineage named after the site's domain, if present.
func (n *Nginx) DeleteCertificate(ctx context.Context, site Site) error {
	if _, err := n.host.Privileged(ctx, helper.CertDelete, []string{site.Root, site.Name}, nil); err != nil {
		return fmt.Errorf("delete the certificate for %s: %w", site.Domain, err)
	}
	return nil
}

// upstreamServer matches the server directive of a rendered upstream file.
var upstreamServer = regexp.MustCompile(`\bserver\s+127\.0\.0\.1:(\d+)`)

// Status reports nginx's state, whether any of the site's files exist, the port its
// upstream points at, and the certificate expiry.
func (n *Nginx) Status(ctx context.Context, site Site) (Status, error) {
	var st Status
	name := site.Name
	if out, err := n.host.Run(ctx, "systemctl is-active nginx 2>/dev/null || true"); err == nil {
		st.ServiceActive = strings.TrimSpace(out) == "active"
	}

	files := fmt.Sprintf("if [ -e %[1]s ] || [ -L %[1]s ] || [ -e %[2]s ] || [ -e %[3]s ]; then echo present; fi",
		quote(siteEnabledPath(name)), quote(siteAvailablePath(name)), quote(upstreamPath(name)))
	out, err := n.host.Run(ctx, files)
	if err != nil {
		return st, fmt.Errorf("inspect nginx site files: %w", err)
	}
	st.SiteConfigured = strings.TrimSpace(out) == "present"
	if out, err = n.host.Run(ctx, "cat "+quote(upstreamPath(name))+" 2>/dev/null || true"); err != nil {
		return st, fmt.Errorf("read the nginx upstream: %w", err)
	}
	if m := upstreamServer.FindStringSubmatch(out); m != nil {
		st.UpstreamPort, _ = strconv.Atoi(m[1])
	}

	// Certificates are readable by root only. Before `init` there is no site for the
	// helper to read, and so no certificate.
	if out, err := n.host.Privileged(ctx, helper.CertInfo, []string{site.Root, name}, nil); err == nil && strings.TrimSpace(out) != "" {
		st.CertExists = true
		if expiry, err := parseOpenSSLEndDate(out); err == nil {
			st.CertExpiresAt = expiry
		}
	}
	return st, nil
}

func parseOpenSSLEndDate(line string) (time.Time, error) {
	raw := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "notAfter="))
	for _, layout := range []string{"Jan _2 15:04:05 2006 MST", "Jan 2 15:04:05 2006 MST", time.RFC3339} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized openssl end date %q", line)
}

func upstreamPath(name string) string      { return "/etc/nginx/conf.d/" + name + "-upstream.conf" }
func siteAvailablePath(name string) string { return "/etc/nginx/sites-available/" + name + ".conf" }
func siteEnabledPath(name string) string   { return "/etc/nginx/sites-enabled/" + name + ".conf" }

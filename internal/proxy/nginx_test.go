package proxy_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/drivers"
	_ "github.com/geneowak/local-deploy/internal/drivers/go"
	_ "github.com/geneowak/local-deploy/internal/drivers/laravel"
	_ "github.com/geneowak/local-deploy/internal/drivers/spa"
	"github.com/geneowak/local-deploy/internal/proxy"
)

type recordedRunner struct {
	cmds     []string
	sudoCmds []string
	runOut   map[string]string
	sudoOut  string
	failSudo bool
}

func (r *recordedRunner) Run(_ context.Context, cmd string) (string, error) {
	r.cmds = append(r.cmds, cmd)
	for sub, out := range r.runOut {
		if strings.Contains(cmd, sub) {
			return out, nil
		}
	}
	return "", nil
}

func (r *recordedRunner) RunSudo(_ context.Context, cmd string) (string, error) {
	r.sudoCmds = append(r.sudoCmds, cmd)
	if r.failSudo {
		return "", errors.New("nginx -t failed")
	}
	return r.sudoOut, nil
}

func TestNewProxyAndDriverTemplatesPlusProjectOverride(t *testing.T) {
	if _, err := proxy.New("caddy"); err == nil {
		t.Fatal("expected unsupported webserver error")
	}
	p, err := proxy.New("nginx")
	if err != nil || p.Name() != "nginx" {
		t.Fatalf("New(nginx) = %v, %v", p, err)
	}
	ng := p.(*proxy.Nginx)

	// 1. Validate embedded templates across all 3 drivers with aliases enabled.
	for _, drv := range drivers.All() {
		site := proxy.SiteConfig{
			Driver:            drv,
			Domain:            "find-mass.com",
			SanitizedDomain:   "find-mass-com",
			DomainAliases:     []string{"www.find-mass.com"},
			RedirectAliases:   true,
			ActivePort:        8080,
			HealthPath:        drv.Defaults().HealthPath,
			ClientMaxBodySize: drv.Defaults().ClientMaxBodySize,
		}
		if err := ng.ValidateTemplates(site); err != nil {
			t.Fatalf("%s ValidateTemplates failed: %v", drv.Name(), err)
		}
	}

	// 2. Project-local .deploy/nginx/site_http.conf.tmpl overrides driver default while upstream falls back.
	projectDir := t.TempDir()
	overrideDir := filepath.Join(projectDir, ".deploy", "nginx")
	if err := os.MkdirAll(overrideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	customHTTP := "# CUSTOM PROJECT OVERRIDE FOR {{.Domain}} ON PORT {{.ActivePort}}\n"
	if err := os.WriteFile(filepath.Join(overrideDir, "site_http.conf.tmpl"), []byte(customHTTP), 0o644); err != nil {
		t.Fatal(err)
	}

	laravelDrv, _ := drivers.Get("laravel")
	site := proxy.SiteConfig{
		Driver:          laravelDrv,
		ProjectDir:      projectDir,
		Domain:          "find-mass.com",
		SanitizedDomain: "find-mass-com",
		ActivePort:      8082,
	}

	renderedHTTP, err := ng.RenderTemplate(site, "site_http.conf.tmpl")
	if err != nil {
		t.Fatalf("RenderTemplate override error: %v", err)
	}
	if !strings.Contains(renderedHTTP, "# CUSTOM PROJECT OVERRIDE FOR find-mass.com ON PORT 8082") {
		t.Fatalf("project override was not applied:\n%s", renderedHTTP)
	}

	renderedUpstream, err := ng.RenderTemplate(site, "upstream.conf.tmpl")
	if err != nil || !strings.Contains(renderedUpstream, "127.0.0.1:8082") {
		t.Fatalf("fallback embedded upstream failed: %v\n%s", err, renderedUpstream)
	}
}

func TestNginxLifecycleCommandsAndCertStatus(t *testing.T) {
	ng := proxy.NewNginx()
	spaDrv, _ := drivers.Get("spa")
	runner := &recordedRunner{
		runOut: map[string]string{
			"systemctl is-active nginx": "active\n",
			"PRESENT":                   "PRESENT\n",
		},
		sudoOut: "notAfter=Feb 11 23:59:59 2027 GMT\n",
	}

	if err := ng.Install(context.Background(), runner, &config.Config{}); err != nil {
		t.Fatalf("Install error: %v", err)
	}

	site := proxy.SiteConfig{
		Driver:          spaDrv,
		Domain:          "app.example.com",
		SanitizedDomain: "app-example-com",
		DomainAliases:   []string{"www.app.example.com"},
		RedirectAliases: true,
		ActivePort:      8080,
		SSLEmail:        "ops@example.com",
	}

	if err := ng.SetupSite(context.Background(), runner, site); err != nil {
		t.Fatalf("SetupSite error: %v", err)
	}
	if err := ng.SwitchUpstream(context.Background(), runner, site); err != nil {
		t.Fatalf("SwitchUpstream error: %v", err)
	}
	if err := ng.SetupSSL(context.Background(), runner, site); err != nil {
		t.Fatalf("SetupSSL error: %v", err)
	}

	// Verify SAN certbot invocation included both primary domain and www alias, plus nginx -t backup rollback logic.
	joinedSudo := strings.Join(runner.sudoCmds, "\n")
	if !strings.Contains(joinedSudo, "certbot certonly --nginx") ||
		!strings.Contains(joinedSudo, "'app.example.com'") ||
		!strings.Contains(joinedSudo, "'www.app.example.com'") ||
		!strings.Contains(joinedSudo, "if ! nginx -t; then") {
		t.Fatalf("unexpected sudo commands:\n%s", joinedSudo)
	}

	st, err := ng.CheckStatus(context.Background(), runner, "app.example.com", "app-example-com")
	if err != nil {
		t.Fatalf("CheckStatus error: %v", err)
	}
	if !st.ServiceActive || !st.SiteConfigured || !st.CertExists || st.CertExpiresAt.Year() != 2027 {
		t.Fatalf("unexpected status: %+v", st)
	}

	if err := ng.RemoveSite(context.Background(), runner, "app-example-com"); err != nil {
		t.Fatalf("RemoveSite error: %v", err)
	}
	if err := ng.DeleteCert(context.Background(), runner, "app.example.com"); err != nil {
		t.Fatalf("DeleteCert error: %v", err)
	}
}

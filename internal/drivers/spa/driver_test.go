package spa_test

import (
	"bytes"
	"strings"
	"testing"
	"text/template"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/drivers/spa"
)

func TestSPADriver_MultiPrefixBuildArgsAndEmptyRuntimeEnv(t *testing.T) {
	d := spa.New()
	defs := d.Defaults()
	if defs.ContainerPort != 8080 || defs.ContainerUID != 101 || defs.DisableRollback {
		t.Fatalf("unexpected SPA defaults: %+v", defs)
	}

	// Empty runtime .env must succeed on SPA.
	if warnings, err := d.ValidateConfig(&config.Config{}, map[string]string{}, ""); err != nil || len(warnings) != 0 {
		t.Fatalf("ValidateConfig empty env failed: warnings=%v err=%v", warnings, err)
	}

	dockerfile := `
FROM node:22-alpine AS build
ARG VITE_API_URL
ARG PUBLIC_SENTRY_DSN
ARG REACT_APP_ENV
ARG NEXT_PUBLIC_CDN
ARG NUXT_PUBLIC_BASE
ARG VITE_CLIENT_SECRET_TOKEN
`
	appEnv := map[string]string{
		"VITE_API_URL":             "https://api.example.com",
		"PUBLIC_SENTRY_DSN":        "https://dsn",
		"REACT_APP_ENV":            "production",
		"NEXT_PUBLIC_CDN":          "https://cdn.example.com",
		"NUXT_PUBLIC_BASE":         "/",
		"VITE_CLIENT_SECRET_TOKEN": "not-really-secret",
		"RUNTIME_IGNORED":          "ignored",
	}

	args, warnings, err := d.ExtractBuildArgs(appEnv, nil, dockerfile)
	if err != nil {
		t.Fatalf("ExtractBuildArgs error: %v", err)
	}
	if len(args) != 6 {
		t.Fatalf("expected 6 build args, got %d: %#v", len(args), args)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "VITE_CLIENT_SECRET_TOKEN") {
		t.Fatalf("expected secret-in-bundle warning, got: %v", warnings)
	}

	if _, _, err := d.ExtractBuildArgs(map[string]string{"VITE_MISSING": "1"}, nil, dockerfile); err == nil {
		t.Fatal("expected error for missing VITE_MISSING ARG")
	}
	if d.Name() != "spa" || d.Description() == "" {
		t.Fatalf("unexpected Name/Description: %q / %q", d.Name(), d.Description())
	}
	if _, err := d.ProxyTemplates("caddy"); err == nil {
		t.Fatal("expected unsupported webserver error")
	}
	if m, n := d.OnEnvMerge(nil, nil); m != nil || n != nil {
		t.Fatalf("unexpected OnEnvMerge: %v %v", m, n)
	}
	if err := d.PrepareServer(t.Context(), nil, nil, nil, nil); err != nil {
		t.Fatalf("unexpected PrepareServer: %v", err)
	}
	if _, err := d.ExampleFS().Open(".env.deploy.example"); err != nil {
		t.Fatalf("ExampleFS missing .env.deploy.example: %v", err)
	}
}

func TestSPADriver_NginxTemplatesRenderCleanly(t *testing.T) {
	d := spa.New()
	tmplFS, err := d.ProxyTemplates("nginx")
	if err != nil {
		t.Fatalf("ProxyTemplates(nginx) error: %v", err)
	}

	data := map[string]any{
		"Domain":            "app.example.com",
		"SanitizedDomain":   "app-example-com",
		"UnderscoreDomain":  "app_example_com",
		"ServerNames":       "app.example.com",
		"AliasServerNames":  "",
		"RedirectAliases":   true,
		"ActivePort":        8082,
		"HealthPath":        "/",
		"ClientMaxBodySize": "5m",
	}

	for _, name := range []string{"upstream.conf.tmpl", "site_http.conf.tmpl", "site_ssl.conf.tmpl"} {
		tmpl, err := template.ParseFS(tmplFS, name)
		if err != nil {
			t.Fatalf("parse %s failed: %v", name, err)
		}
		var buf bytes.Buffer
		if err := tmpl.Execute(&buf, data); err != nil {
			t.Fatalf("execute %s failed: %v", name, err)
		}
		if name == "site_http.conf.tmpl" && !strings.Contains(buf.String(), "Permissions-Policy") {
			t.Fatalf("expected SPA Permissions-Policy header in %s", name)
		}
	}
}

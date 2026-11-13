package laravel_test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"text/template"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/drivers/laravel"
)

type mockRunner struct {
	sudoCmds []string
}

func (m *mockRunner) Run(_ context.Context, _ string) (string, error) {
	return "", nil
}

func (m *mockRunner) RunSudo(_ context.Context, cmd string) (string, error) {
	m.sudoCmds = append(m.sudoCmds, cmd)
	return "", nil
}

func TestLaravelDriver_DefaultsAndValidation(t *testing.T) {
	d := laravel.New()
	defs := d.Defaults()
	if defs.ContainerPort != 8080 || defs.ContainerUID != 1337 || defs.HealthPath != "/up" || !defs.DisableRollback {
		t.Fatalf("unexpected defaults: %+v", defs)
	}

	if _, err := d.ValidateConfig(&config.Config{}, map[string]string{}, ""); err == nil {
		t.Fatal("expected error when APP_KEY and APP_URL are missing")
	}

	warnings, err := d.ValidateConfig(&config.Config{}, map[string]string{
		"APP_KEY":   "base64:123=",
		"APP_URL":   "https://find-mass.com",
		"APP_ENV":   "production",
		"APP_DEBUG": "true",
	}, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "APP_DEBUG=true") {
		t.Fatalf("expected production APP_DEBUG warning, got: %v", warnings)
	}

	args, buildWarnings, err := d.ExtractBuildArgs(
		map[string]string{"VITE_APP_NAME": "App", "VITE_STRIPE_SECRET": "sk_test", "DB_PASS": "secret"},
		nil,
		"FROM node:22-alpine\nARG VITE_APP_NAME\nARG VITE_STRIPE_SECRET\n",
	)
	if err != nil || len(args) != 2 || len(buildWarnings) != 1 {
		t.Fatalf("ExtractBuildArgs unexpected: args=%#v warnings=%v err=%v", args, buildWarnings, err)
	}
	if _, _, err := d.ExtractBuildArgs(map[string]string{"VITE_UNDECLARED": "1"}, nil, "FROM php:8.4-fpm-alpine\n"); err == nil {
		t.Fatal("expected missing VITE_UNDECLARED ARG error")
	}
	if d.Name() != "laravel" || d.Description() == "" {
		t.Fatalf("unexpected Name/Description: %q / %q", d.Name(), d.Description())
	}
	if _, err := d.ExampleFS().Open(".env.deploy.example"); err != nil {
		t.Fatalf("ExampleFS missing .env.deploy.example: %v", err)
	}
}

func TestLaravelDriver_OnEnvMergeRotatesAppKeyIdempotently(t *testing.T) {
	d := laravel.New()

	// Rotation 1: key1 -> key2
	m1, notes1 := d.OnEnvMerge(
		map[string]string{"APP_KEY": "base64:key1="},
		map[string]string{"APP_KEY": "base64:key2="},
	)
	if m1["APP_PREVIOUS_KEYS"] != "base64:key1=" || len(notes1) != 1 {
		t.Fatalf("rotation 1 failed: %#v, notes=%v", m1, notes1)
	}

	// Unchanged deploy: key2 -> key2 must not duplicate keys
	mSame, notesSame := d.OnEnvMerge(m1, map[string]string{"APP_KEY": "base64:key2="})
	if mSame["APP_PREVIOUS_KEYS"] != "base64:key1=" || len(notesSame) != 0 {
		t.Fatalf("idempotent deploy altered APP_PREVIOUS_KEYS: %#v, notes=%v", mSame, notesSame)
	}

	// Rotation 2: key2 -> key3 prepends key2 without duplicating key1
	m2, _ := d.OnEnvMerge(mSame, map[string]string{"APP_KEY": "base64:key3="})
	if m2["APP_PREVIOUS_KEYS"] != "base64:key2=,base64:key1=" {
		t.Fatalf("rotation 2 failed: got %q", m2["APP_PREVIOUS_KEYS"])
	}

	// Rotating back to key1 removes key1 from APP_PREVIOUS_KEYS while retaining key3 and key2
	mBack, _ := d.OnEnvMerge(m2, map[string]string{"APP_KEY": "base64:key1="})
	if mBack["APP_PREVIOUS_KEYS"] != "base64:key3=,base64:key2=" {
		t.Fatalf("rotate-back failed: got %q", mBack["APP_PREVIOUS_KEYS"])
	}
}

func TestLaravelDriver_PrepareServerCreatesStorageAndTouchesSQLite(t *testing.T) {
	d := laravel.New()
	runner := &mockRunner{}
	cfg := &config.Config{
		DeployPath:      "/opt/deployments",
		SanitizedDomain: "find-mass-com",
		ContainerUID:    1337,
		ContainerGID:    1000,
	}

	err := d.PrepareServer(context.Background(), runner, cfg, nil, []string{
		"./data/storage",
		"data/db/database.sqlite",
	})
	if err != nil {
		t.Fatalf("PrepareServer error: %v", err)
	}
	if len(runner.sudoCmds) != 2 {
		t.Fatalf("expected 2 sudo commands (storage + sqlite), got %d: %v", len(runner.sudoCmds), runner.sudoCmds)
	}
	if !strings.Contains(runner.sudoCmds[0], "data/storage/framework/sessions") || !strings.Contains(runner.sudoCmds[0], "1337:1000") {
		t.Fatalf("unexpected storage cmd: %s", runner.sudoCmds[0])
	}
	if !strings.Contains(runner.sudoCmds[1], "touch '/opt/deployments/find-mass-com/data/db/database.sqlite'") ||
		!strings.Contains(runner.sudoCmds[1], "chmod 0664") {
		t.Fatalf("unexpected sqlite cmd: %s", runner.sudoCmds[1])
	}
}

func TestLaravelDriver_NginxTemplatesRenderCleanly(t *testing.T) {
	d := laravel.New()
	if _, err := d.ProxyTemplates("caddy"); err == nil {
		t.Fatal("expected unsupported webserver error")
	}

	tmplFS, err := d.ProxyTemplates("nginx")
	if err != nil {
		t.Fatalf("ProxyTemplates(nginx) error: %v", err)
	}

	data := map[string]any{
		"Domain":            "find-mass.com",
		"SanitizedDomain":   "find-mass-com",
		"UnderscoreDomain":  "find_mass_com",
		"ServerNames":       "find-mass.com",
		"AliasServerNames":  "www.find-mass.com",
		"RedirectAliases":   true,
		"ActivePort":        8080,
		"HealthPath":        "/up",
		"ClientMaxBodySize": "50m",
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
		rendered := buf.String()
		if name == "site_ssl.conf.tmpl" {
			if !strings.Contains(rendered, "X-Forwarded-Host") ||
				!strings.Contains(rendered, "return 301 https://find-mass.com$request_uri;") ||
				!strings.Contains(rendered, "client_max_body_size 50m;") {
				t.Fatalf("unexpected laravel %s output:\n%s", name, rendered)
			}
		}
	}
}

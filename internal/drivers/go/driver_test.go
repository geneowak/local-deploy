package godriver_test

import (
	"bytes"
	"strings"
	"testing"
	"text/template"
	"time"

	godriver "github.com/geneowak/local-deploy/internal/drivers/go"
)

func TestGoDriver_AutomaticBuildMetadataAndDefaults(t *testing.T) {
	d := godriver.New()
	d.GitCommitResolver = func() string { return "abc1234" }
	d.NowUTC = func() time.Time { return time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC) }

	defs := d.Defaults()
	if defs.ContainerPort != 8080 || defs.ContainerUID != 65532 || defs.HealthPath != "/health" || !defs.DisableRollback {
		t.Fatalf("unexpected Go defaults: %+v", defs)
	}

	dockerfile := `
FROM golang:1.27-alpine AS builder
ARG BUILD_TAGS
ARG VERSION
ARG COMMIT_SHA
ARG BUILD_TIME
`
	args, _, err := d.ExtractBuildArgs(map[string]string{
		"BUILD_TAGS": "netgo",
		"PORT":       "8080",
	}, nil, dockerfile)
	if err != nil {
		t.Fatalf("ExtractBuildArgs error: %v", err)
	}

	if args["BUILD_TAGS"] != "netgo" ||
		args["VERSION"] != "dev" ||
		args["COMMIT_SHA"] != "abc1234" ||
		args["BUILD_TIME"] != "2026-11-13T12:00:00Z" {
		t.Fatalf("unexpected Go build args: %#v", args)
	}

	// Explicit env values override auto-generated metadata.
	argsOverride, _, err := d.ExtractBuildArgs(map[string]string{
		"VERSION":    "v1.4.2",
		"COMMIT_SHA": "deadbeef",
	}, nil, dockerfile)
	if err != nil {
		t.Fatal(err)
	}
	if argsOverride["VERSION"] != "v1.4.2" || argsOverride["COMMIT_SHA"] != "deadbeef" {
		t.Fatalf("explicit metadata override failed: %#v", argsOverride)
	}

	// Missing BUILD_* ARG in Dockerfile must fail.
	if _, _, err := d.ExtractBuildArgs(map[string]string{"BUILD_MISSING": "1"}, nil, dockerfile); err == nil {
		t.Fatal("expected error for missing BUILD_MISSING ARG")
	}

	// Verify remaining interface methods & ExampleFS.
	if d.Name() != "go" || d.Description() == "" {
		t.Fatalf("unexpected Name/Description: %q / %q", d.Name(), d.Description())
	}
	if _, err := d.ProxyTemplates("caddy"); err == nil {
		t.Fatal("expected unsupported webserver error")
	}
	if warnings, err := d.ValidateConfig(nil, nil, ""); err != nil || len(warnings) != 0 {
		t.Fatalf("ValidateConfig unexpected: %v, %v", warnings, err)
	}
	if m, notes := d.OnEnvMerge(nil, nil); m != nil || notes != nil {
		t.Fatalf("OnEnvMerge unexpected: %v, %v", m, notes)
	}
	if err := d.PrepareServer(t.Context(), nil, nil, nil, nil); err != nil {
		t.Fatalf("PrepareServer unexpected: %v", err)
	}
	if _, err := d.ExampleFS().Open(".env.deploy.example"); err != nil {
		t.Fatalf("ExampleFS missing .env.deploy.example: %v", err)
	}

	// Default New() git resolver runs cleanly inside git repo.
	realDriver := godriver.New()
	realArgs, _, err := realDriver.ExtractBuildArgs(nil, nil, "FROM alpine\nARG COMMIT_SHA\n")
	if err != nil || realArgs["COMMIT_SHA"] == "" {
		t.Fatalf("default git SHA resolver failed: %#v, err=%v", realArgs, err)
	}
}

func TestGoDriver_NginxTemplatesIncludeKeepaliveAndStreaming(t *testing.T) {
	d := godriver.New()
	tmplFS, err := d.ProxyTemplates("nginx")
	if err != nil {
		t.Fatalf("ProxyTemplates(nginx) error: %v", err)
	}

	data := map[string]any{
		"Domain":            "api.example.com",
		"SanitizedDomain":   "api-example-com",
		"UnderscoreDomain":  "api_example_com",
		"ServerNames":       "api.example.com www.api.example.com",
		"AliasServerNames":  "www.api.example.com",
		"RedirectAliases":   false,
		"ActivePort":        8084,
		"HealthPath":        "/health",
		"ClientMaxBodySize": "20m",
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
		if name == "upstream.conf.tmpl" && !strings.Contains(rendered, "keepalive 32;") {
			t.Fatalf("expected keepalive 32 in Go upstream template:\n%s", rendered)
		}
		if name == "site_ssl.conf.tmpl" && !strings.Contains(rendered, "proxy_request_buffering off;") {
			t.Fatalf("expected proxy_request_buffering off in Go SSL template:\n%s", rendered)
		}
	}
}

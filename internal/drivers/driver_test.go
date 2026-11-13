package drivers_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/drivers"
	_ "github.com/geneowak/local-deploy/internal/drivers/go"
	_ "github.com/geneowak/local-deploy/internal/drivers/laravel"
	_ "github.com/geneowak/local-deploy/internal/drivers/spa"
)

func TestRegistryContainsAllFirstPartyDrivers(t *testing.T) {
	all := drivers.All()
	var names []string
	for _, d := range all {
		names = append(names, d.Name())
	}
	want := []string{"go", "laravel", "spa"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("registered drivers = %v, want %v", names, want)
	}
}

func TestParseDockerfileARGs(t *testing.T) {
	dockerfile := `
# syntax=docker/dockerfile:1
FROM node:22-alpine AS assets
ARG VITE_APP_NAME="My#App"
ARG VITE_PUSHER_KEY VITE_PUSHER_CLUSTER=mt1 # inline comment
ARG \
    MULTI_LINE_ARG=default_val

FROM php:8.4-fpm-alpine
ARG APP_BUILD_ID
`
	got := drivers.ParseDockerfileARGs(dockerfile)
	for _, expected := range []string{
		"VITE_APP_NAME",
		"VITE_PUSHER_KEY",
		"VITE_PUSHER_CLUSTER",
		"MULTI_LINE_ARG",
		"APP_BUILD_ID",
	} {
		if !got[expected] {
			t.Errorf("expected ARG %q to be detected; got map: %#v", expected, got)
		}
	}
}

func TestCollectPrefixedBuildArgs_DetectsMissingDockerfileARG(t *testing.T) {
	appEnv := map[string]string{
		"VITE_API_URL":     "https://api.example.com",
		"VITE_MISSING_ARG": "123",
		"DB_PASSWORD":      "runtime-only",
	}
	dockerfile := "FROM node:22-alpine\nARG VITE_API_URL\n"

	_, err := drivers.CollectPrefixedBuildArgs(appEnv, []string{"VITE_"}, nil, dockerfile)
	if err == nil || !strings.Contains(err.Error(), "VITE_MISSING_ARG") {
		t.Fatalf("expected missing ARG error for VITE_MISSING_ARG, got: %v", err)
	}
}

func TestCollectPrefixedBuildArgs_DetectsUndefinedExtraBuildArg(t *testing.T) {
	appEnv := map[string]string{"VITE_API_URL": "https://api.example.com"}
	dockerfile := "FROM node:22-alpine\nARG VITE_API_URL\nARG EXTRA_NOT_SET\n"

	_, err := drivers.CollectPrefixedBuildArgs(appEnv, []string{"VITE_"}, []string{"EXTRA_NOT_SET"}, dockerfile)
	if err == nil || !strings.Contains(err.Error(), "EXTRA_NOT_SET") {
		t.Fatalf("expected undefined DEPLOY_BUILD_ARGS error, got: %v", err)
	}
}

func TestEvaluateRollback_AllModes(t *testing.T) {
	laravelDriver, _ := drivers.Get("laravel")
	goDriver, _ := drivers.Get("go")
	spaDriver, _ := drivers.Get("spa")

	// 1. Laravel (RollbackForbidden): blocked unconditionally, even with DisableRollback=false and --force.
	_, err := drivers.EvaluateRollback(laravelDriver, &config.Config{DisableRollback: false, Force: true})
	if err == nil || !strings.Contains(err.Error(), "fix forward") {
		t.Fatalf("expected laravel rollback to be unconditionally blocked, got: %v", err)
	}

	// 2. Go (RollbackGuarded):
	// 2a. Blocked by default when DisableRollback=true (even with --force).
	_, err = drivers.EvaluateRollback(goDriver, &config.Config{DisableRollback: true, Force: true})
	if err == nil || !strings.Contains(err.Error(), "DEPLOY_DISABLE_ROLLBACK=false") {
		t.Fatalf("expected go rollback with DisableRollback=true to fail, got: %v", err)
	}
	// 2b. Blocked when DisableRollback=false if --force is omitted.
	_, err = drivers.EvaluateRollback(goDriver, &config.Config{DisableRollback: false, Force: false})
	if err == nil || !strings.Contains(err.Error(), "requires --force") {
		t.Fatalf("expected go rollback without --force to fail, got: %v", err)
	}
	// 2c. Permitted ONLY when DisableRollback=false AND --force=true, still requiring migration warning confirmation!
	dec, err := drivers.EvaluateRollback(goDriver, &config.Config{DisableRollback: false, Force: true})
	if err != nil {
		t.Fatalf("expected go rollback with DisableRollback=false + --force to be permitted, got: %v", err)
	}
	if !dec.RequiresMigrationWarningConfirm || dec.MigrationWarningMessage == "" {
		t.Fatalf("expected migration warning confirmation requirement, got: %+v", dec)
	}

	// 3. SPA (RollbackAllowed):
	// 3a. Allowed by default, requiring standard y/N confirmation when --force=false.
	spaDec, err := drivers.EvaluateRollback(spaDriver, &config.Config{DisableRollback: false, Force: false})
	if err != nil || !spaDec.RequiresStandardConfirm || spaDec.RequiresMigrationWarningConfirm {
		t.Fatalf("unexpected SPA default rollback decision: %+v, err=%v", spaDec, err)
	}
	// 3b. Allowed without prompt when --force=true.
	spaForced, err := drivers.EvaluateRollback(spaDriver, &config.Config{DisableRollback: false, Force: true})
	if err != nil || spaForced.RequiresStandardConfirm || spaForced.RequiresMigrationWarningConfirm {
		t.Fatalf("unexpected SPA --force rollback decision: %+v, err=%v", spaForced, err)
	}
	// 3c. Blocked if user explicitly sets DEPLOY_DISABLE_ROLLBACK=true.
	if _, err := drivers.EvaluateRollback(spaDriver, &config.Config{DisableRollback: true, Force: true}); err == nil {
		t.Fatal("expected SPA rollback to fail when DisableRollback=true")
	}
}

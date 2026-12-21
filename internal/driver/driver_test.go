package driver_test

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/geneowak/local-deploy/internal/driver"
)

func TestParseDockerfileArgs(t *testing.T) {
	dockerfile := "# syntax=docker/dockerfile:1\r\n" + `FROM node:22-alpine AS assets
ARG VITE_APP_NAME="My#App"
ARG VITE_PUSHER_KEY VITE_PUSHER_CLUSTER=mt1 # inline comment
arg	lower_tab
ARG \
    MULTI_LINE_ARG=default_val
# ARG COMMENTED_OUT
RUN echo "ARG NOT_AN_ARG"
ARG QUOTED="a \" b" AFTER_QUOTE

FROM php:8.4-fpm-alpine
ARG APP_BUILD_ID`
	got := slices.Sorted(maps.Keys(driver.ParseDockerfileArgs(dockerfile)))
	want := []string{"AFTER_QUOTE", "APP_BUILD_ID", "MULTI_LINE_ARG", "QUOTED", "VITE_APP_NAME", "VITE_PUSHER_CLUSTER", "VITE_PUSHER_KEY", "lower_tab"}
	if !slices.Equal(got, want) {
		t.Fatalf("ParseDockerfileArgs = %q\nwant %q", got, want)
	}
}

func TestBuildArgs(t *testing.T) {
	var gotInput driver.BuildInput
	d := &driver.Driver{
		Name:             "test",
		BuildArgPrefixes: []string{"VITE_"},
		Hooks: driver.Hooks{ExtraBuildArgs: func(_ context.Context, in driver.BuildInput) (map[string]string, error) {
			gotInput = in
			return map[string]string{"COMMIT_SHA": "abc123", "VITE_API_URL": "ignored: env wins", "NOT_DECLARED": "dropped"}, nil
		}},
	}
	env := map[string]string{"VITE_API_URL": "https://api.example.com", "VITE_PRIVATE_TOKEN": "x", "SENTRY_RELEASE": "1.2", "DB_PASSWORD": "runtime only"}
	dockerfile := "FROM node\nARG VITE_API_URL\nARG VITE_PRIVATE_TOKEN\nARG SENTRY_RELEASE\nARG COMMIT_SHA\n"

	args, warnings, err := d.BuildArgs(t.Context(), "/project", env, []string{"SENTRY_RELEASE"}, dockerfile)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"VITE_API_URL": "https://api.example.com", "VITE_PRIVATE_TOKEN": "x", "SENTRY_RELEASE": "1.2", "COMMIT_SHA": "abc123"}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("BuildArgs = %v, want %v", args, want)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "VITE_PRIVATE_TOKEN") {
		t.Fatalf("warnings = %q", warnings)
	}
	if gotInput.ProjectDir != "/project" || !gotInput.DeclaredArgs["COMMIT_SHA"] || gotInput.Env["DB_PASSWORD"] != "runtime only" {
		t.Fatalf("hook input = %+v", gotInput)
	}

	errorCases := []struct {
		name       string
		env        map[string]string
		extra      []string
		dockerfile string
		hookErr    error
		want       string
	}{
		{"missing ARG", map[string]string{"VITE_X": "1"}, nil, "FROM node\n", nil, "no ARG for build arg(s) VITE_X"},
		{"extra key not in env", map[string]string{}, []string{"MISSING"}, "FROM node\nARG MISSING\n", nil, "does not set: MISSING"},
		{"hook error", map[string]string{}, nil, "FROM node\n", errors.New("boom"), "test driver build args: boom"},
	}
	for _, c := range errorCases {
		t.Run(c.name, func(t *testing.T) {
			d := &driver.Driver{Name: "test", BuildArgPrefixes: []string{"VITE_"}}
			if c.hookErr != nil {
				d.Hooks.ExtraBuildArgs = func(context.Context, driver.BuildInput) (map[string]string, error) { return nil, c.hookErr }
			}
			if _, _, err := d.BuildArgs(t.Context(), "", c.env, c.extra, c.dockerfile); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error = %v, want %q", err, c.want)
			}
		})
	}
}

func TestValidate(t *testing.T) {
	d := &driver.Driver{Name: "laravel", RequiredEnv: []string{"APP_KEY", "APP_URL"}}
	if _, err := d.Validate(map[string]string{"APP_KEY": " ", "APP_URL": "https://example.com"}); err == nil || !strings.Contains(err.Error(), "APP_KEY") {
		t.Fatalf("Validate missing = %v", err)
	}
	if w, err := d.Validate(map[string]string{"APP_KEY": "k", "APP_URL": "u"}); err != nil || w != nil {
		t.Fatalf("Validate without hook = %v, %v", w, err)
	}
	d.Hooks.Validate = func(env map[string]string) ([]string, error) { return []string{"careful: " + env["APP_URL"]}, nil }
	if w, err := d.Validate(map[string]string{"APP_KEY": "k", "APP_URL": "u"}); err != nil || !slices.Equal(w, []string{"careful: u"}) {
		t.Fatalf("Validate with hook = %v, %v", w, err)
	}
}

func TestPathValidate(t *testing.T) {
	valid := []driver.Path{
		{Rel: "data/storage", Kind: driver.Dir, Mode: 0o775},
		{Rel: "data/db/app.sqlite", Kind: driver.File, Mode: 0o664},
	}
	for _, p := range valid {
		if err := p.Validate(); err != nil {
			t.Errorf("%+v: %v", p, err)
		}
	}
	invalid := []driver.Path{
		{Rel: "", Mode: 0o755},
		{Rel: "/data/x", Mode: 0o755},
		{Rel: "data/../etc", Mode: 0o755},
		{Rel: "data/./x", Mode: 0o755},
		{Rel: "shared/.env", Mode: 0o600},
		{Rel: "data", Mode: 0o755},
		{Rel: `data\x`, Mode: 0o755},
		{Rel: "data/x", Mode: 0},
		{Rel: "data/x", Mode: fs.ModeSetuid | 0o755},
		{Rel: "data/x", Kind: driver.PathKind(7), Mode: 0o755},
	}
	for _, p := range invalid {
		if err := p.Validate(); err == nil {
			t.Errorf("%+v: expected an error", p)
		}
	}
}

func TestStringers(t *testing.T) {
	if driver.RollbackGuarded.String() != "guarded" || driver.RollbackMode(9).String() != "RollbackMode(9)" ||
		driver.File.String() != "file" || driver.Dir.String() != "dir" {
		t.Fatal("unexpected String output")
	}
}

func TestMustSub(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("MustSub with an invalid dir did not panic")
		}
	}()
	driver.MustSub(fstestEmpty{}, "../bad")
}

type fstestEmpty struct{}

func (fstestEmpty) Open(string) (fs.File, error) { return nil, fs.ErrNotExist }

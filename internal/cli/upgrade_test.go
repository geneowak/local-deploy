package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/geneowak/local-deploy/internal/selfupdate"
	"github.com/geneowak/local-deploy/internal/ui"
)

const (
	oldCommit = "v0.0.0-20261221222628-f85f70d98d35"
	newCommit = "v0.0.0-20261221224219-4ceab300be98"
)

// updatable gives ta a binary of build b, installed with a fake go command that finds latest.
func updatable(t *testing.T, ta *testApp, b selfupdate.Build, latest string) {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "local-deploy")
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	ta.ErrTerminal = true
	ta.Updates = &selfupdate.Updater{
		Build: b, Executable: exe, Repository: selfupdate.Repository, Now: ta.Now,
		CacheFile: filepath.Join(t.TempDir(), "update.json"),
		Go: func(_ context.Context, env []string, args ...string) (string, error) {
			if args[0] != "install" {
				return latest, nil
			}
			_, v, _ := strings.Cut(args[1], "@")
			dir := strings.TrimPrefix(env[len(env)-1], "GOBIN=")
			return "", os.WriteFile(filepath.Join(dir, "local-deploy"), []byte("#!/bin/sh\necho local-deploy "+v+"\n"), 0o755)
		},
	}
}

func TestUpdateNotice(t *testing.T) {
	installed := selfupdate.Build{Version: oldCommit, Source: selfupdate.GoInstall}
	const notice = "local-deploy has newer commits: " + newCommit + " (you have " + oldCommit + ").\n" +
		"Run `local-deploy upgrade`. Changes: https://github.com/geneowak/local-deploy/compare/f85f70d98d35...4ceab300be98\n"
	for name, tc := range map[string]struct {
		build  selfupdate.Build
		latest string
		args   []string
		env    map[string]string
		piped  bool
		want   string
	}{
		"newer commit":       {build: installed, latest: newCommit, want: notice},
		"after a failure":    {build: installed, latest: newCommit, args: []string{"setup", "rails"}, want: notice},
		"up to date":         {build: installed, latest: oldCommit},
		"working copy":       {build: selfupdate.Build{Version: oldCommit}, latest: newCommit},
		"not a terminal":     {build: installed, latest: newCommit, piped: true},
		"--no-tty":           {build: installed, latest: newCommit, args: []string{"drivers", "--no-tty"}},
		"--output json":      {build: installed, latest: newCommit, args: []string{"status", "-o", "json"}},
		"CI":                 {build: installed, latest: newCommit, env: map[string]string{"CI": "true"}},
		"turned off":         {build: installed, latest: newCommit, env: map[string]string{noUpdateCheckEnv: "1"}},
		"shell completion":   {build: installed, latest: newCommit, args: []string{"__complete", "dep"}},
		"wrong command line": {build: installed, latest: newCommit, args: []string{"drivers", "--nope"}},
		"first release": {
			build: installed, latest: "v0.1.0",
			want: "A new version of local-deploy is available: v0.1.0 (you have " + oldCommit + ").\n" +
				"Run `local-deploy upgrade`. Changes: https://github.com/geneowak/local-deploy/releases/tag/v0.1.0\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			ta := newTestApp(t, t.TempDir(), "", tc.env)
			updatable(t, ta, tc.build, tc.latest)
			ta.ErrTerminal = !tc.piped
			if _, err := ta.Updates.Refresh(t.Context()); err != nil { // an earlier check
				t.Fatal(err)
			}
			args := tc.args
			if args == nil {
				args = []string{"drivers"}
			}
			ta.Main(t.Context(), args)
			got := ta.err.String()
			if tc.want == "" && strings.Contains(got, "local-deploy upgrade") {
				t.Errorf("unexpected notice:\n%s", got)
			}
			if !strings.HasSuffix(got, tc.want) {
				t.Errorf("stderr:\n%s\nwant it to end with:\n%s", got, tc.want)
			}
			if strings.Contains(ta.out.String(), "upgrade`") {
				t.Errorf("the notice is on stdout:\n%s", ta.out.String())
			}
		})
	}
}

// A command starts at most one check a day, and never waits for it.
func TestUpdateCheck_Background(t *testing.T) {
	ta := newTestApp(t, t.TempDir(), "", nil)
	updatable(t, ta, selfupdate.Build{Version: oldCommit, Source: selfupdate.GoInstall}, newCommit)
	started, release := make(chan struct{}, 10), make(chan struct{})
	ta.Updates.Go = func(context.Context, []string, ...string) (string, error) {
		started <- struct{}{}
		<-release // a network that hangs
		return "", errors.New("offline")
	}
	done := make(chan int, 1)
	go func() { done <- ta.Main(t.Context(), []string{"drivers"}) }()
	select {
	case code := <-done:
		if code != exitOK || strings.Contains(ta.err.String(), "offline") {
			t.Errorf("exit %d, stderr:\n%s", code, ta.err.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the command waited for the check")
	}
	<-started
	close(release)
	for { // the check ends after the command; wait for what it caches
		if _, fresh := ta.Updates.Cached(); fresh {
			break
		}
		time.Sleep(time.Millisecond)
	}
	for len(started) > 0 {
		<-started
	}
	ta.Main(t.Context(), []string{"drivers"})
	if len(started) != 0 {
		t.Error("checked again on the same day")
	}
}

func TestUpgrade(t *testing.T) {
	commit := selfupdate.Build{Version: oldCommit, Source: selfupdate.GoInstall}
	release := selfupdate.Build{Version: "v0.2.0", Source: selfupdate.GoInstall}
	for name, tc := range map[string]struct {
		build   selfupdate.Build
		latest  string
		args    []string
		code    int
		out     string // in stdout
		err     string // in stderr
		version string // installed; "" when nothing changes
	}{
		"to the newest commit":  {build: commit, latest: newCommit, out: "now " + newCommit + " (was " + oldCommit + ")", version: newCommit},
		"to the first release":  {build: commit, latest: "v0.1.0", out: "now v0.1.0", version: "v0.1.0"},
		"nothing newer":         {build: commit, latest: oldCommit, out: "is up to date"},
		"never down by itself":  {build: selfupdate.Build{Version: newCommit, Source: selfupdate.GoInstall}, latest: oldCommit, out: "is up to date"},
		"--check":               {build: commit, latest: newCommit, args: []string{"--check"}, out: "newer commits: " + newCommit},
		"--check with version":  {build: commit, args: []string{"--check", "v0.1.0"}, code: exitUsage, err: "takes no version"},
		"down when asked":       {build: release, args: []string{"v0.1.0"}, out: "now v0.1.0 (was v0.2.0)", version: "v0.1.0"},
		"main from a release":   {build: release, latest: newCommit, args: []string{"main"}, out: "now " + newCommit, version: newCommit},
		"the version it has":    {build: release, args: []string{"v0.2.0"}, out: "already v0.2.0"},
		"an incomplete version": {build: release, args: []string{"v0"}, code: exitUsage, err: "not a version"},
		"not a version":         {build: release, args: []string{"dev"}, code: exitUsage, err: "not a version"},
		"an empty version":      {build: release, args: []string{""}, code: exitUsage, err: "not a version"},
		"a working copy":        {build: selfupdate.Build{Version: oldCommit}, latest: newCommit, code: exitRefused, err: "git pull && go install ."},
	} {
		t.Run(name, func(t *testing.T) {
			ta := newTestApp(t, t.TempDir(), "", nil)
			updatable(t, ta, tc.build, tc.latest)
			if code := ta.Main(t.Context(), append([]string{"upgrade"}, tc.args...)); code != tc.code {
				t.Errorf("exit %d, want %d", code, tc.code)
			}
			if !strings.Contains(ta.out.String(), tc.out) || !strings.Contains(ta.err.String(), tc.err) {
				t.Errorf("stdout:\n%s\nstderr:\n%s", ta.out.String(), ta.err.String())
			}
			data, err := os.ReadFile(ta.Updates.Executable)
			if err != nil {
				t.Fatal(err)
			}
			if tc.version == "" && string(data) != "old" {
				t.Errorf("the binary changed:\n%s", data)
			}
			if !strings.Contains(string(data), tc.version) {
				t.Errorf("the binary is not %s:\n%s", tc.version, data)
			}
		})
	}
}

func TestUpgrade_Hints(t *testing.T) {
	ta := newTestApp(t, t.TempDir(), "", nil)
	updatable(t, ta, selfupdate.Build{Version: oldCommit, Source: selfupdate.GoInstall}, newCommit)
	ta.Updates.Go = func(context.Context, []string, ...string) (string, error) { return "", selfupdate.ErrNoGo }
	if err := ta.Run(t.Context(), []string{"upgrade"}); !strings.Contains(ui.Hint(err), "/releases") {
		t.Errorf("without go: %v (hint %q)", err, ui.Hint(err))
	}

	if os.Geteuid() == 0 {
		t.Skip("root may write anywhere")
	}
	updatable(t, ta, selfupdate.Build{Version: oldCommit, Source: selfupdate.GoInstall}, newCommit)
	dir := filepath.Dir(ta.Updates.Executable)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	want := "sudo " + ta.Updates.Executable + " upgrade " + newCommit
	if err := ta.Run(t.Context(), []string{"upgrade"}); !strings.Contains(ui.Hint(err), want) {
		t.Errorf("not writable: %v (hint %q)", err, ui.Hint(err))
	}
}

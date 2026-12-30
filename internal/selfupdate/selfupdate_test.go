package selfupdate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	oldCommit = "v0.0.0-20261221222628-10c44b6cca5d"
	newCommit = "v0.0.0-20261221224219-b87381af9157"
)

func TestDetectBuild(t *testing.T) {
	mod := func(version, sum string) *debug.BuildInfo {
		return &debug.BuildInfo{Main: debug.Module{Path: Module, Version: version, Sum: sum}}
	}
	for name, tc := range map[string]struct {
		released string
		info     *debug.BuildInfo
		want     Build
	}{
		"release archive":    {"v0.1.0", mod("v0.1.0", "h1:x"), Build{"v0.1.0", Archive}},
		"go install commit":  {"", mod(oldCommit, "h1:x"), Build{oldCommit, GoInstall}},
		"go install release": {"", mod("v0.1.0", "h1:x"), Build{"v0.1.0", GoInstall}},
		"go build":           {"", mod(oldCommit, ""), Build{oldCommit, Checkout}},
		"go run":             {"", mod("(devel)", ""), Build{"(devel)", Checkout}},
		"no build info":      {"", nil, Build{}},
	} {
		if got := DetectBuild(tc.released, tc.info); got != tc.want {
			t.Errorf("%s: DetectBuild = %+v, want %+v", name, got, tc.want)
		}
	}
}

// One comparison must cover commits before the first release, the move to releases, and
// people who stay on main: never a downgrade.
func TestNewer(t *testing.T) {
	const afterRelease = "v0.1.1-0.20270101000000-bbbbbbbbbbbb"
	for _, tc := range []struct {
		current, latest string
		want            bool
	}{
		{oldCommit, newCommit, true},
		{newCommit, newCommit, false},
		{newCommit, oldCommit, false},
		{newCommit, "v0.1.0-rc.1", true},
		{newCommit, "v0.1.0", true},
		{"v0.1.0-rc.1", "v0.1.0", true},
		{"v0.1.0", "v0.1.0", false},
		{"v0.9.0", "v0.10.0", true},
		{afterRelease, "v0.1.0", false},
		{afterRelease, "v0.1.1", true},
		{"v0.1.0", "", false}, // nothing released
	} {
		u := &Updater{Build: Build{Version: tc.current}}
		if got := u.Newer(tc.latest); got != tc.want {
			t.Errorf("%s -> %q: newer = %v, want %v", tc.current, tc.latest, got, tc.want)
		}
	}
}

func TestChanges(t *testing.T) {
	u := &Updater{Build: Build{Version: oldCommit}, Repository: "R"}
	for version, want := range map[string]string{
		newCommit: "R/compare/10c44b6cca5d...b87381af9157",
		"v0.1.0":  "R/releases/tag/v0.1.0",
	} {
		if got := u.Changes(version); got != want {
			t.Errorf("Changes(%s) = %s, want %s", version, got, want)
		}
	}
	u.Build.Version = "v0.1.0"
	if got := u.Changes(newCommit); got != "R/commits/main" {
		t.Errorf("Changes from a release to a commit = %s", got)
	}
}

// fakeGo stands for the go command: list prints latest, and install writes a binary that
// reports the version asked for.
type fakeGo struct {
	private string // the user's GOPRIVATE
	latest  string
	err     error
	calls   []string // environment and arguments
}

func (g *fakeGo) run(_ context.Context, env []string, args ...string) (string, error) {
	if args[0] == "env" {
		return g.private + "\n", nil
	}
	g.calls = append(g.calls, strings.Join(slices.Concat(env, args), " "))
	if g.err != nil {
		return "", g.err
	}
	if args[0] == "install" {
		dir := strings.TrimPrefix(env[len(env)-1], "GOBIN=")
		_, version, _ := strings.Cut(args[1], "@")
		return "", os.WriteFile(filepath.Join(dir, binaryName), script(version), 0o755)
	}
	return g.latest + "\n", nil
}

// script is a stand-in binary that reports version.
func script(version string) []byte {
	return []byte("#!/bin/sh\necho local-deploy " + version + " '(0123456789ab)'\n")
}

func newUpdater(t *testing.T, b Build, g *fakeGo, repo string) *Updater {
	t.Helper()
	exe := filepath.Join(t.TempDir(), binaryName)
	if err := os.WriteFile(exe, script(b.Version), 0o755); err != nil {
		t.Fatal(err)
	}
	return &Updater{
		Build: b, Executable: exe, Repository: repo, Go: g.run, HTTP: http.DefaultClient,
		CacheFile: filepath.Join(t.TempDir(), "sub", "update.json"),
		Now:       func() time.Time { return time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC) },
	}
}

func TestLatest_Development(t *testing.T) {
	g := &fakeGo{latest: newCommit, private: "corp.example/*"}
	u := newUpdater(t, Build{oldCommit, GoInstall}, g, "")
	got, err := u.Refresh(t.Context())
	if err != nil || got != newCommit {
		t.Fatalf("Refresh = %q, %v", got, err)
	}
	// The user's own private modules stay private, and this one skips the proxy.
	want := "GOPRIVATE=corp.example/*," + Module + " list -m -f {{.Version}} " + Module + "@latest"
	if !slices.Equal(g.calls, []string{want}) {
		t.Errorf("go calls = %q\nwant %q", g.calls, want)
	}
	g.latest = "nonsense"
	if _, err := u.Refresh(t.Context()); err == nil {
		t.Error("accepted go output that is not a version")
	}
}

func TestLatest_Release(t *testing.T) {
	for name, tc := range map[string]struct {
		location, want string
		status         int
		fails          bool
	}{
		"a release":     {location: "/releases/tag/v0.2.0", status: http.StatusFound, want: "v0.2.0"},
		"no releases":   {location: "/releases", status: http.StatusFound},
		"an odd tag":    {location: "/releases/tag/nightly", status: http.StatusFound, fails: true},
		"not found":     {status: http.StatusNotFound, fails: true},
		"a server down": {status: http.StatusBadGateway, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/releases/latest" {
					t.Errorf("followed the redirect to %s", r.URL.Path)
				}
				if tc.location != "" {
					w.Header().Set("Location", tc.location)
				}
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			u := newUpdater(t, Build{"v0.1.0", Archive}, &fakeGo{}, srv.URL)
			got, err := u.Refresh(t.Context())
			if got != tc.want || (err != nil) != tc.fails {
				t.Errorf("Refresh = %q, %v; want %q, fails %v", got, err, tc.want, tc.fails)
			}
		})
	}
}

func TestCache(t *testing.T) {
	g := &fakeGo{latest: newCommit}
	u := newUpdater(t, Build{oldCommit, GoInstall}, g, "")
	start := u.Now()
	at := func(d time.Duration) { u.Now = func() time.Time { return start.Add(d) } }
	expect := func(what, latest string, fresh bool) {
		t.Helper()
		if l, f := u.Cached(); l != latest || f != fresh {
			t.Errorf("%s: Cached = %q, %v; want %q, %v", what, l, f, latest, fresh)
		}
	}

	expect("before any check", "", false)
	if _, err := u.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	expect("just checked", newCommit, true)
	at(23 * time.Hour)
	expect("the same day", newCommit, true)
	at(-time.Hour)
	expect("the clock went back", newCommit, false)
	at(25 * time.Hour)
	expect("a day later", newCommit, false)

	g.err = errors.New("offline")
	if _, err := u.Refresh(t.Context()); err == nil {
		t.Fatal("Refresh hid the failure")
	}
	expect("after a failed check", newCommit, true)

	at(50 * time.Hour)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := u.Refresh(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Refresh = %v", err)
	}
	expect("after an interrupted check", newCommit, false)

	for _, data := range []string{"{", `{"checked_at":"2026-12-24T12:00:00Z","latest":"$(reboot)"}`} {
		if err := os.WriteFile(u.CacheFile, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		expect("a damaged file", "", false)
	}

	g.err = nil
	u.CacheFile = filepath.Join(u.Executable, "update.json") // its parent is a file
	if got, err := u.Refresh(t.Context()); err != nil || got != newCommit {
		t.Errorf("Refresh without a writable cache = %q, %v", got, err)
	}
}

func TestInstall_Go(t *testing.T) {
	for name, tc := range map[string]struct {
		from Build
		to   string
		env  string
	}{
		"commit to commit":            {Build{oldCommit, GoInstall}, newCommit, "GOPRIVATE=" + Module + " "},
		"commit to release":           {Build{oldCommit, GoInstall}, "v0.1.0", ""}, // proxy and checksum database
		"release archive to a commit": {Build{"v0.1.0", Archive}, newCommit, "GOPRIVATE=" + Module + " "},
	} {
		t.Run(name, func(t *testing.T) {
			g := &fakeGo{}
			u := newUpdater(t, tc.from, g, "http://127.0.0.1:0")
			link := filepath.Join(t.TempDir(), "link")
			target := u.Executable
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(target, 0o711); err != nil {
				t.Fatal(err)
			}
			u.Executable = link
			if err := u.Install(t.Context(), tc.to); err != nil {
				t.Fatal(err)
			}
			if got := read(t, target); got != string(script(tc.to)) {
				t.Errorf("the binary was not replaced:\n%s", got)
			}
			if st, err := os.Lstat(link); err != nil || st.Mode()&fs.ModeSymlink == 0 {
				t.Errorf("the symlink was replaced: %v, %v", st, err)
			}
			if st, _ := os.Stat(target); st.Mode().Perm() != 0o711 {
				t.Errorf("mode = %v, want the old binary's", st.Mode())
			}
			if len(g.calls) != 1 || !strings.HasPrefix(g.calls[0], tc.env+"GOBIN=") || !strings.HasSuffix(g.calls[0], " install "+Module+"@"+tc.to) {
				t.Errorf("go calls = %q", g.calls)
			}
			onlyBinary(t, target)
		})
	}
}

func TestInstall_Archive(t *testing.T) {
	good := tarball(t, map[string][]byte{"README.md": []byte("x"), binaryName: script("v0.2.0")})
	for name, tc := range map[string]archiveCase{
		"good":             {archive: good, summed: good},
		"damaged":          {archive: good[:len(good)-1], summed: good, err: "does not match its checksum"},
		"not listed":       {archive: good, summed: good, listed: "other.tar.gz", err: "does not list"},
		"missing":          {summed: good, err: "404"},
		"no binary inside": same(tarball(t, map[string][]byte{"README.md": nil}), "has no local-deploy binary"),
		"not an archive":   same([]byte("hello"), "unpack the release"),
		"other version":    same(tarball(t, map[string][]byte{binaryName: script("v0.1.9")}), "reports"),
		"does not run":     same(tarball(t, map[string][]byte{binaryName: []byte("#!/bin/sh\nexit 3\n")}), "does not run"),
	} {
		t.Run(name, func(t *testing.T) {
			file := fmt.Sprintf("local-deploy_0.2.0_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
			listed := file
			if tc.listed != "" {
				listed = tc.listed
			}
			mux := http.NewServeMux()
			mux.HandleFunc("/releases/download/v0.2.0/checksums.txt", func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, "%064d  another.tar.gz\n%x  %s\n", 0, sha256.Sum256(tc.summed), listed)
			})
			if tc.archive != nil {
				mux.HandleFunc("/releases/download/v0.2.0/"+file, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(tc.archive) })
			}
			srv := httptest.NewServer(mux)
			defer srv.Close()

			g := &fakeGo{}
			u := newUpdater(t, Build{"v0.1.0", Archive}, g, srv.URL)
			err := u.Install(t.Context(), "v0.2.0")
			want := string(script("v0.2.0"))
			if tc.err != "" {
				want = string(script("v0.1.0")) // untouched
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Errorf("Install = %v, want %q", err, tc.err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if got := read(t, u.Executable); got != want {
				t.Errorf("the binary is now:\n%s", got)
			}
			if len(g.calls) != 0 {
				t.Errorf("a release download ran go: %q", g.calls)
			}
			onlyBinary(t, u.Executable)
		})
	}
}

func TestInstall_NotWritable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may write anywhere")
	}
	g := &fakeGo{}
	u := newUpdater(t, Build{oldCommit, GoInstall}, g, "")
	dir := filepath.Dir(u.Executable)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if err := u.Install(t.Context(), newCommit); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("Install = %v, want fs.ErrPermission", err)
	}
	if len(g.calls) != 0 {
		t.Errorf("fetched before noticing: %q", g.calls)
	}
}

func TestRunGo(t *testing.T) {
	t.Setenv("GOFLAGS", "-mod=vendor") // the caller's settings must not leak in
	out, err := runGo(t.Context(), []string{"GOPRIVATE=example.com"}, "env", "GOFLAGS", "GOWORK", "GOPRIVATE")
	if err != nil || out != "\noff\nexample.com\n" {
		t.Errorf("runGo = %q, %v", out, err)
	}
	if _, err := runGo(t.Context(), nil, "no-such-command"); err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Errorf("runGo hides go's message: %v", err)
	}
	t.Setenv("PATH", t.TempDir())
	if _, err := runGo(t.Context(), nil, "version"); !errors.Is(err, ErrNoGo) {
		t.Errorf("runGo without go = %v", err)
	}
}

type archiveCase struct {
	archive, summed []byte // served, and listed in checksums.txt
	listed          string // instead of the archive's name
	err             string // "" for success
}

func same(archive []byte, err string) archiveCase {
	return archiveCase{archive: archive, summed: archive, err: err}
}

func tarball(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	w := tar.NewWriter(gz)
	for name, data := range files {
		if err := w.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(w.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func read(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// onlyBinary checks that Install cleaned up beside the binary.
func onlyBinary(t *testing.T, exe string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(exe))
	if err != nil || len(entries) != 1 {
		t.Errorf("left beside the binary: %v, %v", entries, err)
	}
}

// GitHub's "latest release" skips pre-releases, so someone on a beta reads the whole list.
func TestLatest_PreRelease(t *testing.T) {
	for name, tc := range map[string]struct {
		body, want string
		status     int
		fails      bool
	}{
		"the next beta":       {body: `[{"tag_name":"v0.1.0-beta.2"},{"tag_name":"v0.1.0-beta.10"},{"tag_name":"v0.1.0-beta.1"}]`, want: "v0.1.0-beta.10"},
		"the stable release":  {body: `[{"tag_name":"v0.1.0-beta.2"},{"tag_name":"v0.1.0"}]`, want: "v0.1.0"},
		"drafts and odd tags": {body: `[{"tag_name":"v0.2.0","draft":true},{"tag_name":"v1"},{"tag_name":"nightly"},{"tag_name":"v0.1.0-beta.1"}]`, want: "v0.1.0-beta.1"},
		"no releases":         {body: `[]`},
		"rate limited":        {status: http.StatusForbidden, fails: true},
		"not a list":          {body: `{}`, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			u := newUpdater(t, Build{"v0.1.0-beta.1", Archive}, &fakeGo{}, "")
			u.Releases = srv.URL
			got, err := u.Refresh(t.Context())
			if got != tc.want || (err != nil) != tc.fails {
				t.Errorf("Refresh = %q, %v; want %q, fails %v", got, err, tc.want, tc.fails)
			}
		})
	}
}

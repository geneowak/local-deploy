// Package selfupdate finds newer versions of local-deploy and replaces the running binary
// with one. It never acts by itself: the cli decides when to check and what to say.
//
// Until the first release is tagged, and for anyone following main, versions are Go
// pseudo-versions such as v0.0.0-20261221224219-b87381af9157. They sort by commit time and
// below the release that follows them, so one comparison serves commits and releases alike.
package selfupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
)

const (
	// Module is local-deploy's Go module path.
	Module = "github.com/geneowak/local-deploy"
	// Repository is its page on GitHub.
	Repository = "https://" + Module
	// releaseList is GitHub's list of releases, newest first, pre-releases included.
	releaseList = "https://api.github.com/repos/geneowak/local-deploy/releases?per_page=100"

	checkInterval = 24 * time.Hour
)

// Source is how a binary was made, which decides how it can be replaced.
type Source int

const (
	Checkout  Source = iota // built in a working copy; it may hold unpublished work
	GoInstall               // `go install module@version`
	Archive                 // downloaded from a release
)

// Build is what a binary knows about itself.
type Build struct {
	Version string
	Source  Source
}

// DetectBuild describes the running binary. released is the version that release builds are
// stamped with, or "".
func DetectBuild(released string, info *debug.BuildInfo) Build {
	switch {
	case semver.IsValid(released):
		return Build{Version: released, Source: Archive}
	case info == nil:
		return Build{}
	case info.Main.Sum != "" && semver.IsValid(info.Main.Version): // only a downloaded module has a checksum
		return Build{Version: info.Main.Version, Source: GoInstall}
	}
	return Build{Version: info.Main.Version}
}

// Development reports whether version is an untagged commit rather than a release.
func Development(version string) bool { return module.IsPseudoVersion(version) }

// Updater checks for and installs versions of the binary that Build describes.
type Updater struct {
	Build      Build
	Executable string // the running binary; a symlink is followed
	CacheFile  string // remembers the last check; "" disables that
	Repository string // the base URL of releases
	Releases   string // the URL of the release list, read for pre-releases
	HTTP       *http.Client
	Now        func() time.Time
	// Go runs the go command with env added to the environment and returns its output.
	Go func(ctx context.Context, env []string, args ...string) (string, error)
}

// New returns the Updater of the running binary; released is as in DetectBuild.
func New(released string) *Updater {
	info, _ := debug.ReadBuildInfo()
	u := &Updater{
		Build:      DetectBuild(released, info),
		Repository: Repository,
		Releases:   releaseList,
		HTTP:       http.DefaultClient,
		Now:        time.Now,
		Go:         runGo,
	}
	u.Executable, _ = os.Executable() // Install reports a missing path
	if dir, err := os.UserCacheDir(); err == nil {
		u.CacheFile = filepath.Join(dir, "local-deploy", "update.json")
	}
	return u
}

// Newer reports whether version is newer than the running one.
func (u *Updater) Newer(version string) bool {
	return semver.Compare(version, u.Build.Version) > 0
}

// Changes is the page that shows what version brings.
func (u *Updater) Changes(version string) string {
	if !Development(version) {
		return u.Repository + "/releases/tag/" + version
	}
	to, err := module.PseudoVersionRev(version)
	from, fromErr := module.PseudoVersionRev(u.Build.Version)
	if err != nil || fromErr != nil {
		return u.Repository + "/commits/main"
	}
	return u.Repository + "/compare/" + from + "..." + to
}

// check is the content of CacheFile.
type check struct {
	CheckedAt time.Time `json:"checked_at"`
	Latest    string    `json:"latest"` // "" when no check has found a version yet
}

// Cached returns the latest version found by an earlier check, or "", and whether that
// check is recent enough not to repeat it.
func (u *Updater) Cached() (latest string, fresh bool) {
	var c check
	data, err := os.ReadFile(u.CacheFile)
	if err != nil || json.Unmarshal(data, &c) != nil || (c.Latest != "" && !semver.IsValid(c.Latest)) {
		return "", false
	}
	age := u.Now().Sub(c.CheckedAt)
	return c.Latest, age >= 0 && age < checkInterval
}

// Refresh finds the latest version and remembers the answer for Cached. A failed check is
// remembered too, keeping the version found before it, so that being offline does not cause
// a check on every command. It returns "" when nothing has been released.
func (u *Updater) Refresh(ctx context.Context) (string, error) {
	latest, err := u.latest(ctx)
	if ctx.Err() != nil {
		return "", ctx.Err() // interrupted, which says nothing about the network
	}
	c := check{CheckedAt: u.Now(), Latest: latest}
	if err != nil {
		c.Latest, _ = u.Cached()
	}
	u.save(c)
	return latest, err
}

// save writes the cache. Failing to only means checking again next time.
func (u *Updater) save(c check) {
	if u.CacheFile == "" {
		return
	}
	data, err := json.Marshal(c)
	if err != nil {
		return
	}
	dir := filepath.Dir(u.CacheFile)
	if os.MkdirAll(dir, 0o755) != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".update-*") // renamed into place: commands run concurrently
	if err != nil {
		return
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err = errors.Join(err, tmp.Close()); err == nil {
		_ = os.Rename(tmp.Name(), u.CacheFile)
	}
}

func (u *Updater) latest(ctx context.Context) (string, error) {
	if Development(u.Build.Version) {
		return u.Resolve(ctx, "latest")
	}
	if semver.Prerelease(u.Build.Version) != "" {
		return u.newestRelease(ctx)
	}
	return u.latestRelease(ctx)
}

// newestRelease returns the highest version among all published releases, for someone
// running a pre-release: GitHub's "latest release" link never names one. It returns "" when
// nothing has been released.
func (u *Updater) newestRelease(ctx context.Context) (string, error) {
	data, err := u.get(ctx, u.Releases)
	if err != nil {
		return "", fmt.Errorf("list the releases: %w", err)
	}
	var releases []struct {
		Tag   string `json:"tag_name"`
		Draft bool   `json:"draft"`
	}
	if err := json.Unmarshal(data, &releases); err != nil {
		return "", fmt.Errorf("list the releases: %w", err)
	}
	newest := ""
	for _, r := range releases {
		// Only full versions name releases: v0, which the GitHub Action follows, does not.
		if !r.Draft && semver.Canonical(r.Tag) == r.Tag && semver.Compare(r.Tag, newest) > 0 {
			newest = r.Tag
		}
	}
	return newest, nil
}

// Resolve returns the version that a Go module query names: a branch such as "main", or
// "latest", which is the newest release or, before the first one, the newest commit.
func (u *Updater) Resolve(ctx context.Context, query string) (string, error) {
	out, err := u.Go(ctx, u.directEnv(ctx), "list", "-m", "-f", "{{.Version}}", Module+"@"+query)
	if err != nil {
		return "", fmt.Errorf("find the %s version: %w", query, err)
	}
	v := strings.TrimSpace(out)
	if !semver.IsValid(v) {
		return "", fmt.Errorf("find the %s version: go list printed %q", query, v)
	}
	return v, nil
}

// latestRelease reads where GitHub's "latest release" link points. Unlike the API it has no
// low rate limit, and unlike the tags it names a release only once its files are published.
func (u *Updater) latestRelease(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, u.Repository+"/releases/latest", nil)
	if err != nil {
		return "", err
	}
	client := *u.HTTP
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("find the latest release: %w", err)
	}
	resp.Body.Close()
	to := resp.Header.Get("Location")
	if to == "" {
		return "", fmt.Errorf("find the latest release: %s answered %s", req.URL, resp.Status)
	}
	_, tag, ok := strings.Cut(to, "/releases/tag/")
	if !ok {
		return "", nil // without releases the link leads to the empty list
	}
	if !semver.IsValid(tag) {
		return "", fmt.Errorf("find the latest release: %q is not a version", tag)
	}
	return tag, nil
}

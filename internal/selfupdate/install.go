package selfupdate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	binaryName      = "local-deploy"
	downloadTimeout = 10 * time.Minute
	maxDownload     = 200 << 20 // far above a release's size; bounds what a bad server can send
)

// ErrNoGo means that the go command, which this upgrade needs, is not installed.
var ErrNoGo = errors.New("the go command is not on the PATH")

// Install replaces the running binary with version. The new one is made in a temporary
// directory beside it and must run and report version before it is renamed over the old
// one, so a failure leaves the old binary as it was. An error that is fs.ErrPermission
// means the binary's directory is not writable.
func (u *Updater) Install(ctx context.Context, version string) error {
	exe, err := filepath.EvalSymlinks(u.Executable)
	if err != nil {
		return fmt.Errorf("find the running binary: %w", err)
	}
	old, err := os.Stat(exe)
	if err != nil {
		return fmt.Errorf("find the running binary: %w", err)
	}
	dir, err := os.MkdirTemp(filepath.Dir(exe), ".local-deploy-upgrade-*")
	if err != nil {
		return fmt.Errorf("replace %s: %w", exe, err)
	}
	defer os.RemoveAll(dir)

	if u.Build.Source == GoInstall || Development(version) { // commits have no archives
		err = u.goInstall(ctx, dir, version)
	} else {
		err = u.download(ctx, dir, version)
	}
	if err != nil {
		return err
	}
	fresh := filepath.Join(dir, binaryName)
	if err := checkRuns(ctx, fresh, version); err != nil {
		return err
	}
	if err := os.Chmod(fresh, old.Mode().Perm()); err != nil {
		return err
	}
	if err := os.Rename(fresh, exe); err != nil {
		return fmt.Errorf("replace %s: %w", exe, err)
	}
	return nil
}

// checkRuns fails unless the binary runs on this machine and reports version.
func checkRuns(ctx context.Context, binary, version string) error {
	out, err := exec.CommandContext(ctx, binary, "version").CombinedOutput()
	if err != nil {
		return fmt.Errorf("the new binary does not run: %w: %s", err, bytes.TrimSpace(out))
	}
	if f := strings.Fields(string(out)); len(f) < 2 || f[1] != version {
		return fmt.Errorf("the new binary reports %q, not %s", bytes.TrimSpace(out), version)
	}
	return nil
}

func (u *Updater) goInstall(ctx context.Context, dir, version string) error {
	env := []string{}
	if Development(version) {
		env = u.directEnv(ctx)
	}
	if _, err := u.Go(ctx, append(env, "GOBIN="+dir), "install", Module+"@"+version); err != nil {
		return fmt.Errorf("install %s: %w", version, err)
	}
	return nil
}

// directEnv makes go read this module from GitHub instead of the module proxy, which serves
// a branch's newest commit only after a while and must not learn of a private repository.
// Commits then skip the public checksum database; releases never use this environment.
func (u *Updater) directEnv(ctx context.Context) []string {
	private := Module
	if out, err := u.Go(ctx, nil, "env", "GOPRIVATE"); err == nil && strings.TrimSpace(out) != "" {
		private = strings.TrimSpace(out) + "," + Module
	}
	return []string{"GOPRIVATE=" + private}
}

// runGo runs go outside the caller's module and workspace, whose settings must not apply.
func runGo(ctx context.Context, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = os.TempDir()
	cmd.Env = append(append(os.Environ(), "GOWORK=off", "GOFLAGS="), env...)
	cmd.WaitDelay = time.Second // git, started by go, may outlive it
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if errors.Is(err, exec.ErrNotFound) {
		return "", ErrNoGo
	}
	if err != nil {
		return "", fmt.Errorf("go %s: %w\n%s", args[0], err, bytes.TrimSpace(stderr.Bytes()))
	}
	return stdout.String(), nil
}

// download puts the binary of a release into dir.
func (u *Updater) download(ctx context.Context, dir, version string) error {
	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	// The names are GoReleaser's (.goreleaser.yaml), which action.yml relies on too.
	name := fmt.Sprintf("%s_%s_%s_%s.tar.gz", binaryName, strings.TrimPrefix(version, "v"), runtime.GOOS, runtime.GOARCH)
	base := u.Repository + "/releases/download/" + version + "/"
	checksums, err := u.get(ctx, base+"checksums.txt")
	if err != nil {
		return err
	}
	archive, err := u.get(ctx, base+name)
	if err != nil {
		return err
	}
	if err := verify(name, archive, checksums); err != nil {
		return err
	}
	return unpack(archive, filepath.Join(dir, binaryName))
}

func (u *Updater) get(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := u.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: %s", url, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDownload+1))
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", url, err)
	}
	if len(data) > maxDownload {
		return nil, fmt.Errorf("download %s: larger than %d MB", url, maxDownload>>20)
	}
	return data, nil
}

// verify decides whether a downloaded archive may be used: it must match the release's
// checksums.txt. That catches a damaged download, not a tampered release, since both files
// come from the same place. Releases also publish checksums.txt.sigstore.json, a signature
// of checksums; a stricter check belongs here.
func verify(name string, archive, checksums []byte) error {
	for line := range strings.Lines(string(checksums)) {
		f := strings.Fields(line)
		if len(f) != 2 || f[1] != name {
			continue
		}
		if sum := sha256.Sum256(archive); f[0] != hex.EncodeToString(sum[:]) {
			return fmt.Errorf("%s does not match its checksum: want %s, got %x", name, f[0], sum)
		}
		return nil
	}
	return fmt.Errorf("checksums.txt does not list %s", name)
}

// unpack writes the archive's local-deploy binary to file and ignores everything else.
func unpack(archive []byte, file string) error {
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return fmt.Errorf("unpack the release: %w", err)
	}
	r := tar.NewReader(gz)
	for {
		h, err := r.Next()
		if err == io.EOF {
			return fmt.Errorf("unpack the release: it has no %s binary", binaryName)
		}
		if err != nil {
			return fmt.Errorf("unpack the release: %w", err)
		}
		if h.Name != binaryName || h.Typeflag != tar.TypeReg {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(r, maxDownload))
		if err != nil {
			return fmt.Errorf("unpack the release: %w", err)
		}
		return os.WriteFile(file, data, 0o700)
	}
}

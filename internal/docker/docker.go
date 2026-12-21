// Package docker drives the local Docker CLI and moves built images to the deployment host.
//
// Images are built on the user's machine (or CI runner) for the host's architecture and
// shipped over SSH, so no registry is involved. Remote commands go through the small Runner
// interface; this package does not know how SSH works.
package docker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"slices"
	"strconv"
	"strings"
)

// BuildSpec describes a single-architecture image build.
type BuildSpec struct {
	ContextDir string
	Dockerfile string // relative to ContextDir
	Platform   string // e.g. "linux/amd64"
	Tag        string
	BuildArgs  map[string]string
	// CacheFrom and CacheTo are passed to `docker build` as --cache-from and --cache-to,
	// for example type=gha on GitHub Actions runners.
	CacheFrom, CacheTo []string
}

// CLI runs the local `docker` binary.
type CLI struct{}

// CheckDaemon reports whether the local Docker daemon is reachable, and returns its
// platform, such as "linux/amd64".
func (CLI) CheckDaemon(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "docker", "version", "--format", "{{.Server.Os}}/{{.Server.Arch}}").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("local docker daemon is not reachable: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// Emulated reports whether building for platform on a daemon of daemonPlatform needs
// emulation (QEMU), which is many times slower than a native build.
func Emulated(daemonPlatform, platform string) bool {
	arch := func(p string) string {
		_, a, _ := strings.Cut(p, "/")
		a, _, _ = strings.Cut(a, "/") // arm/v7 is arm
		return a
	}
	return daemonPlatform != "" && arch(daemonPlatform) != arch(platform)
}

// Build runs `docker build`. Output is streamed to out when it is non-nil; otherwise it is
// captured and included in the error on failure.
func (CLI) Build(ctx context.Context, spec BuildSpec, out io.Writer) error {
	cmd := exec.CommandContext(ctx, "docker", BuildArgs(spec)...)
	cmd.Dir = spec.ContextDir
	if out != nil {
		cmd.Stdout, cmd.Stderr = out, out
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("docker build: %w", err)
		}
		return nil
	}
	combined, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker build: %w\n%s", err, strings.TrimSpace(string(combined)))
	}
	return nil
}

// BuildArgs returns the `docker` arguments for spec, with build args sorted for stable output.
// --load puts the image in the local image store even when the default buildx builder is a
// docker-container builder, which would otherwise keep it in its cache only (M-10).
func BuildArgs(spec BuildSpec) []string {
	args := []string{"build", "--load", "--platform", spec.Platform, "-f", spec.Dockerfile, "-t", spec.Tag}
	for _, k := range slices.Sorted(maps.Keys(spec.BuildArgs)) {
		args = append(args, "--build-arg", k+"="+spec.BuildArgs[k])
	}
	for _, c := range spec.CacheFrom {
		args = append(args, "--cache-from", c)
	}
	for _, c := range spec.CacheTo {
		args = append(args, "--cache-to", c)
	}
	return append(args, ".")
}

// InspectSize returns the uncompressed size of a local image in bytes.
func (CLI) InspectSize(ctx context.Context, tag string) (int64, error) {
	out, err := exec.CommandContext(ctx, "docker", "image", "inspect", tag, "--format", "{{.Size}}").CombinedOutput()
	if err != nil {
		return 0, fmt.Errorf("inspect image %s: %w (%s)", tag, err, strings.TrimSpace(string(out)))
	}
	size, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse size of image %s: %w", tag, err)
	}
	return size, nil
}

// Save streams `docker save <tag>`. Closing the reader waits for the command and reports
// its failure, if any.
func (CLI) Save(ctx context.Context, tag string) (io.ReadCloser, error) {
	cmd := exec.CommandContext(ctx, "docker", "save", tag)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("docker save: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("docker save %s: %w", tag, err)
	}
	return &cmdReader{ReadCloser: stdout, cmd: cmd, stderr: &stderr}, nil
}

type cmdReader struct {
	io.ReadCloser
	cmd    *exec.Cmd
	stderr *bytes.Buffer
}

func (r *cmdReader) Close() error {
	readErr := r.ReadCloser.Close()
	if err := r.cmd.Wait(); err != nil {
		if msg := strings.TrimSpace(r.stderr.String()); msg != "" {
			return fmt.Errorf("docker save: %w (%s)", err, msg)
		}
		return fmt.Errorf("docker save: %w", err)
	}
	return readErr
}

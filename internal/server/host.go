package server

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os/exec"
	"path"
	"sort"
	"strings"

	"github.com/geneowak/local-deploy/internal/transport"
)

// LockHandle represents a held remote .deploy.lock that can be released idempotently.
type LockHandle interface {
	Release() error
}

// HostClient is the consumer-side SSH/remote execution interface used across server commands.
type HostClient interface {
	Run(ctx context.Context, command string) (string, error)
	RunSudo(ctx context.Context, command string) (string, error)
	RunStreaming(ctx context.Context, command string, stdin io.Reader, stdout, stderr io.Writer) error
	WriteFile(ctx context.Context, name string, data []byte, perm fs.FileMode) error
	DialTCP(ctx context.Context, addr string) (net.Conn, error)
	DetectRemoteArch(ctx context.Context) (string, error)
	AcquireLock(ctx context.Context, lockFilePath string) (LockHandle, error)
	Reconnect(ctx context.Context) error
	Close() error
}

type transportAdapter struct {
	*transport.Client
}

func (a transportAdapter) AcquireLock(ctx context.Context, lockFilePath string) (LockHandle, error) {
	return a.Client.AcquireLock(ctx, lockFilePath)
}

func (a transportAdapter) WriteFile(ctx context.Context, name string, data []byte, perm fs.FileMode) error {
	return WriteRemoteFile(ctx, a, name, data, fmt.Sprintf("%04o", perm.Perm()))
}

// WrapTransport adapts *transport.Client to HostClient.
func WrapTransport(c *transport.Client) HostClient {
	return transportAdapter{Client: c}
}

// BuildSpec describes a local single-architecture Docker image build.
type BuildSpec struct {
	ContextDir string
	Dockerfile string
	Platform   string
	Tag        string
	BuildArgs  map[string]string
}

// LocalDocker abstracts client-side Docker CLI operations (`docker info`, `docker build`, `docker save`).
type LocalDocker interface {
	CheckDaemon(ctx context.Context) error
	Build(ctx context.Context, spec BuildSpec, streamOut io.Writer) error
	Exporter() transport.ImageExporter
}

// CLILocalDocker implements LocalDocker using the local `docker` binary.
type CLILocalDocker struct{}

func (CLILocalDocker) CheckDaemon(ctx context.Context) error {
	out, err := exec.CommandContext(ctx, "docker", "info", "--format", "{{.ServerVersion}}").CombinedOutput()
	if err != nil {
		return fmt.Errorf("local Docker daemon is not reachable: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (CLILocalDocker) Build(ctx context.Context, spec BuildSpec, streamOut io.Writer) error {
	args := []string{
		"build",
		"--platform", spec.Platform,
		"-f", spec.Dockerfile,
		"-t", spec.Tag,
	}

	keys := make([]string, 0, len(spec.BuildArgs))
	for k := range spec.BuildArgs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "--build-arg", k+"="+spec.BuildArgs[k])
	}
	args = append(args, ".")

	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Dir = spec.ContextDir
	if streamOut != nil {
		cmd.Stdout = streamOut
		cmd.Stderr = streamOut
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("docker build failed: %w", err)
		}
		return nil
	}

	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker build failed: %w\n%s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (CLILocalDocker) Exporter() transport.ImageExporter {
	return transport.DockerCLIExporter{}
}

// WriteRemoteFile writes data atomically to remotePath on the remote server with exact file mode perm
// using base64 encoding so arbitrary characters, quotes, and newlines never suffer shell expansion.
func WriteRemoteFile(ctx context.Context, client HostClient, remotePath string, data []byte, perm string) error {
	dir := path.Dir(remotePath)
	tmpPath := remotePath + ".tmp"
	b64 := base64.StdEncoding.EncodeToString(data)

	cmd := fmt.Sprintf(
		"mkdir -p %s && printf '%%s' '%s' | base64 -d > %s && chmod %s %s && mv -f %s %s",
		transport.ShellQuote(dir),
		b64,
		transport.ShellQuote(tmpPath),
		perm,
		transport.ShellQuote(tmpPath),
		transport.ShellQuote(tmpPath),
		transport.ShellQuote(remotePath),
	)
	if _, err := client.Run(ctx, cmd); err != nil {
		return fmt.Errorf("write remote file %q: %w", remotePath, err)
	}
	return nil
}

// ReadRemoteFileIfExists reads remotePath over SSH or returns ("", false, nil) if the file does not exist.
func ReadRemoteFileIfExists(ctx context.Context, client HostClient, remotePath string) (string, bool, error) {
	q := transport.ShellQuote(remotePath)
	cmd := fmt.Sprintf("if [ -f %s ]; then base64 < %s; else echo __MISSING__; fi", q, q)
	out, err := client.Run(ctx, cmd)
	if err != nil {
		return "", false, fmt.Errorf("read remote file %q: %w", remotePath, err)
	}
	trimmed := strings.TrimSpace(out)
	if trimmed == "__MISSING__" {
		return "", false, nil
	}
	cleaned := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, trimmed)
	decoded, err := base64.StdEncoding.DecodeString(cleaned)
	if err != nil {
		return "", false, fmt.Errorf("decode remote file %q: %w", remotePath, err)
	}
	return string(decoded), true, nil
}

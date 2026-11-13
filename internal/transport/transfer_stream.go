package transport

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"

	"github.com/geneowak/local-deploy/internal/ui"
)

// ImageExporter abstracts local `docker image inspect` and `docker save` operations
// so transfer pipelines are straightforward to test without a live Docker daemon.
type ImageExporter interface {
	InspectSize(ctx context.Context, imageTag string) (int64, error)
	Save(ctx context.Context, imageTag string) (io.ReadCloser, error)
}

// DockerCLIExporter implements ImageExporter using the local `docker` CLI.
type DockerCLIExporter struct{}

func (DockerCLIExporter) InspectSize(ctx context.Context, imageTag string) (int64, error) {
	out, err := exec.CommandContext(ctx, "docker", "image", "inspect", imageTag, "--format", "{{.Size}}").CombinedOutput()
	if err != nil {
		return 0, fmt.Errorf("inspect local image %q: %w (%s)", imageTag, err, strings.TrimSpace(string(out)))
	}
	size, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse image size for %q: %w", imageTag, err)
	}
	return size, nil
}

func (DockerCLIExporter) Save(ctx context.Context, imageTag string) (io.ReadCloser, error) {
	cmd := exec.CommandContext(ctx, "docker", "save", imageTag)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("open docker save stdout: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start docker save %q: %w", imageTag, err)
	}

	return &cmdReadCloser{
		ReadCloser: stdout,
		cmd:        cmd,
		stderr:     &stderr,
	}, nil
}

type cmdReadCloser struct {
	io.ReadCloser
	cmd    *exec.Cmd
	stderr *bytes.Buffer
}

func (c *cmdReadCloser) Close() error {
	readErr := c.ReadCloser.Close()
	waitErr := c.cmd.Wait()
	if waitErr != nil {
		msg := strings.TrimSpace(c.stderr.String())
		if msg != "" {
			return fmt.Errorf("docker save failed: %w (%s)", waitErr, msg)
		}
		return fmt.Errorf("docker save failed: %w", waitErr)
	}
	return readErr
}

// StreamImage pipes `docker save <imageTag>` -> ProgressReader -> gzip(BestSpeed) -> remote `docker load`
// over SSH using zero temporary disk space on either client or server.
func StreamImage(
	ctx context.Context,
	exporter ImageExporter,
	runner StreamingCommandRunner,
	imageTag string,
	onProgress ui.ProgressCallback,
) error {
	totalSize, err := exporter.InspectSize(ctx, imageTag)
	if err != nil {
		return err
	}

	tarStream, err := exporter.Save(ctx, imageTag)
	if err != nil {
		return err
	}

	pr, pw := io.Pipe()
	errCh := make(chan error, 1)

	go func() {
		var pipeErr error
		defer func() {
			if closeErr := tarStream.Close(); closeErr != nil && pipeErr == nil {
				pipeErr = closeErr
			}
			_ = pw.CloseWithError(pipeErr)
			errCh <- pipeErr
		}()

		gzWriter, gErr := gzip.NewWriterLevel(pw, gzip.BestSpeed)
		if gErr != nil {
			pipeErr = fmt.Errorf("create gzip writer: %w", gErr)
			return
		}

		progReader := ui.NewProgressReader(tarStream, 0, totalSize, onProgress)
		if _, copyErr := io.Copy(gzWriter, progReader); copyErr != nil {
			pipeErr = fmt.Errorf("compress image stream: %w", copyErr)
			return
		}
		if closeGzErr := gzWriter.Close(); closeGzErr != nil {
			pipeErr = fmt.Errorf("finalize gzip stream: %w", closeGzErr)
			return
		}
	}()

	var stdout, stderr bytes.Buffer
	loadErr := runner.RunStreaming(ctx, "docker load", pr, &stdout, &stderr)
	_ = pr.Close()
	streamErr := <-errCh

	if streamErr != nil {
		return streamErr
	}
	if loadErr != nil {
		errText := strings.TrimSpace(stderr.String())
		if errText == "" {
			errText = strings.TrimSpace(stdout.String())
		}
		return fmt.Errorf("remote docker load failed (%w): %s", loadErr, errText)
	}
	return nil
}

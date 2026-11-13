package transport

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/geneowak/local-deploy/internal/ui"
)

const defaultFileTransferAttempts = 3

// TransferImageFile writes `docker save | gzip` to a temporary local .tar.gz archive,
// uploads it to remoteTmpPath over SSH with automatic byte-offset resume on transient failures,
// runs `docker load -i` remotely, and cleans up both temporary archives.
func TransferImageFile(
	ctx context.Context,
	exporter ImageExporter,
	runner StreamingCommandRunner,
	imageTag string,
	remoteTmpPath string,
	maxAttempts int,
	onProgress ui.ProgressCallback,
) error {
	if maxAttempts < 1 {
		maxAttempts = defaultFileTransferAttempts
	}

	localArchive, compressedSize, err := createCompressedTempArchive(ctx, exporter, imageTag)
	if err != nil {
		return err
	}
	defer os.Remove(localArchive)

	// Always clean up remote temporary archive, using a background fallback if ctx was cancelled.
	defer func() {
		cleanupCtx := ctx
		if cleanupCtx.Err() != nil {
			cleanupCtx = context.Background()
		}
		_, _ = runner.Run(cleanupCtx, "rm -f "+ShellQuote(remoteTmpPath))
	}()

	remoteDir := path.Dir(remoteTmpPath)
	if _, err := runner.Run(ctx, "mkdir -p "+ShellQuote(remoteDir)); err != nil {
		return fmt.Errorf("prepare remote transfer directory: %w", err)
	}

	var lastUploadErr error
	uploaded := false
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		offset, sErr := queryRemoteFileSize(ctx, runner, remoteTmpPath)
		if sErr != nil {
			lastUploadErr = sErr
			continue
		}
		if offset > compressedSize {
			if _, rErr := runner.Run(ctx, "rm -f "+ShellQuote(remoteTmpPath)); rErr != nil {
				return fmt.Errorf("reset oversized remote archive: %w", rErr)
			}
			offset = 0
		}
		if offset == compressedSize {
			if onProgress != nil {
				onProgress(compressedSize, compressedSize)
			}
			uploaded = true
			break
		}

		if uErr := uploadRemainingChunk(ctx, runner, localArchive, remoteTmpPath, offset, compressedSize, onProgress); uErr != nil {
			lastUploadErr = uErr
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue
		}

		finalSize, vErr := queryRemoteFileSize(ctx, runner, remoteTmpPath)
		if vErr != nil {
			lastUploadErr = vErr
			continue
		}
		if finalSize == compressedSize {
			uploaded = true
			break
		}
		lastUploadErr = fmt.Errorf("incomplete upload: remote has %d of %d bytes", finalSize, compressedSize)
	}

	if !uploaded {
		return fmt.Errorf("upload image archive after %d attempt(s): %w", maxAttempts, lastUploadErr)
	}

	if _, err := runner.Run(ctx, "docker load -i "+ShellQuote(remoteTmpPath)); err != nil {
		return fmt.Errorf("remote docker load -i failed: %w", err)
	}
	return nil
}

func createCompressedTempArchive(ctx context.Context, exporter ImageExporter, imageTag string) (string, int64, error) {
	tarStream, err := exporter.Save(ctx, imageTag)
	if err != nil {
		return "", 0, err
	}
	defer tarStream.Close()

	tmpFile, err := os.CreateTemp("", "local-deploy-image-*.tar.gz")
	if err != nil {
		return "", 0, fmt.Errorf("create local temporary image archive: %w", err)
	}
	tmpPath := tmpFile.Name()

	gzWriter, err := gzip.NewWriterLevel(tmpFile, gzip.BestSpeed)
	if err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return "", 0, fmt.Errorf("create gzip writer: %w", err)
	}

	if _, err := io.Copy(gzWriter, tarStream); err != nil {
		_ = gzWriter.Close()
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return "", 0, fmt.Errorf("write compressed image archive: %w", err)
	}
	if err := gzWriter.Close(); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return "", 0, fmt.Errorf("close gzip archive: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", 0, fmt.Errorf("close local archive: %w", err)
	}

	info, err := os.Stat(tmpPath)
	if err != nil {
		_ = os.Remove(tmpPath)
		return "", 0, fmt.Errorf("stat local archive: %w", err)
	}
	return tmpPath, info.Size(), nil
}

func queryRemoteFileSize(ctx context.Context, runner StreamingCommandRunner, remotePath string) (int64, error) {
	cmd := fmt.Sprintf("stat -c %%s %s 2>/dev/null || echo 0", ShellQuote(remotePath))
	out, err := runner.Run(ctx, cmd)
	if err != nil {
		return 0, fmt.Errorf("check remote archive size: %w", err)
	}
	size, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse remote archive size %q: %w", strings.TrimSpace(out), err)
	}
	return size, nil
}

func uploadRemainingChunk(
	ctx context.Context,
	runner StreamingCommandRunner,
	localPath, remotePath string,
	offset, total int64,
	onProgress ui.ProgressCallback,
) error {
	f, err := os.Open(localPath)
	if err != nil {
		return fmt.Errorf("open local archive: %w", err)
	}
	defer f.Close()

	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return fmt.Errorf("seek local archive to %d: %w", offset, err)
		}
	}

	redirectOp := ">"
	if offset > 0 {
		redirectOp = ">>"
	}
	remoteCmd := fmt.Sprintf("cat %s %s", redirectOp, ShellQuote(remotePath))

	progReader := ui.NewProgressReader(f, offset, total, onProgress)
	var stdout, stderr bytes.Buffer
	if err := runner.RunStreaming(ctx, remoteCmd, progReader, &stdout, &stderr); err != nil {
		return fmt.Errorf("stream archive chunk at offset %d: %w (%s)", offset, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

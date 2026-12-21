package docker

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
	"time"
)

// Runner runs commands on the deployment host. *remote.Client satisfies it.
type Runner interface {
	Run(ctx context.Context, command string) (string, error)
	RunStreaming(ctx context.Context, command string, stdin io.Reader, stdout, stderr io.Writer) error
}

// Exporter reads images from the local Docker daemon. CLI satisfies it.
type Exporter interface {
	InspectSize(ctx context.Context, tag string) (int64, error)
	Save(ctx context.Context, tag string) (io.ReadCloser, error)
}

// Progress receives the number of uncompressed image bytes sent so far and the expected
// total (0 when unknown). It is called at most every 75ms, plus once at the end.
type Progress func(sent, total int64)

// StreamImage pipes `docker save` through gzip straight into `docker load` on the host.
// It uses no temporary disk space on either side, but a dropped connection restarts from zero.
func StreamImage(ctx context.Context, src Exporter, host Runner, tag string, progress Progress) error {
	total, err := src.InspectSize(ctx, tag)
	if err != nil {
		return err
	}
	tar, err := src.Save(ctx, tag)
	if err != nil {
		return err
	}

	pr, pw := io.Pipe()
	compressErr := make(chan error, 1)
	go func() {
		err := compress(pw, newProgressReader(tar, 0, total, progress))
		if closeErr := tar.Close(); err == nil {
			err = closeErr
		}
		_ = pw.CloseWithError(err)
		compressErr <- err
	}()

	var stdout, stderr bytes.Buffer
	loadErr := host.RunStreaming(ctx, "docker load", pr, &stdout, &stderr)
	_ = pr.Close()
	if err := <-compressErr; err != nil {
		return err
	}
	if loadErr != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		return fmt.Errorf("remote docker load: %w: %s", loadErr, detail)
	}
	return nil
}

// TransferImageFile writes `docker save | gzip` to a local temporary file, uploads it to
// remotePath (resuming from the remote file's size after a dropped connection, up to
// attempts tries), runs `docker load -i` on the host, and removes both temporary files.
func TransferImageFile(ctx context.Context, src Exporter, host Runner, tag, remotePath string, attempts int, progress Progress) error {
	if attempts < 1 {
		attempts = 3
	}
	local, size, err := writeCompressedImage(ctx, src, tag)
	if err != nil {
		return err
	}
	defer os.Remove(local)
	defer func() {
		_, _ = host.Run(context.WithoutCancel(ctx), "rm -f "+quote(remotePath))
	}()

	if _, err := host.Run(ctx, "mkdir -p "+quote(path.Dir(remotePath))); err != nil {
		return fmt.Errorf("prepare remote upload directory: %w", err)
	}

	var lastErr error
	for range attempts {
		lastErr = uploadFrom(ctx, host, local, remotePath, size, progress)
		if lastErr == nil {
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	if lastErr != nil {
		return fmt.Errorf("upload image after %d attempt(s): %w", attempts, lastErr)
	}
	if _, err := host.Run(ctx, "docker load -i "+quote(remotePath)); err != nil {
		return fmt.Errorf("remote docker load: %w", err)
	}
	return nil
}

// uploadFrom continues the upload from however many bytes the remote file already holds.
func uploadFrom(ctx context.Context, host Runner, local, remotePath string, size int64, progress Progress) error {
	offset, err := remoteSize(ctx, host, remotePath)
	if err != nil {
		return err
	}
	if offset > size { // Leftover from a different image; start over.
		if _, err := host.Run(ctx, "rm -f "+quote(remotePath)); err != nil {
			return fmt.Errorf("reset remote archive: %w", err)
		}
		offset = 0
	}
	if offset < size {
		f, err := os.Open(local)
		if err != nil {
			return fmt.Errorf("open local archive: %w", err)
		}
		defer f.Close()
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return fmt.Errorf("seek local archive: %w", err)
		}
		redirect := ">"
		if offset > 0 {
			redirect = ">>"
		}
		var stderr bytes.Buffer
		err = host.RunStreaming(ctx, "cat "+redirect+" "+quote(remotePath), newProgressReader(f, offset, size, progress), io.Discard, &stderr)
		if err != nil {
			return fmt.Errorf("upload from byte %d: %w (%s)", offset, err, strings.TrimSpace(stderr.String()))
		}
	} else if progress != nil {
		progress(size, size)
	}

	got, err := remoteSize(ctx, host, remotePath)
	if err != nil {
		return err
	}
	if got != size {
		return fmt.Errorf("incomplete upload: remote has %d of %d bytes", got, size)
	}
	return nil
}

func writeCompressedImage(ctx context.Context, src Exporter, tag string) (name string, size int64, err error) {
	tar, err := src.Save(ctx, tag)
	if err != nil {
		return "", 0, err
	}
	defer tar.Close()

	f, err := os.CreateTemp("", "local-deploy-image-*.tar.gz")
	if err != nil {
		return "", 0, fmt.Errorf("create local image archive: %w", err)
	}
	defer func() {
		if err != nil {
			_ = os.Remove(f.Name())
		}
	}()
	if err := compress(f, tar); err != nil {
		_ = f.Close()
		return "", 0, err
	}
	info, err := f.Stat()
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", 0, fmt.Errorf("finish local image archive: %w", err)
	}
	return f.Name(), info.Size(), nil
}

func compress(dst io.Writer, src io.Reader) error {
	gz, err := gzip.NewWriterLevel(dst, gzip.BestSpeed)
	if err != nil {
		return fmt.Errorf("create gzip writer: %w", err)
	}
	if _, err := io.Copy(gz, src); err != nil {
		_ = gz.Close()
		return fmt.Errorf("compress image: %w", err)
	}
	if err := gz.Close(); err != nil {
		return fmt.Errorf("compress image: %w", err)
	}
	return nil
}

func remoteSize(ctx context.Context, host Runner, name string) (int64, error) {
	out, err := host.Run(ctx, fmt.Sprintf("stat -c %%s %s 2>/dev/null || echo 0", quote(name)))
	if err != nil {
		return 0, fmt.Errorf("check remote archive size: %w", err)
	}
	size, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse remote archive size %q: %w", strings.TrimSpace(out), err)
	}
	return size, nil
}

// progressReader reports bytes read through a Progress callback, rate-limited.
type progressReader struct {
	r        io.Reader
	sent     int64
	total    int64
	progress Progress
	last     time.Time
}

func newProgressReader(r io.Reader, offset, total int64, progress Progress) *progressReader {
	return &progressReader{r: r, sent: offset, total: total, progress: progress}
}

func (p *progressReader) Read(buf []byte) (int, error) {
	n, err := p.r.Read(buf)
	p.sent += int64(n)
	if p.progress != nil && (err == io.EOF || p.sent == p.total || time.Since(p.last) >= 75*time.Millisecond) {
		p.last = time.Now()
		p.progress(p.sent, p.total)
	}
	return n, err
}

// quote returns s as a single POSIX shell word.
func quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

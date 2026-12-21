package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"

	"golang.org/x/crypto/ssh"
)

// missingFileStatus is the exit status ReadFile's script uses for "no such file".
const missingFileStatus = 44

// ReadFile returns the content of a regular file on the host. If the file does not exist,
// the error satisfies errors.Is(err, fs.ErrNotExist).
func (c *Client) ReadFile(ctx context.Context, name string) ([]byte, error) {
	cmd := fmt.Sprintf("if [ -f %[1]s ]; then exec cat %[1]s; else exit %[2]d; fi", Quote(name), missingFileStatus)
	var stdout, stderr bytes.Buffer
	err := c.RunStreaming(ctx, cmd, nil, &stdout, &stderr)
	var exitErr *ssh.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitStatus() == missingFileStatus {
		return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrNotExist}
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, commandError(err, "", stderr.String()))
	}
	return stdout.Bytes(), nil
}

// WriteFile atomically replaces name with data and the given permission bits, creating
// parent directories. Data is streamed over stdin into a uniquely named temporary file in
// the same directory, then renamed into place, so readers never observe a partial file.
func (c *Client) WriteFile(ctx context.Context, name string, data []byte, perm fs.FileMode) error {
	cmd := fmt.Sprintf(
		`set -e; umask 077; mkdir -p %[1]s; t=$(mktemp %[1]s/.local-deploy.XXXXXX); `+
			`trap 'rm -f "$t"' EXIT; cat > "$t"; chmod %04[3]o "$t"; mv -f "$t" %[2]s; trap - EXIT`,
		Quote(path.Dir(name)), Quote(name), perm.Perm())
	var stdout, stderr bytes.Buffer
	if err := c.RunStreaming(ctx, cmd, bytes.NewReader(data), &stdout, &stderr); err != nil {
		return fmt.Errorf("write %s: %w", name, commandError(err, stdout.String(), stderr.String()))
	}
	return nil
}

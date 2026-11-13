package transport

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// ErrLockContended indicates another deployment, rollback, or destroy operation holds .deploy.lock.
var ErrLockContended = errors.New("another deployment operation is currently holding the remote .deploy.lock")

// RemoteLock represents an active remote advisory `flock` tied to an open SSH session.
// Closing or dropping the SSH connection automatically releases the kernel lock.
type RemoteLock struct {
	once   sync.Once
	sess   *ssh.Session
	stdin  io.WriteCloser
	waitCh chan error
}

// AcquireLock acquires a non-blocking exclusive `flock` on lockFilePath on the remote server.
func (c *Client) AcquireLock(ctx context.Context, lockFilePath string) (*RemoteLock, error) {
	sess, err := c.newSession()
	if err != nil {
		return nil, err
	}

	stdin, err := sess.StdinPipe()
	if err != nil {
		_ = sess.Close()
		return nil, fmt.Errorf("open lock stdin pipe: %w", err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		_ = sess.Close()
		return nil, fmt.Errorf("open lock stdout pipe: %w", err)
	}
	var stderr bytes.Buffer
	sess.Stderr = &stderr

	dir := path.Dir(lockFilePath)
	cmd := fmt.Sprintf(
		"mkdir -p %s && exec flock -n %s sh -c 'echo ACQUIRED; cat >/dev/null'",
		ShellQuote(dir),
		ShellQuote(lockFilePath),
	)

	if err := sess.Start(cmd); err != nil {
		_ = sess.Close()
		return nil, fmt.Errorf("start remote flock: %w", err)
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- sess.Wait()
	}()

	acquiredCh := make(chan error, 1)
	go func() {
		br := bufio.NewReader(stdout)
		line, rErr := br.ReadString('\n')
		if rErr != nil {
			acquiredCh <- rErr
			return
		}
		if strings.TrimSpace(line) == "ACQUIRED" {
			acquiredCh <- nil
			return
		}
		acquiredCh <- fmt.Errorf("unexpected flock handshake output %q", strings.TrimSpace(line))
	}()

	select {
	case <-ctx.Done():
		_ = stdin.Close()
		_ = sess.Close()
		return nil, ctx.Err()
	case waitErr := <-waitCh:
		_ = stdin.Close()
		_ = sess.Close()
		if waitErr != nil {
			return nil, fmt.Errorf("%w (%s)", ErrLockContended, strings.TrimSpace(stderr.String()))
		}
		return nil, ErrLockContended
	case acqErr := <-acquiredCh:
		if acqErr != nil {
			_ = stdin.Close()
			_ = sess.Close()
			if waitErr := <-waitCh; waitErr != nil {
				return nil, fmt.Errorf("%w: %v", ErrLockContended, waitErr)
			}
			return nil, fmt.Errorf("acquire remote lock: %w", acqErr)
		}
	}

	return &RemoteLock{
		sess:   sess,
		stdin:  stdin,
		waitCh: waitCh,
	}, nil
}

// Release unlocks the remote .deploy.lock cleanly by closing stdin and awaiting remote exit.
func (l *RemoteLock) Release() error {
	if l == nil {
		return nil
	}
	var relErr error
	l.once.Do(func() {
		_ = l.stdin.Close()
		select {
		case err := <-l.waitCh:
			var exitErr *ssh.ExitError
			if err != nil && !errors.As(err, &exitErr) && !errors.Is(err, io.EOF) {
				relErr = err
			}
		case <-time.After(500 * time.Millisecond):
		}
		_ = l.sess.Close()
	})
	return relErr
}

package remote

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

// ErrLockHeld reports that another local-deploy operation holds the site's deploy lock.
var ErrLockHeld = errors.New("another local-deploy operation is running for this site")

// Lock is a remote `flock` held by an open SSH session. The kernel releases it when the
// session ends, so a crashed or disconnected client never leaves a stale lock behind.
type Lock struct {
	once  sync.Once
	sess  *ssh.Session
	stdin io.WriteCloser
	done  chan error
}

// AcquireLock takes an exclusive, non-blocking flock on lockPath (creating its directory).
// It returns ErrLockHeld if another process holds the lock.
func (c *Client) AcquireLock(ctx context.Context, lockPath string) (*Lock, error) {
	sess, err := c.newSession()
	if err != nil {
		return nil, err
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		_ = sess.Close()
		return nil, fmt.Errorf("open lock stdin: %w", err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		_ = sess.Close()
		return nil, fmt.Errorf("open lock stdout: %w", err)
	}
	var stderr bytes.Buffer
	sess.Stderr = &stderr

	// The holder prints ACQUIRED, then blocks reading stdin; closing stdin releases the lock.
	cmd := fmt.Sprintf("mkdir -p %s && exec flock -n %s sh -c 'echo ACQUIRED; cat >/dev/null'",
		Quote(path.Dir(lockPath)), Quote(lockPath))
	if err := sess.Start(cmd); err != nil {
		_ = sess.Close()
		return nil, fmt.Errorf("start remote flock: %w", err)
	}

	done := make(chan error, 1)
	go func() { done <- sess.Wait() }()
	acquired := make(chan error, 1)
	go func() {
		line, err := bufio.NewReader(stdout).ReadString('\n')
		switch {
		case err != nil:
			acquired <- err
		case strings.TrimSpace(line) != "ACQUIRED":
			acquired <- fmt.Errorf("unexpected flock output %q", strings.TrimSpace(line))
		default:
			acquired <- nil
		}
	}()

	fail := func(err error) (*Lock, error) {
		_ = stdin.Close()
		_ = sess.Close()
		return nil, err
	}
	select {
	case <-ctx.Done():
		return fail(ctx.Err())
	case err := <-done:
		if err != nil && strings.TrimSpace(stderr.String()) != "" {
			return fail(fmt.Errorf("%w (%s)", ErrLockHeld, strings.TrimSpace(stderr.String())))
		}
		return fail(ErrLockHeld)
	case err := <-acquired:
		if err != nil {
			if waitErr := <-done; waitErr != nil {
				return fail(fmt.Errorf("%w: %v", ErrLockHeld, waitErr))
			}
			return fail(fmt.Errorf("acquire remote lock: %w", err))
		}
	}
	return &Lock{sess: sess, stdin: stdin, done: done}, nil
}

// Release unlocks. It is safe to call more than once and on a nil *Lock.
func (l *Lock) Release() error {
	if l == nil {
		return nil
	}
	var err error
	l.once.Do(func() {
		_ = l.stdin.Close()
		select {
		case waitErr := <-l.done:
			var exitErr *ssh.ExitError
			if waitErr != nil && !errors.As(waitErr, &exitErr) && !errors.Is(waitErr, io.EOF) {
				err = waitErr
			}
		case <-time.After(500 * time.Millisecond):
		}
		_ = l.sess.Close()
	})
	return err
}

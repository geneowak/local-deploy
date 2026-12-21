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

// ErrLockHeld reports that another local-deploy operation holds the lock.
var ErrLockHeld = errors.New("another local-deploy operation is running for this site")

// ErrLockLost reports that a held lock ended early, for example because the SSH
// connection dropped.
var ErrLockLost = errors.New("lost the remote lock")

// lockBusyExit is the exit code flock uses when the lock is held (-E), so it differs from
// other failures such as a directory that cannot be created (M-01).
const lockBusyExit = 75

// Lock is a remote `flock` held by an open SSH session. The kernel releases it when the
// session ends, so a crashed or disconnected client never leaves a stale lock behind.
type Lock struct {
	once     sync.Once
	sess     *ssh.Session
	stdin    io.WriteCloser
	done     chan error
	released chan struct{}

	mu   sync.Mutex
	lost error
}

// AcquireLock takes an exclusive flock on lockPath, creating its directory. With wait 0 it
// fails at once with ErrLockHeld if another process holds the lock; otherwise it waits up
// to wait for it.
func (c *Client) AcquireLock(ctx context.Context, lockPath string, wait time.Duration) (*Lock, error) {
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
	mode := "-n"
	if wait > 0 {
		mode = fmt.Sprintf("-w %d", int(wait.Round(time.Second).Seconds()))
	}
	cmd := fmt.Sprintf("mkdir -p %s && exec flock %s -E %d %s sh -c 'echo ACQUIRED; cat >/dev/null'",
		Quote(path.Dir(lockPath)), mode, lockBusyExit, Quote(lockPath))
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
	// failed explains why the lock command exited before acquiring the lock.
	failed := func(waitErr error) error {
		if exitErr, ok := errors.AsType[*ssh.ExitError](waitErr); ok && exitErr.ExitStatus() == lockBusyExit {
			return ErrLockHeld
		}
		return commandError(fmt.Errorf("take the lock %s: %w", lockPath, waitErr), "", stderr.String())
	}
	select {
	case <-ctx.Done():
		return fail(ctx.Err())
	case err := <-done:
		if err == nil {
			err = errors.New("the lock command exited")
		}
		return fail(failed(err))
	case err := <-acquired:
		if err != nil {
			if waitErr := <-done; waitErr != nil {
				return fail(failed(waitErr))
			}
			return fail(fmt.Errorf("take the lock %s: %w", lockPath, err))
		}
	}

	l := &Lock{sess: sess, stdin: stdin, done: make(chan error, 1), released: make(chan struct{})}
	go l.watch(done)
	return l, nil
}

// watch records the lock as lost if its session ends before Release.
func (l *Lock) watch(done <-chan error) {
	err := <-done
	select {
	case <-l.released:
	default:
		l.mu.Lock()
		l.lost = fmt.Errorf("%w: the lock session ended (%v)", ErrLockLost, err)
		l.mu.Unlock()
	}
	l.done <- err
}

// Err returns nil while the lock is held, and an error matching ErrLockLost once it has
// ended without Release.
func (l *Lock) Err() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lost
}

// Release unlocks. It is safe to call more than once and on a nil *Lock.
func (l *Lock) Release() error {
	if l == nil {
		return nil
	}
	var err error
	l.once.Do(func() {
		close(l.released)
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

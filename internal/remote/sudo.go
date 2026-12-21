package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
)

type runner interface {
	Run(ctx context.Context, command string) (string, error)
	RunStreaming(ctx context.Context, command string, stdin io.Reader, stdout, stderr io.Writer) error
}

// sudoManager elevates commands with sudo. On first use it probes `sudo -n true`; if that
// fails it fetches the password once, verifies it with `sudo -S -k`, and keeps it in memory
// for the life of the Client only. The password always travels over stdin.
type sudoManager struct {
	host     runner
	password func() (string, error)

	mu       sync.Mutex
	ready    bool
	nopasswd bool
	secret   []byte
}

func (s *sudoManager) run(ctx context.Context, command string) (string, error) {
	s.mu.Lock()
	if err := s.ensureReady(ctx); err != nil {
		s.mu.Unlock()
		return "", err
	}
	nopasswd := s.nopasswd
	secret := bytes.Clone(s.secret)
	s.mu.Unlock()
	defer clear(secret)

	wrapped := "sh -c " + Quote(command)
	if nopasswd {
		return s.host.Run(ctx, "sudo -n -- "+wrapped)
	}

	stdin := bytes.NewBuffer(append(secret, '\n'))
	var stdout, stderr bytes.Buffer
	err := s.host.RunStreaming(ctx, "sudo -S -p '' -- "+wrapped, stdin, &stdout, &stderr)
	clear(stdin.Bytes())
	if err != nil {
		return stdout.String(), fmt.Errorf("sudo: %w", commandError(err, stdout.String(), stderr.String()))
	}
	return stdout.String(), nil
}

func (s *sudoManager) ensureReady(ctx context.Context) error {
	if s.ready {
		return nil
	}
	if _, err := s.host.Run(ctx, "sudo -n true"); err == nil {
		s.ready, s.nopasswd = true, true
		return nil
	}
	if s.password == nil {
		return errors.New("sudo requires a password: set DEPLOY_SUDO_PASSWORD, run interactively, or configure passwordless sudo")
	}
	pw, err := s.password()
	if err != nil {
		return fmt.Errorf("get sudo password: %w", err)
	}
	if pw == "" {
		return errors.New("sudo password is empty")
	}

	stdin := bytes.NewBufferString(pw + "\n")
	var stdout, stderr bytes.Buffer
	if err := s.host.RunStreaming(ctx, "sudo -S -k -p '' true", stdin, &stdout, &stderr); err != nil {
		return errors.New("sudo authentication failed: wrong password, or the user is not allowed to use sudo")
	}
	s.secret = []byte(pw)
	s.ready = true
	return nil
}

func (s *sudoManager) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.secret)
	s.secret, s.ready, s.nopasswd = nil, false, false
}

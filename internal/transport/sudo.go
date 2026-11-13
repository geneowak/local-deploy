package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

// StreamingCommandRunner is the minimal interface required by SudoManager.
type StreamingCommandRunner interface {
	Run(ctx context.Context, command string) (string, error)
	RunStreaming(ctx context.Context, command string, stdin io.Reader, stdout, stderr io.Writer) error
}

// SudoManager handles remote privilege elevation over SSH:
//  1. Probes `sudo -n true` once per session.
//  2. Executes `sudo -n -- sh -c ...` directly when NOPASSWD is active.
//  3. Prompts once for a sudo password when required, verifies it via `sudo -S -k -p ” true`,
//     caches it in memory for the current invocation only, and feeds subsequent calls via stdin.
type SudoManager struct {
	runner         StreamingCommandRunner
	passwordPrompt func() (string, error)

	mu       sync.Mutex
	probed   bool
	nopasswd bool
	password []byte
}

// NewSudoManager constructs a SudoManager bound to runner.
func NewSudoManager(runner StreamingCommandRunner, passwordPrompt func() (string, error)) *SudoManager {
	return &SudoManager{
		runner:         runner,
		passwordPrompt: passwordPrompt,
	}
}

// EnsureReady verifies sudo capability up front (used during `check`, `init`, `deploy`, etc.).
func (s *SudoManager) EnsureReady(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ensureReadyLocked(ctx)
}

// RunSudo executes command under `sudo sh -c` without leaking any password in arguments or logs.
func (s *SudoManager) RunSudo(ctx context.Context, command string) (string, error) {
	s.mu.Lock()
	if err := s.ensureReadyLocked(ctx); err != nil {
		s.mu.Unlock()
		return "", err
	}
	nopass := s.nopasswd
	pwCopy := append([]byte(nil), s.password...)
	s.mu.Unlock()
	defer zeroBytes(pwCopy)

	wrapped := "sh -c " + ShellQuote(command)
	if nopass {
		return s.runner.Run(ctx, "sudo -n -- "+wrapped)
	}

	var stdinBuf bytes.Buffer
	stdinBuf.Write(pwCopy)
	stdinBuf.WriteByte('\n')

	var stdout, stderr bytes.Buffer
	err := s.runner.RunStreaming(ctx, "sudo -S -p '' -- "+wrapped, &stdinBuf, &stdout, &stderr)
	outStr := stdout.String()
	if err != nil {
		errText := strings.TrimSpace(stderr.String())
		if errText == "" {
			errText = strings.TrimSpace(outStr)
		}
		if errText != "" {
			return outStr, fmt.Errorf("sudo command failed (%w): %s", err, errText)
		}
		return outStr, fmt.Errorf("sudo command failed: %w", err)
	}
	return outStr, nil
}

// Clear wipes any cached sudo password from memory.
func (s *SudoManager) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	zeroBytes(s.password)
	s.password = nil
	s.probed = false
	s.nopasswd = false
}

func (s *SudoManager) ensureReadyLocked(ctx context.Context) error {
	if s.probed {
		return nil
	}

	if _, err := s.runner.Run(ctx, "sudo -n true"); err == nil {
		s.probed = true
		s.nopasswd = true
		return nil
	}

	if s.passwordPrompt == nil {
		return errors.New("remote sudo requires a password, and interactive password prompting is unavailable")
	}

	pw, err := s.passwordPrompt()
	if err != nil {
		return fmt.Errorf("prompt for sudo password: %w", err)
	}
	if pw == "" {
		return errors.New("empty sudo password provided")
	}

	var stdinBuf bytes.Buffer
	stdinBuf.WriteString(pw)
	stdinBuf.WriteByte('\n')

	var stdout, stderr bytes.Buffer
	if err := s.runner.RunStreaming(ctx, "sudo -S -k -p '' true", &stdinBuf, &stdout, &stderr); err != nil {
		return errors.New("sudo authentication failed: incorrect password or user is not in sudoers")
	}

	s.password = []byte(pw)
	s.nopasswd = false
	s.probed = true
	return nil
}

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

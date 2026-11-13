package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/geneowak/local-deploy/internal/config"
)

// AuthMethodProvider abstracts SSH authentication mechanisms (public keys/ssh-agent in v1,
// extensible to password or keyboard-interactive in future iterations).
type AuthMethodProvider interface {
	AuthMethods() ([]ssh.AuthMethod, io.Closer, error)
}

// KeyAuthProvider resolves SSH public-key authentication from an explicit key path,
// SSH_AUTH_SOCK ssh-agent, or standard ~/.ssh/id_ed25519 and ~/.ssh/id_rsa keys.
type KeyAuthProvider struct {
	ExplicitKeyPath  string
	AuthSock         string
	DefaultKeyPaths  []string
	PassphrasePrompt func(keyPath string) ([]byte, error)
}

func (p *KeyAuthProvider) AuthMethods() ([]ssh.AuthMethod, io.Closer, error) {
	if strings.TrimSpace(p.ExplicitKeyPath) != "" {
		signer, err := loadPrivateKeyFile(p.ExplicitKeyPath, p.PassphrasePrompt)
		if err != nil {
			return nil, nil, err
		}
		return []ssh.AuthMethod{ssh.PublicKeys(signer)}, nil, nil
	}

	var signers []ssh.Signer
	var agentConn net.Conn

	sock := p.AuthSock
	if sock == "" {
		sock = os.Getenv("SSH_AUTH_SOCK")
	}
	if sock != "" {
		if conn, err := net.DialTimeout("unix", sock, 2*time.Second); err == nil {
			agSigners, agErr := agent.NewClient(conn).Signers()
			if agErr == nil && len(agSigners) > 0 {
				signers = append(signers, agSigners...)
				agentConn = conn
			} else {
				_ = conn.Close()
			}
		}
	}

	candidates := p.DefaultKeyPaths
	if len(candidates) == 0 {
		if home, err := os.UserHomeDir(); err == nil {
			candidates = []string{
				filepath.Join(home, ".ssh", "id_ed25519"),
				filepath.Join(home, ".ssh", "id_rsa"),
			}
		}
	}
	for _, candidate := range candidates {
		if _, err := os.Stat(candidate); err != nil {
			continue
		}
		signer, err := loadPrivateKeyFile(candidate, p.PassphrasePrompt)
		if err != nil {
			if agentConn != nil {
				_ = agentConn.Close()
			}
			return nil, nil, err
		}
		signers = append(signers, signer)
	}

	if len(signers) == 0 {
		return nil, nil, errors.New("no usable SSH authentication keys found (set DEPLOY_SSH_KEY_PATH or start ssh-agent)")
	}
	return []ssh.AuthMethod{ssh.PublicKeys(signers...)}, agentConn, nil
}

func loadPrivateKeyFile(path string, prompt func(string) ([]byte, error)) (ssh.Signer, error) {
	pemBytes, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read SSH private key %q: %w", path, err)
	}
	signer, err := ssh.ParsePrivateKey(pemBytes)
	if err == nil {
		return signer, nil
	}
	var passErr *ssh.PassphraseMissingError
	if errors.As(err, &passErr) {
		if prompt == nil {
			return nil, fmt.Errorf("SSH key %q is encrypted and no passphrase prompt is available", path)
		}
		passphrase, pErr := prompt(path)
		if pErr != nil {
			return nil, fmt.Errorf("read passphrase for %q: %w", path, pErr)
		}
		signer, err = ssh.ParsePrivateKeyWithPassphrase(pemBytes, passphrase)
		for i := range passphrase {
			passphrase[i] = 0
		}
		if err != nil {
			return nil, fmt.Errorf("decrypt SSH private key %q: %w", path, err)
		}
		return signer, nil
	}
	return nil, fmt.Errorf("parse SSH private key %q: %w", path, err)
}

// BuildHostKeyCallback creates a known_hosts callback that strictly blocks changed host keys (MITM)
// and optionally prompts to trust unknown hosts on first connection (TOFU).
func BuildHostKeyCallback(
	knownHostsPath string,
	trustPrompt func(host, keyType, fingerprint string) (bool, error),
) (ssh.HostKeyCallback, error) {
	if knownHostsPath == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("locate home directory for known_hosts: %w", err)
		}
		knownHostsPath = filepath.Join(home, ".ssh", "known_hosts")
	}

	if _, err := os.Stat(knownHostsPath); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(knownHostsPath), 0o700); err != nil {
			return nil, fmt.Errorf("create ~/.ssh directory: %w", err)
		}
		if err := os.WriteFile(knownHostsPath, nil, 0o600); err != nil {
			return nil, fmt.Errorf("initialize known_hosts: %w", err)
		}
	}

	var mu sync.Mutex
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		mu.Lock()
		defer mu.Unlock()

		cb, err := knownhosts.New(knownHostsPath)
		if err != nil {
			return fmt.Errorf("load known_hosts %q: %w", knownHostsPath, err)
		}
		err = cb(hostname, remote, key)
		if err == nil {
			return nil
		}

		var keyErr *knownhosts.KeyError
		if !errors.As(err, &keyErr) {
			return err
		}
		// Changed host key -> never allow interactive bypass.
		if len(keyErr.Want) > 0 {
			return fmt.Errorf(
				"REMOTE HOST IDENTIFICATION HAS CHANGED for %s (%s): refusing connection to prevent man-in-the-middle attack",
				hostname, ssh.FingerprintSHA256(key),
			)
		}
		if trustPrompt == nil {
			return fmt.Errorf("unknown SSH host key for %s (%s) and interactive trust prompt is disabled", hostname, ssh.FingerprintSHA256(key))
		}

		trusted, pErr := trustPrompt(hostname, key.Type(), ssh.FingerprintSHA256(key))
		if pErr != nil {
			return fmt.Errorf("confirm SSH host key: %w", pErr)
		}
		if !trusted {
			return fmt.Errorf("SSH host key for %s was not trusted", hostname)
		}

		line := knownhosts.Line([]string{knownhosts.Normalize(hostname)}, key) + "\n"
		f, fErr := os.OpenFile(knownHostsPath, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
		if fErr != nil {
			return fmt.Errorf("open known_hosts for append: %w", fErr)
		}
		defer f.Close()
		if _, wErr := f.WriteString(line); wErr != nil {
			return fmt.Errorf("append host key to known_hosts: %w", wErr)
		}
		return nil
	}, nil
}

// ClientOptions configures an SSH Client connection.
type ClientOptions struct {
	Host            string
	Port            int
	User            string
	Timeout         time.Duration
	AuthProvider    AuthMethodProvider
	HostKeyCallback ssh.HostKeyCallback
	SudoPrompt      func() (string, error)
}

// Client manages persistent SSH command execution, sudo elevation, remote flock locks,
// and TCP tunneling for agentless health checks.
type Client struct {
	opts      ClientOptions
	mu        sync.RWMutex
	sshClient *ssh.Client
	agentConn io.Closer
	sudo      *SudoManager
}

// Dial establishes a new SSH Client connection.
func Dial(ctx context.Context, opts ClientOptions) (*Client, error) {
	if opts.Port == 0 {
		opts.Port = config.DefaultSSHPort
	}
	if opts.Timeout == 0 {
		opts.Timeout = 15 * time.Second
	}
	if opts.AuthProvider == nil {
		opts.AuthProvider = &KeyAuthProvider{}
	}
	if opts.HostKeyCallback == nil {
		cb, err := BuildHostKeyCallback("", nil)
		if err != nil {
			return nil, err
		}
		opts.HostKeyCallback = cb
	}

	c := &Client{opts: opts}
	c.sudo = NewSudoManager(c, opts.SudoPrompt)
	if err := c.Reconnect(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

// Reconnect closes any existing SSH connection and dials a fresh session (useful after
// adding DEPLOY_USER to the `docker` group so updated group membership takes effect).
func (c *Client) Reconnect(ctx context.Context) error {
	methods, agentCloser, err := c.opts.AuthProvider.AuthMethods()
	if err != nil {
		return err
	}

	sshCfg := &ssh.ClientConfig{
		User:            c.opts.User,
		Auth:            methods,
		HostKeyCallback: c.opts.HostKeyCallback,
		Timeout:         c.opts.Timeout,
	}

	addr := net.JoinHostPort(c.opts.Host, strconv.Itoa(c.opts.Port))
	dialer := net.Dialer{Timeout: c.opts.Timeout}
	rawConn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		if agentCloser != nil {
			_ = agentCloser.Close()
		}
		return fmt.Errorf("dial SSH %s: %w", addr, err)
	}

	sshConn, chans, reqs, err := ssh.NewClientConn(rawConn, addr, sshCfg)
	if err != nil {
		_ = rawConn.Close()
		if agentCloser != nil {
			_ = agentCloser.Close()
		}
		return fmt.Errorf("SSH handshake with %s: %w", addr, err)
	}
	newClient := ssh.NewClient(sshConn, chans, reqs)

	c.mu.Lock()
	oldClient := c.sshClient
	oldAgent := c.agentConn
	c.sshClient = newClient
	c.agentConn = agentCloser
	c.mu.Unlock()

	if oldClient != nil {
		_ = oldClient.Close()
	}
	if oldAgent != nil {
		_ = oldAgent.Close()
	}
	return nil
}

// Close releases cached sudo credentials, the SSH connection, and any ssh-agent socket.
func (c *Client) Close() error {
	if c.sudo != nil {
		c.sudo.Clear()
	}
	c.mu.Lock()
	sshCli := c.sshClient
	ag := c.agentConn
	c.sshClient = nil
	c.agentConn = nil
	c.mu.Unlock()

	var firstErr error
	if sshCli != nil {
		if err := sshCli.Close(); err != nil {
			firstErr = err
		}
	}
	if ag != nil {
		if err := ag.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Run executes command remotely and returns combined trimmed output or a descriptive error.
func (c *Client) Run(ctx context.Context, command string) (string, error) {
	var stdout, stderr bytes.Buffer
	err := c.RunStreaming(ctx, command, nil, &stdout, &stderr)
	outStr := stdout.String()
	if err != nil {
		errText := strings.TrimSpace(stderr.String())
		if errText == "" {
			errText = strings.TrimSpace(outStr)
		}
		if errText != "" {
			return outStr, fmt.Errorf("remote command failed (%w): %s", err, errText)
		}
		return outStr, fmt.Errorf("remote command failed: %w", err)
	}
	return outStr, nil
}

// RunSudo executes command with root privileges via NOPASSWD or stdin-piped sudo elevation.
func (c *Client) RunSudo(ctx context.Context, command string) (string, error) {
	return c.sudo.RunSudo(ctx, command)
}

// RunStreaming attaches optional stdin, stdout, and stderr streams to a remote SSH command
// and cancels the remote session cleanly if ctx is cancelled.
func (c *Client) RunStreaming(ctx context.Context, command string, stdin io.Reader, stdout, stderr io.Writer) error {
	sess, err := c.newSession()
	if err != nil {
		return err
	}
	defer sess.Close()

	sess.Stdin = stdin
	sess.Stdout = stdout
	sess.Stderr = stderr

	if err := sess.Start(command); err != nil {
		return fmt.Errorf("start SSH command: %w", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- sess.Wait()
	}()

	select {
	case <-ctx.Done():
		_ = sess.Signal(ssh.SIGTERM)
		_ = sess.Close()
		return ctx.Err()
	case err := <-done:
		return err
	}
}

// DialTCP opens a TCP connection from the remote SSH host to addr (for example,
// "127.0.0.1:8080" for agentless HTTP health polling).
func (c *Client) DialTCP(ctx context.Context, addr string) (net.Conn, error) {
	c.mu.RLock()
	sshCli := c.sshClient
	c.mu.RUnlock()
	if sshCli == nil {
		return nil, errors.New("SSH client is closed")
	}
	conn, err := sshCli.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("dial remote TCP %s via SSH tunnel: %w", addr, err)
	}
	return conn, nil
}

// DetectRemoteArch runs `uname -m` over SSH and returns the canonical Docker Linux platform
// ("linux/amd64", "linux/arm64", or "linux/arm/v7").
func (c *Client) DetectRemoteArch(ctx context.Context) (string, error) {
	out, err := c.Run(ctx, "uname -m")
	if err != nil {
		return "", fmt.Errorf("detect remote CPU architecture: %w", err)
	}
	return config.NormalizeUnameArch(out)
}

func (c *Client) newSession() (*ssh.Session, error) {
	c.mu.RLock()
	sshCli := c.sshClient
	c.mu.RUnlock()
	if sshCli == nil {
		return nil, errors.New("SSH client is closed")
	}
	sess, err := sshCli.NewSession()
	if err != nil {
		return nil, fmt.Errorf("open SSH session: %w", err)
	}
	return sess, nil
}

// ShellQuote wraps s in POSIX single quotes so arbitrary strings pass safely to remote `sh -c`.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

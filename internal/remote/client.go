// Package remote runs commands on the deployment host over SSH.
//
// It owns everything that touches the wire: dialing and re-dialing, host-key checks,
// sudo elevation, the deploy lock, file reads and writes (streamed over stdin, never
// embedded in argv), and TCP tunnels used for health checks. It knows nothing about
// configuration files, drivers, or terminal output; callers pass plain values and callbacks.
package remote

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

const (
	defaultPort    = 22
	defaultTimeout = 15 * time.Second
	// keepAliveInterval keeps idle connections open through NAT and firewalls, for example
	// while a long local build runs and the lock session sits idle.
	keepAliveInterval = 15 * time.Second
)

// Options configures a Client.
type Options struct {
	Host    string
	Port    int // defaults to 22
	User    string
	Timeout time.Duration // dial and handshake timeout; defaults to 15s

	Auth     KeyAuth
	HostKeys *HostKeys // required; see KnownHosts and PinnedHostKeys

	// Jump, if set, is a bastion host the connection goes through, like one ssh
	// ProxyJump hop. It is authenticated with the same Auth and checked with the same
	// HostKeys as the host.
	Jump *Jump

	// SudoPassword supplies the sudo password when passwordless sudo is not configured.
	// It is called at most once per Client. Nil means "no password available".
	SudoPassword func() (string, error)

	// Privilege selects how Privileged runs helper actions: PrivilegeAuto (the default),
	// PrivilegeHelper or PrivilegeSudo.
	Privilege string
}

// Jump is a bastion host. Port defaults to 22 and User to Options.User.
type Jump struct {
	Host string
	Port int
	User string
}

// Client is an SSH connection to the deployment host. It is safe for concurrent use.
type Client struct {
	opts Options
	sudo *sudoManager

	privMu  sync.Mutex
	helper  bool // Privileged uses the installed helper
	privSet bool // helper has been decided

	mu        sync.RWMutex
	conn      *ssh.Client
	jump      *ssh.Client // the bastion conn goes through, or nil
	agentConn io.Closer
	hostKey   string // the known_hosts line of the key the host presented
}

// Dial connects to the host described by opts.
func Dial(ctx context.Context, opts Options) (*Client, error) {
	if opts.Port == 0 {
		opts.Port = defaultPort
	}
	if opts.Timeout == 0 {
		opts.Timeout = defaultTimeout
	}
	if opts.HostKeys == nil {
		return nil, errors.New("remote: HostKeys is required")
	}
	switch opts.Privilege {
	case "":
		opts.Privilege = PrivilegeAuto
	case PrivilegeAuto, PrivilegeHelper, PrivilegeSudo:
	default:
		return nil, fmt.Errorf("remote: unknown privilege mode %q", opts.Privilege)
	}
	c := &Client{opts: opts}
	c.sudo = &sudoManager{host: c, password: opts.SudoPassword}
	if err := c.Reconnect(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

// Reconnect replaces the SSH connection with a fresh one. `init` uses it after adding the
// deploy user to the docker group, because group membership only applies to new logins.
func (c *Client) Reconnect(ctx context.Context) error {
	methods, agentConn, err := c.opts.Auth.methods()
	if err != nil {
		return err
	}
	closeAgent := func() {
		if agentConn != nil {
			_ = agentConn.Close()
		}
	}

	addr := net.JoinHostPort(c.opts.Host, strconv.Itoa(c.opts.Port))
	var jump *ssh.Client
	if j := c.opts.Jump; j != nil {
		jumpAddr := net.JoinHostPort(j.Host, strconv.Itoa(cmp.Or(j.Port, defaultPort)))
		if jump, err = c.connect(ctx, jumpAddr, cmp.Or(j.User, c.opts.User), methods, nil, new(ssh.PublicKey)); err != nil {
			closeAgent()
			return fmt.Errorf("jump host: %w", err)
		}
	}
	var hostKey ssh.PublicKey
	conn, err := c.connect(ctx, addr, c.opts.User, methods, jump, &hostKey)
	if err != nil {
		if jump != nil {
			_ = jump.Close()
		}
		closeAgent()
		return err
	}

	c.mu.Lock()
	oldConn, oldJump, oldAgent := c.conn, c.jump, c.agentConn
	c.conn, c.jump, c.agentConn = conn, jump, agentConn
	c.hostKey = knownhosts.Line([]string{knownhosts.Normalize(addr)}, hostKey)
	c.mu.Unlock()
	// `init` installs the helper and then reconnects: decide the mode again.
	c.privMu.Lock()
	c.privSet = false
	c.privMu.Unlock()

	if oldConn != nil {
		_ = oldConn.Close()
	}
	if oldJump != nil {
		_ = oldJump.Close()
	}
	if oldAgent != nil {
		_ = oldAgent.Close()
	}
	return nil
}

// connect dials addr, directly or through the jump host, and logs in as user. It stores
// the host key it verified in hostKey.
func (c *Client) connect(ctx context.Context, addr, user string, methods []ssh.AuthMethod, through *ssh.Client, hostKey *ssh.PublicKey) (*ssh.Client, error) {
	var raw net.Conn
	var err error
	if through != nil {
		raw, err = through.DialContext(ctx, "tcp", addr)
	} else {
		dialer := net.Dialer{Timeout: c.opts.Timeout}
		raw, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, fmt.Errorf("dial ssh %s: %w", addr, err)
	}
	// ClientConfig.Timeout covers dialing only. A server that accepts the connection and
	// then says nothing would hang the handshake, so it must present its host key in time.
	// After that a person may be answering a prompt, and only ctx ends the handshake.
	answered := false
	silent := time.AfterFunc(c.opts.Timeout, func() { _ = raw.Close() })
	stopWatching := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stopWatching()
	verify := c.opts.HostKeys.callback()
	cfg := &ssh.ClientConfig{
		User: user,
		Auth: methods,
		HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			answered = silent.Stop()
			if err := verify(hostname, remote, key); err != nil {
				return err
			}
			*hostKey = key
			return nil
		},
		HostKeyAlgorithms: c.opts.HostKeys.algorithms(addr, raw.RemoteAddr()),
	}
	sshConn, chans, reqs, err := ssh.NewClientConn(raw, addr, cfg)
	if err != nil {
		_ = raw.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !answered && !silent.Stop() {
			err = fmt.Errorf("no answer within %s", c.opts.Timeout)
		}
		return nil, fmt.Errorf("ssh handshake with %s: %w", addr, err)
	}
	conn := ssh.NewClient(sshConn, chans, reqs)
	go keepAlive(conn, keepAliveInterval)
	return conn, nil
}

// HostKeyLine returns the known_hosts line of the host key that the connection verified,
// such as "[203.0.113.7]:2222 ssh-ed25519 AAAA…". It pins the host for CI: unlike a fresh
// ssh-keyscan, it is the key this session already trusted.
func (c *Client) HostKeyLine() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.hostKey
}

// SudoPassword returns the sudo password after checking it against the host, or "" when
// sudo needs none. Like every sudo use, it asks Options.SudoPassword at most once.
func (c *Client) SudoPassword(ctx context.Context) (string, error) {
	return c.sudo.verifiedPassword(ctx)
}

// keepAlive sends a keepalive request every interval until the connection closes. If the
// server stops answering, it closes the connection, so commands and the lock session fail
// visibly instead of hanging.
func keepAlive(conn *ssh.Client, interval time.Duration) {
	closed := make(chan struct{})
	go func() {
		_ = conn.Wait()
		close(closed)
	}()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-closed:
			return
		case <-ticker.C:
		}
		reply := make(chan error, 1)
		go func() {
			// OpenSSH answers unknown global requests with a failure, which is fine: any
			// answer proves the connection is alive.
			_, _, err := conn.SendRequest("keepalive@openssh.com", true, nil)
			reply <- err
		}()
		select {
		case <-closed:
			return
		case err := <-reply:
			if err != nil {
				_ = conn.Close()
				return
			}
		case <-time.After(3 * interval):
			_ = conn.Close()
			return
		}
	}
}

// Close forgets any cached sudo password and closes the connection.
func (c *Client) Close() error {
	c.sudo.clear()

	c.mu.Lock()
	conn, jump, agentConn := c.conn, c.jump, c.agentConn
	c.conn, c.jump, c.agentConn = nil, nil, nil
	c.mu.Unlock()

	var errs []error
	if conn != nil {
		errs = append(errs, conn.Close())
	}
	if jump != nil {
		errs = append(errs, jump.Close())
	}
	if agentConn != nil {
		errs = append(errs, agentConn.Close())
	}
	return errors.Join(errs...)
}

// Run executes command and returns its stdout. On failure the error includes stderr.
func (c *Client) Run(ctx context.Context, command string) (string, error) {
	var stdout, stderr bytes.Buffer
	err := c.RunStreaming(ctx, command, nil, &stdout, &stderr)
	return stdout.String(), commandError(err, stdout.String(), stderr.String())
}

// RunStreaming executes command with the given streams attached. Cancelling ctx signals
// the remote process and closes the session.
func (c *Client) RunStreaming(ctx context.Context, command string, stdin io.Reader, stdout, stderr io.Writer) error {
	sess, err := c.newSession()
	if err != nil {
		return err
	}
	defer sess.Close()

	sess.Stdin, sess.Stdout, sess.Stderr = stdin, stdout, stderr
	if err := sess.Start(command); err != nil {
		return fmt.Errorf("start remote command: %w", err)
	}

	done := make(chan error, 1)
	go func() { done <- sess.Wait() }()

	select {
	case <-ctx.Done():
		_ = sess.Signal(ssh.SIGTERM)
		_ = sess.Close()
		return ctx.Err()
	case err := <-done:
		return err
	}
}

// RunSudo executes command as root. It uses passwordless sudo when available and otherwise
// the password from Options.SudoPassword, which is sent over stdin and never placed in argv.
func (c *Client) RunSudo(ctx context.Context, command string) (string, error) {
	return c.sudo.run(ctx, "sh -c "+Quote(command), nil)
}

// DialTCP opens a TCP connection from the remote host to addr, for example "127.0.0.1:8080".
func (c *Client) DialTCP(ctx context.Context, addr string) (net.Conn, error) {
	conn, err := c.current()
	if err != nil {
		return nil, err
	}
	tunnel, err := conn.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("dial %s through ssh: %w", addr, err)
	}
	return tunnel, nil
}

// Platform returns the host's Docker platform, such as "linux/amd64", based on `uname -m`.
func (c *Client) Platform(ctx context.Context) (string, error) {
	out, err := c.Run(ctx, "uname -m")
	if err != nil {
		return "", fmt.Errorf("detect remote architecture: %w", err)
	}
	return platformFromUname(out)
}

func platformFromUname(uname string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(uname)) {
	case "x86_64", "amd64":
		return "linux/amd64", nil
	case "aarch64", "arm64":
		return "linux/arm64", nil
	case "armv7l", "armhf":
		return "linux/arm/v7", nil
	default:
		return "", fmt.Errorf("unsupported remote architecture %q", strings.TrimSpace(uname))
	}
}

func (c *Client) current() (*ssh.Client, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.conn == nil {
		return nil, errors.New("ssh connection is closed")
	}
	return c.conn, nil
}

func (c *Client) newSession() (*ssh.Session, error) {
	conn, err := c.current()
	if err != nil {
		return nil, err
	}
	sess, err := conn.NewSession()
	if err != nil {
		return nil, fmt.Errorf("open ssh session: %w", err)
	}
	return sess, nil
}

// commandError decorates a failed remote command's error with its most useful output.
func commandError(err error, stdout, stderr string) error {
	if err == nil {
		return nil
	}
	detail := strings.TrimSpace(stderr)
	if detail == "" {
		detail = strings.TrimSpace(stdout)
	}
	if detail == "" {
		return fmt.Errorf("remote command failed: %w", err)
	}
	return fmt.Errorf("remote command failed (%w): %s", err, detail)
}

// Quote returns s as a single POSIX shell word.
func Quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

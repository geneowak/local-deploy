package remote_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"github.com/geneowak/local-deploy/internal/remote"
)

func dial(t *testing.T, s *testServer, opts remote.Options) *remote.Client {
	t.Helper()
	opts.Host, opts.Port, opts.User = s.host, s.portNum(), "deploy"
	if opts.HostKeys == nil {
		opts.HostKeys = pinned(t, s)
	}
	if opts.Auth.Key == nil && opts.Auth.KeyFile == "" {
		opts.Auth.KeyFile = s.clientKey
	}
	opts.Auth.AgentSocket = "/nonexistent"
	c, err := remote.Dial(t.Context(), opts)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// pinned trusts only the server's Ed25519 key, not its preferred ECDSA key.
func pinned(t *testing.T, s *testServer) *remote.HostKeys {
	t.Helper()
	keys, err := remote.PinnedHostKeys([]byte(fmt.Sprintf("[%s]:%s %s", s.host, s.port, ssh.MarshalAuthorizedKey(s.hostSigner.PublicKey()))))
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

func TestKnownHosts_TrustOnFirstUseThenRejectChangedKey(t *testing.T) {
	s := startServer(t)
	knownHosts := filepath.Join(t.TempDir(), "known_hosts")
	prompts := 0
	cb, err := remote.KnownHosts(knownHosts, func(_, _, _ string) (bool, error) {
		prompts++
		return true, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	passphrasePrompts := 0
	c := dial(t, s, remote.Options{
		HostKeys: cb,
		Auth: remote.KeyAuth{KeyFile: s.encKey, PassphrasePrompt: func(string) ([]byte, error) {
			passphrasePrompts++
			return []byte(s.encPass), nil
		}},
	})
	if prompts != 1 || passphrasePrompts != 1 {
		t.Fatalf("prompts: host=%d passphrase=%d, want 1 and 1", prompts, passphrasePrompts)
	}
	if platform, err := c.Platform(t.Context()); err != nil || platform != "linux/arm64" {
		t.Fatalf("Platform = %q, %v", platform, err)
	}
	if err := c.Reconnect(t.Context()); err != nil {
		t.Fatalf("Reconnect: %v", err)
	}
	if prompts != 1 {
		t.Fatalf("reconnect prompted again (%d prompts)", prompts)
	}

	// A different key recorded for the same host means the host key changed.
	_, otherPriv, _ := ed25519.GenerateKey(rand.Reader)
	other, _ := ssh.NewSignerFromKey(otherPriv)
	line := fmt.Sprintf("[%s]:%s %s", s.host, s.port, ssh.MarshalAuthorizedKey(other.PublicKey()))
	if err := os.WriteFile(knownHosts, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = remote.Dial(t.Context(), remote.Options{
		Host: s.host, Port: s.portNum(), User: "deploy",
		Auth:     remote.KeyAuth{KeyFile: s.clientKey, AgentSocket: "/nonexistent"},
		HostKeys: cb,
	})
	if err == nil || !strings.Contains(err.Error(), "host key for") || !strings.Contains(err.Error(), "has changed") {
		t.Fatalf("expected changed host key error, got %v", err)
	}
}

func TestPinnedHostKeys(t *testing.T) {
	s := startServer(t)
	pin := fmt.Sprintf("[%s]:%s %s", s.host, s.port, ssh.MarshalAuthorizedKey(s.hostSigner.PublicKey()))
	cb, err := remote.PinnedHostKeys([]byte(pin))
	if err != nil {
		t.Fatal(err)
	}
	// Key content (as from DEPLOY_SSH_KEY) instead of a file.
	c := dial(t, s, remote.Options{HostKeys: cb, Auth: remote.KeyAuth{Key: s.clientPEM}})
	// The verified key, as a line that pins it again (ci setup exports it).
	if got := c.HostKeyLine() + "\n"; got != pin {
		t.Fatalf("HostKeyLine = %q, want %q", got, pin)
	}

	unrelated, err := remote.PinnedHostKeys([]byte("other.example.com " + string(ssh.MarshalAuthorizedKey(s.hostSigner.PublicKey()))))
	if err != nil {
		t.Fatal(err)
	}
	_, err = remote.Dial(t.Context(), remote.Options{
		Host: s.host, Port: s.portNum(), User: "deploy",
		Auth:     remote.KeyAuth{Key: s.clientPEM},
		HostKeys: unrelated,
	})
	if err == nil || !strings.Contains(err.Error(), "not in DEPLOY_SSH_KNOWN_HOSTS") {
		t.Fatalf("expected unpinned host error, got %v", err)
	}
	if _, err := remote.PinnedHostKeys([]byte("not a known_hosts line")); err == nil {
		t.Fatal("expected parse error for malformed pin")
	}
}

func TestKeyAuth_EncryptedKeyNeedsPassphrase(t *testing.T) {
	s := startServer(t)
	enc, err := os.ReadFile(s.encKey)
	if err != nil {
		t.Fatal(err)
	}
	// Passphrase supplied up front (as from DEPLOY_SSH_KEY_PASSPHRASE): no prompt needed.
	dial(t, s, remote.Options{Auth: remote.KeyAuth{Key: enc, Passphrase: []byte(s.encPass)}})

	_, err = remote.Dial(t.Context(), remote.Options{
		Host: s.host, Port: s.portNum(), User: "deploy",
		Auth:     remote.KeyAuth{Key: enc, AgentSocket: "/nonexistent"},
		HostKeys: pinned(t, s),
	})
	if err == nil || !strings.Contains(err.Error(), "DEPLOY_SSH_KEY_PASSPHRASE") {
		t.Fatalf("expected passphrase hint, got %v", err)
	}
	_, err = remote.Dial(t.Context(), remote.Options{
		Host: s.host, Port: s.portNum(), User: "deploy",
		Auth:     remote.KeyAuth{AgentSocket: "/nonexistent", DefaultKeyFiles: []string{filepath.Join(t.TempDir(), "missing")}},
		HostKeys: pinned(t, s),
	})
	if err == nil || !strings.Contains(err.Error(), "no ssh key found") {
		t.Fatalf("expected missing key error, got %v", err)
	}
}

func TestRunSudo(t *testing.T) {
	s := startServer(t)
	asked := 0
	c := dial(t, s, remote.Options{SudoPassword: func() (string, error) {
		asked++
		return s.sudoPass, nil
	}})
	for _, cmd := range []string{"nginx -t", "systemctl reload nginx"} {
		out, err := c.RunSudo(t.Context(), cmd)
		if err != nil || !strings.HasPrefix(out, "SUDO:sh -c '"+cmd) {
			t.Fatalf("RunSudo(%q) = %q, %v", cmd, out, err)
		}
	}
	if asked != 1 {
		t.Fatalf("password requested %d times, want 1", asked)
	}

	wrong := dial(t, s, remote.Options{SudoPassword: func() (string, error) { return "wrong", nil }})
	if _, err := wrong.RunSudo(t.Context(), "id"); err == nil || !strings.Contains(err.Error(), "sudo authentication failed") {
		t.Fatalf("expected auth failure, got %v", err)
	}
	none := dial(t, s, remote.Options{})
	if _, err := none.RunSudo(t.Context(), "id"); err == nil || !strings.Contains(err.Error(), "DEPLOY_SUDO_PASSWORD") {
		t.Fatalf("expected missing password hint, got %v", err)
	}

	s.nopasswd = true
	nopass := dial(t, s, remote.Options{})
	if out, err := nopass.RunSudo(t.Context(), "id -u"); err != nil || !strings.HasPrefix(out, "NOPASSWD:") {
		t.Fatalf("NOPASSWD RunSudo = %q, %v", out, err)
	}
}

func TestLock(t *testing.T) {
	s := startServer(t)
	c := dial(t, s, remote.Options{})
	const lockPath = "/opt/deployments/example_com/.deploy.lock"

	first, err := c.AcquireLock(t.Context(), lockPath, 0)
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	if _, err := c.AcquireLock(t.Context(), lockPath, 0); !errors.Is(err, remote.ErrLockHeld) {
		t.Fatalf("second AcquireLock = %v, want ErrLockHeld", err)
	}
	if err := first.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := first.Release(); err != nil {
		t.Fatalf("second Release: %v", err)
	}
	again, err := c.AcquireLock(t.Context(), lockPath, 0)
	if err != nil {
		t.Fatalf("AcquireLock after release: %v", err)
	}
	if err := again.Err(); err != nil {
		t.Fatalf("Err on a held lock = %v", err)
	}
	// A lock whose session ends (for example a dropped connection) reports it.
	s.dropLocks()
	deadline := time.Now().Add(5 * time.Second)
	for again.Err() == nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !errors.Is(again.Err(), remote.ErrLockLost) {
		t.Fatalf("Err after the session ended = %v, want ErrLockLost", again.Err())
	}
	_ = again.Release()

	// Other failures are not reported as contention.
	_, err = c.AcquireLock(t.Context(), "/forbidden/site/.deploy.lock", 0)
	if err == nil || errors.Is(err, remote.ErrLockHeld) || !strings.Contains(err.Error(), "Permission denied") {
		t.Fatalf("AcquireLock in an unwritable directory = %v", err)
	}
	var nilLock *remote.Lock
	if err := nilLock.Release(); err != nil {
		t.Fatalf("nil Release: %v", err)
	}
}

func TestReadWriteFile(t *testing.T) {
	s := startServer(t)
	c := dial(t, s, remote.Options{})

	if _, err := c.ReadFile(t.Context(), "/opt/deployments/site/state.json"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ReadFile(missing) = %v, want fs.ErrNotExist", err)
	}
	// Larger than the 128 KiB single-argument limit that argv-embedded writes would hit.
	payload := []byte(strings.Repeat("KEY='va$lue \"quoted\"'\n", 20000))
	if err := c.WriteFile(t.Context(), "/opt/deployments/site/shared/.env", payload, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	got, err := c.ReadFile(t.Context(), "/opt/deployments/site/shared/.env")
	if err != nil || string(got) != string(payload) {
		t.Fatalf("ReadFile round trip: len=%d err=%v", len(got), err)
	}
}

func TestDialTCPAndClose(t *testing.T) {
	s := startServer(t)
	c := dial(t, s, remote.Options{})

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "healthy")
	}))
	defer backend.Close()
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) { return c.DialTCP(ctx, addr) },
	}}
	resp, err := client.Get(backend.URL)
	if err != nil {
		t.Fatalf("GET through tunnel: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "healthy" {
		t.Fatalf("body = %q", body)
	}

	_ = c.Close()
	if _, err := c.Run(t.Context(), "uname -m"); err == nil {
		t.Fatal("Run on closed client succeeded")
	}
	if _, err := c.DialTCP(t.Context(), "127.0.0.1:1"); err == nil {
		t.Fatal("DialTCP on closed client succeeded")
	}
}

// A server that accepts connections and never speaks must not hang the command.
func TestDial_SilentServer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	s := startServer(t)
	opts := remote.Options{
		Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "deploy",
		Auth: remote.KeyAuth{KeyFile: s.clientKey, AgentSocket: "/nonexistent"}, HostKeys: pinned(t, s),
		Timeout: 100 * time.Millisecond,
	}
	if _, err := remote.Dial(t.Context(), opts); err == nil || !strings.Contains(err.Error(), "no answer within 100ms") {
		t.Fatalf("Dial = %v, want a timeout", err)
	}

	opts.Timeout = time.Minute
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := remote.Dial(ctx, opts); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Dial with a cancelled context = %v", err)
	}
}

// The handshake timeout covers the server's silence, not the person who checks its key.
func TestDial_SlowHostKeyPrompt(t *testing.T) {
	s := startServer(t)
	keys, err := remote.KnownHosts(filepath.Join(t.TempDir(), "known_hosts"), func(_, _, _ string) (bool, error) {
		time.Sleep(400 * time.Millisecond)
		return true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	dial(t, s, remote.Options{HostKeys: keys, Timeout: 200 * time.Millisecond})
}

func TestQuote(t *testing.T) {
	if got := remote.Quote("it's"); got != `'it'\''s'` {
		t.Fatalf("Quote = %q", got)
	}
}

// An encrypted key that ssh-agent holds is used through the agent, without a passphrase.
func TestKeyAuth_EncryptedKeyFromAgent(t *testing.T) {
	s := startServer(t)
	raw, err := ssh.ParseRawPrivateKey(s.clientPEM)
	if err != nil {
		t.Fatal(err)
	}
	keyring := agent.NewKeyring()
	if err := keyring.Add(agent.AddedKey{PrivateKey: raw}); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "ag") // short: unix socket paths are limited to ~100 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "a.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _ = agent.ServeAgent(keyring, conn) }()
		}
	}()

	_, err = remote.Dial(t.Context(), remote.Options{
		Host: s.host, Port: s.portNum(), User: "deploy",
		Auth: remote.KeyAuth{KeyFile: s.encKey, AgentSocket: sock, PassphrasePrompt: func(string) ([]byte, error) {
			return nil, errors.New("asked for the passphrase of a key in the agent")
		}},
		HostKeys: pinned(t, s),
	})
	if err != nil {
		t.Fatalf("Dial with the encrypted key in the agent: %v", err)
	}
}

func pinLine(s *testServer) string {
	return fmt.Sprintf("[%s]:%s %s", s.host, s.port, ssh.MarshalAuthorizedKey(s.hostSigner.PublicKey()))
}

func TestJumpHost(t *testing.T) {
	jump, target := startServer(t), startServer(t)
	jump.trust(t, target) // the same key logs in to both, as with one deploy key
	both, err := remote.PinnedHostKeys([]byte(pinLine(jump) + pinLine(target)))
	if err != nil {
		t.Fatal(err)
	}
	c := dial(t, target, remote.Options{HostKeys: both, Jump: &remote.Jump{Host: jump.host, Port: jump.portNum()}})
	if out, err := c.Run(t.Context(), "uname -m"); err != nil || strings.TrimSpace(out) == "" {
		t.Fatalf("Run through the jump host = %q, %v", out, err)
	}
	if strings.Contains(jump.commands(), "uname") || !strings.Contains(target.commands(), "uname") {
		t.Fatalf("the command ran on the wrong host: jump %q, target %q", jump.commands(), target.commands())
	}
	if err := c.Reconnect(t.Context()); err != nil {
		t.Fatalf("Reconnect through the jump host: %v", err)
	}

	// The jump host's key is checked like the target's.
	_, err = remote.Dial(t.Context(), remote.Options{
		Host: target.host, Port: target.portNum(), User: "deploy",
		Auth:     remote.KeyAuth{KeyFile: target.clientKey, AgentSocket: "/nonexistent"},
		HostKeys: pinned(t, target),
		Jump:     &remote.Jump{Host: jump.host, Port: jump.portNum()},
	})
	if err == nil || !strings.Contains(err.Error(), "jump host") {
		t.Fatalf("Dial with an unpinned jump host = %v", err)
	}
}

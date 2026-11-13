package transport_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/geneowak/local-deploy/internal/transport"
)

type directTCPIPReq struct {
	DestHost string
	DestPort uint32
	OrigHost string
	OrigPort uint32
}

type execReq struct {
	Command string
}

type exitStatusMsg struct {
	Status uint32
}

type testSSHServer struct {
	t           *testing.T
	listener    net.Listener
	hostSigner  ssh.Signer
	clientKey   string
	encKey      string
	encPass     string
	host        string
	port        int
	unameArch   string
	nopasswd    bool
	sudoPass    string
	remoteDir   string
	loadedBytes []byte

	mu          sync.Mutex
	locks       map[string]bool
	failFirstUp atomic.Bool
}

func startTestSSHServer(t *testing.T, hostPriv ed25519.PrivateKey) *testSSHServer {
	t.Helper()

	if hostPriv == nil {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		hostPriv = priv
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}

	clientPub, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshClientPub, err := ssh.NewPublicKey(clientPub)
	if err != nil {
		t.Fatal(err)
	}

	keyDir := t.TempDir()
	plainBlock, err := ssh.MarshalPrivateKey(clientPriv, "")
	if err != nil {
		t.Fatal(err)
	}
	plainKeyPath := filepath.Join(keyDir, "id_ed25519")
	if err := os.WriteFile(plainKeyPath, pem.EncodeToMemory(plainBlock), 0o600); err != nil {
		t.Fatal(err)
	}

	passphrase := "key-passphrase-123"
	encBlock, err := ssh.MarshalPrivateKeyWithPassphrase(clientPriv, "", []byte(passphrase))
	if err != nil {
		t.Fatal(err)
	}
	encKeyPath := filepath.Join(keyDir, "id_ed25519_enc")
	if err := os.WriteFile(encKeyPath, pem.EncodeToMemory(encBlock), 0o600); err != nil {
		t.Fatal(err)
	}

	srv := &testSSHServer{
		t:          t,
		hostSigner: hostSigner,
		clientKey:  plainKeyPath,
		encKey:     encKeyPath,
		encPass:    passphrase,
		unameArch:  "aarch64",
		sudoPass:   "ubuntu-sudo-secret",
		remoteDir:  t.TempDir(),
		locks:      make(map[string]bool),
	}

	serverCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if conn.User() == "ubuntu" && bytes.Equal(key.Marshal(), sshClientPub.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("unauthorized public key")
		},
	}
	serverCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv.listener = ln
	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	srv.host = host
	srv.port = port

	go srv.acceptLoop(serverCfg)
	t.Cleanup(func() {
		_ = ln.Close()
	})
	return srv
}

func (s *testSSHServer) acceptLoop(cfg *ssh.ServerConfig) {
	for {
		rawConn, err := s.listener.Accept()
		if err != nil {
			return
		}
		go s.handleConn(rawConn, cfg)
	}
}

func (s *testSSHServer) handleConn(rawConn net.Conn, cfg *ssh.ServerConfig) {
	sshConn, chans, reqs, err := ssh.NewServerConn(rawConn, cfg)
	if err != nil {
		_ = rawConn.Close()
		return
	}
	defer sshConn.Close()
	go ssh.DiscardRequests(reqs)

	for newCh := range chans {
		switch newCh.ChannelType() {
		case "session":
			ch, requests, err := newCh.Accept()
			if err != nil {
				continue
			}
			go s.handleSession(ch, requests)
		case "direct-tcpip":
			var req directTCPIPReq
			if err := ssh.Unmarshal(newCh.ExtraData(), &req); err != nil {
				_ = newCh.Reject(ssh.Prohibited, "bad direct-tcpip payload")
				continue
			}
			targetAddr := net.JoinHostPort(req.DestHost, strconv.Itoa(int(req.DestPort)))
			targetConn, err := net.DialTimeout("tcp", targetAddr, 3*time.Second)
			if err != nil {
				_ = newCh.Reject(ssh.ConnectionFailed, err.Error())
				continue
			}
			ch, requests, err := newCh.Accept()
			if err != nil {
				_ = targetConn.Close()
				continue
			}
			go ssh.DiscardRequests(requests)
			go func() {
				defer ch.Close()
				defer targetConn.Close()
				done := make(chan struct{}, 2)
				go func() { _, _ = io.Copy(targetConn, ch); done <- struct{}{} }()
				go func() { _, _ = io.Copy(ch, targetConn); done <- struct{}{} }()
				<-done
			}()
		default:
			_ = newCh.Reject(ssh.UnknownChannelType, "unsupported channel")
		}
	}
}

func (s *testSSHServer) handleSession(ch ssh.Channel, requests <-chan *ssh.Request) {
	defer ch.Close()
	for req := range requests {
		if req.Type != "exec" {
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
			continue
		}
		var payload execReq
		if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
			_ = req.Reply(false, nil)
			return
		}
		if req.WantReply {
			_ = req.Reply(true, nil)
		}
		code := s.executeCommand(ch, payload.Command)
		_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(exitStatusMsg{Status: uint32(code)}))
		return
	}
}

func (s *testSSHServer) executeCommand(ch ssh.Channel, cmd string) int {
	switch {
	case cmd == "uname -m":
		_, _ = io.WriteString(ch, s.unameArch+"\n")
		return 0

	case cmd == "sudo -n true":
		if s.nopasswd {
			return 0
		}
		_, _ = io.WriteString(ch.Stderr(), "sudo: a password is required\n")
		return 1

	case strings.HasPrefix(cmd, "sudo -n -- "):
		if !s.nopasswd {
			return 1
		}
		_, _ = io.WriteString(ch, "NOPASSWD_OK:"+strings.TrimPrefix(cmd, "sudo -n -- ")+"\n")
		return 0

	case cmd == "sudo -S -k -p '' true":
		pwBytes, _ := io.ReadAll(ch)
		if strings.TrimSpace(string(pwBytes)) == s.sudoPass {
			return 0
		}
		_, _ = io.WriteString(ch.Stderr(), "Sorry, try again.\n")
		return 1

	case strings.HasPrefix(cmd, "sudo -S -p '' -- "):
		pwBytes, _ := io.ReadAll(ch)
		if strings.TrimSpace(string(pwBytes)) != s.sudoPass {
			_, _ = io.WriteString(ch.Stderr(), "sudo: incorrect password\n")
			return 1
		}
		_, _ = io.WriteString(ch, "SUDO_STDIN_OK:"+strings.TrimPrefix(cmd, "sudo -S -p '' -- ")+"\n")
		return 0

	case strings.Contains(cmd, "exec flock -n "):
		lockKey := cmd
		s.mu.Lock()
		if s.locks[lockKey] {
			s.mu.Unlock()
			_, _ = io.WriteString(ch.Stderr(), "flock: lock busy\n")
			return 1
		}
		s.locks[lockKey] = true
		s.mu.Unlock()

		_, _ = io.WriteString(ch, "ACQUIRED\n")
		_, _ = io.Copy(io.Discard, ch)

		s.mu.Lock()
		delete(s.locks, lockKey)
		s.mu.Unlock()
		return 0

	case cmd == "docker load":
		gzReader, err := gzip.NewReader(ch)
		if err != nil {
			_, _ = io.WriteString(ch.Stderr(), "invalid gzip stream: "+err.Error()+"\n")
			return 1
		}
		defer gzReader.Close()
		raw, err := io.ReadAll(gzReader)
		if err != nil {
			_, _ = io.WriteString(ch.Stderr(), "read gzip stream: "+err.Error()+"\n")
			return 1
		}
		s.mu.Lock()
		s.loadedBytes = raw
		s.mu.Unlock()
		_, _ = io.WriteString(ch, "Loaded image: test:latest\n")
		return 0

	case strings.HasPrefix(cmd, "mkdir -p "):
		return 0

	case strings.HasPrefix(cmd, "stat -c %s "):
		localPath := s.mapRemoteFile(cmd)
		info, err := os.Stat(localPath)
		if err != nil {
			_, _ = io.WriteString(ch, "0\n")
			return 0
		}
		_, _ = fmt.Fprintf(ch, "%d\n", info.Size())
		return 0

	case strings.HasPrefix(cmd, "cat > ") || strings.HasPrefix(cmd, "cat >> "):
		localPath := s.mapRemoteFile(cmd)
		flags := os.O_CREATE | os.O_WRONLY
		if strings.HasPrefix(cmd, "cat >> ") {
			flags |= os.O_APPEND
		} else {
			flags |= os.O_TRUNC
		}
		data, _ := io.ReadAll(ch)
		if s.failFirstUp.CompareAndSwap(true, false) {
			half := len(data) / 2
			_ = os.WriteFile(localPath, data[:half], 0o600)
			_, _ = io.WriteString(ch.Stderr(), "simulated mid-stream connection reset\n")
			return 1
		}
		f, err := os.OpenFile(localPath, flags, 0o600)
		if err != nil {
			return 1
		}
		_, _ = f.Write(data)
		_ = f.Close()
		return 0

	case strings.HasPrefix(cmd, "docker load -i "):
		localPath := s.mapRemoteFile(cmd)
		f, err := os.Open(localPath)
		if err != nil {
			return 1
		}
		defer f.Close()
		gz, err := gzip.NewReader(f)
		if err != nil {
			return 1
		}
		defer gz.Close()
		raw, err := io.ReadAll(gz)
		if err != nil {
			return 1
		}
		s.mu.Lock()
		s.loadedBytes = raw
		s.mu.Unlock()
		return 0

	case strings.HasPrefix(cmd, "rm -f "):
		localPath := s.mapRemoteFile(cmd)
		_ = os.Remove(localPath)
		return 0

	default:
		_, _ = io.WriteString(ch.Stderr(), "unknown command: "+cmd+"\n")
		return 127
	}
}

func (s *testSSHServer) mapRemoteFile(cmd string) string {
	start := strings.IndexByte(cmd, '\'')
	end := strings.LastIndexByte(cmd, '\'')
	name := "remote.tmp"
	if start != -1 && end > start {
		name = filepath.Base(cmd[start+1 : end])
	}
	return filepath.Join(s.remoteDir, name)
}

type memImageExporter struct {
	payload []byte
}

func (m memImageExporter) InspectSize(_ context.Context, _ string) (int64, error) {
	return int64(len(m.payload)), nil
}

func (m memImageExporter) Save(_ context.Context, _ string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(m.payload)), nil
}

func TestSSHClient_AuthKnownHostsTOFUAndMITMProtection(t *testing.T) {
	srv := startTestSSHServer(t, nil)
	knownHostsPath := filepath.Join(t.TempDir(), "known_hosts")

	promptCount := 0
	cb, err := transport.BuildHostKeyCallback(knownHostsPath, func(_, _, _ string) (bool, error) {
		promptCount++
		return true, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Connect using encrypted private key + passphrase prompt.
	passPromptCount := 0
	cli, err := transport.Dial(context.Background(), transport.ClientOptions{
		Host: srv.host,
		Port: srv.port,
		User: "ubuntu",
		AuthProvider: &transport.KeyAuthProvider{
			ExplicitKeyPath: srv.encKey,
			PassphrasePrompt: func(_ string) ([]byte, error) {
				passPromptCount++
				return []byte(srv.encPass), nil
			},
		},
		HostKeyCallback: cb,
	})
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	if promptCount != 1 || passPromptCount != 1 {
		t.Fatalf("expected 1 TOFU prompt and 1 passphrase prompt, got %d / %d", promptCount, passPromptCount)
	}

	arch, err := cli.DetectRemoteArch(context.Background())
	if err != nil || arch != "linux/arm64" {
		t.Fatalf("DetectRemoteArch = %q, err=%v", arch, err)
	}

	// Reconnect reuses persisted known_hosts without prompting TOFU again.
	if err := cli.Reconnect(context.Background()); err != nil {
		t.Fatalf("Reconnect failed: %v", err)
	}
	if promptCount != 1 {
		t.Fatalf("expected known_hosts hit without re-prompting TOFU, got %d prompts", promptCount)
	}
	_ = cli.Close()

	// Simulate MITM: write a different host key on the same port/host entry into known_hosts.
	_, otherHostPriv, _ := ed25519.GenerateKey(rand.Reader)
	otherSigner, _ := ssh.NewSignerFromKey(otherHostPriv)
	hostPort := fmt.Sprintf("[%s]:%d", srv.host, srv.port)
	mitmLine := fmt.Sprintf("%s %s\n", hostPort, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(otherSigner.PublicKey()))))
	if err := os.WriteFile(knownHostsPath, []byte(mitmLine), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err = transport.Dial(context.Background(), transport.ClientOptions{
		Host:            srv.host,
		Port:            srv.port,
		User:            "ubuntu",
		AuthProvider:    &transport.KeyAuthProvider{ExplicitKeyPath: srv.clientKey},
		HostKeyCallback: cb,
	})
	if err == nil || !strings.Contains(err.Error(), "REMOTE HOST IDENTIFICATION HAS CHANGED") {
		t.Fatalf("expected MITM host key change error, got: %v", err)
	}
}

func TestSSHClient_SudoLockAndTunnelHealthCheck(t *testing.T) {
	srv := startTestSSHServer(t, nil)

	sudoPrompts := 0
	cli, err := transport.Dial(context.Background(), transport.ClientOptions{
		Host:            srv.host,
		Port:            srv.port,
		User:            "ubuntu",
		AuthProvider:    &transport.KeyAuthProvider{ExplicitKeyPath: srv.clientKey},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		SudoPrompt: func() (string, error) {
			sudoPrompts++
			return srv.sudoPass, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	// 1. Sudo prompts once over stdin and caches across subsequent calls.
	out1, err := cli.RunSudo(context.Background(), "nginx -t")
	if err != nil || !strings.Contains(out1, "SUDO_STDIN_OK") {
		t.Fatalf("first RunSudo failed: out=%q err=%v", out1, err)
	}
	out2, err := cli.RunSudo(context.Background(), "systemctl reload nginx")
	if err != nil || !strings.Contains(out2, "SUDO_STDIN_OK") {
		t.Fatalf("second RunSudo failed: out=%q err=%v", out2, err)
	}
	if sudoPrompts != 1 {
		t.Fatalf("expected sudo password prompt once, got %d", sudoPrompts)
	}

	// 2. Remote flock contention and release.
	lock1, err := cli.AcquireLock(context.Background(), "/opt/deployments/find-mass-com/.deploy.lock")
	if err != nil {
		t.Fatalf("AcquireLock 1 failed: %v", err)
	}
	if _, err := cli.AcquireLock(context.Background(), "/opt/deployments/find-mass-com/.deploy.lock"); !errors.Is(err, transport.ErrLockContended) {
		t.Fatalf("expected ErrLockContended on concurrent lock, got: %v", err)
	}
	if err := lock1.Release(); err != nil {
		t.Fatalf("Release lock1 failed: %v", err)
	}
	lock2, err := cli.AcquireLock(context.Background(), "/opt/deployments/find-mass-com/.deploy.lock")
	if err != nil {
		t.Fatalf("AcquireLock after Release failed: %v", err)
	}
	_ = lock2.Release()

	// 3. Agentless HTTP health check dialed through SSH TCP tunnel (`direct-tcpip`).
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/up" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("healthy"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()

	tunnelHTTP := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
				return cli.DialTCP(ctx, addr)
			},
		},
	}
	resp, err := tunnelHTTP.Get(ts.URL + "/up")
	if err != nil {
		t.Fatalf("HTTP GET over SSH tunnel failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "healthy" {
		t.Fatalf("unexpected tunnel HTTP response: %d %q", resp.StatusCode, string(body))
	}
}

func TestStreamImageAndResumableTransferImageFile(t *testing.T) {
	srv := startTestSSHServer(t, nil)
	srv.nopasswd = true

	cli, err := transport.Dial(context.Background(), transport.ClientOptions{
		Host:            srv.host,
		Port:            srv.port,
		User:            "ubuntu",
		AuthProvider:    &transport.KeyAuthProvider{ExplicitKeyPath: srv.clientKey},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	// Verify NOPASSWD sudo branch as well.
	if out, err := cli.RunSudo(context.Background(), "id -u"); err != nil || !strings.Contains(out, "NOPASSWD_OK") {
		t.Fatalf("NOPASSWD sudo failed: out=%q err=%v", out, err)
	}

	payload := bytes.Repeat([]byte("DOCKER-LAYER-TAR-DATA-0123456789"), 2048) // 64 KiB
	exporter := memImageExporter{payload: payload}

	// 1. StreamImage (zero-disk streaming).
	var maxTransferred int64
	err = transport.StreamImage(context.Background(), exporter, cli, "find-mass-com-app:v1", func(cur, _ int64) {
		maxTransferred = cur
	})
	if err != nil {
		t.Fatalf("StreamImage failed: %v", err)
	}
	if maxTransferred != int64(len(payload)) || !bytes.Equal(srv.loadedBytes, payload) {
		t.Fatalf("StreamImage payload mismatch: progress=%d/%d equal=%v", maxTransferred, len(payload), bytes.Equal(srv.loadedBytes, payload))
	}

	// 2. TransferImageFile with simulated mid-stream drop on Attempt 1 and byte-offset resume on Attempt 2.
	srv.loadedBytes = nil
	srv.failFirstUp.Store(true)
	remoteTmp := "/opt/deployments/find-mass-com/.tmp-image.tar.gz"

	err = transport.TransferImageFile(context.Background(), exporter, cli, "find-mass-com-app:v2", remoteTmp, 3, nil)
	if err != nil {
		t.Fatalf("TransferImageFile resumable upload failed: %v", err)
	}
	if !bytes.Equal(srv.loadedBytes, payload) {
		t.Fatal("resumed TransferImageFile decompressed payload did not match original tar bytes")
	}
	if _, err := os.Stat(filepath.Join(srv.remoteDir, ".tmp-image.tar.gz")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("remote temporary .tmp-image.tar.gz was not cleaned up after load")
	}
}

func TestSudoErrorsOversizedResetAndClosedClient(t *testing.T) {
	srv := startTestSSHServer(t, nil)

	// Wrong sudo password fails cleanly.
	badCli, err := transport.Dial(context.Background(), transport.ClientOptions{
		Host:            srv.host,
		Port:            srv.port,
		User:            "ubuntu",
		AuthProvider:    &transport.KeyAuthProvider{ExplicitKeyPath: srv.clientKey},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		SudoPrompt:      func() (string, error) { return "wrong-password", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := badCli.RunSudo(context.Background(), "id"); err == nil || !strings.Contains(err.Error(), "sudo authentication failed") {
		t.Fatalf("expected sudo auth failure, got: %v", err)
	}

	// Oversized pre-existing remote file (> compressedSize) is reset automatically and uploaded cleanly.
	oversizedPath := filepath.Join(srv.remoteDir, "oversized.tar.gz")
	if err := os.WriteFile(oversizedPath, bytes.Repeat([]byte("Z"), 65536), 0o600); err != nil {
		t.Fatal(err)
	}
	smallPayload := []byte("small-tar-payload")
	if err := transport.TransferImageFile(
		context.Background(),
		memImageExporter{payload: smallPayload},
		badCli,
		"app:small",
		"/opt/deployments/app/oversized.tar.gz",
		2,
		nil,
	); err != nil {
		t.Fatalf("oversized archive recovery failed: %v", err)
	}
	if !bytes.Equal(srv.loadedBytes, smallPayload) {
		t.Fatal("oversized archive recovery payload mismatch")
	}

	// Closed client rejects Run and DialTCP cleanly.
	_ = badCli.Close()
	if _, err := badCli.Run(context.Background(), "uname -m"); err == nil {
		t.Fatal("expected error calling Run on closed client")
	}
	if _, err := badCli.DialTCP(context.Background(), "127.0.0.1:8080"); err == nil {
		t.Fatal("expected error calling DialTCP on closed client")
	}
	if got := transport.ShellQuote("it's deploy"); got != `'it'\''s deploy'` {
		t.Fatalf("ShellQuote = %q", got)
	}
}

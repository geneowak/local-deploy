package remote_test

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// testServer is an in-process SSH server that understands the handful of command shapes
// the remote package sends. Remote paths are mapped to files in a temporary directory by
// base name, which is enough for these tests.
type testServer struct {
	host, port string
	hostSigner ssh.Signer
	clientPEM  []byte // unencrypted client key
	clientKey  string // path to clientPEM
	encKey     string // path to the passphrase-protected client key
	encPass    string
	nopasswd   bool
	sudoPass   string
	helper     string // protocol the installed helper prints; "" means none installed
	dir        string

	mu      sync.Mutex
	locks   map[string]ssh.Channel
	cmds    []string        // every command line received
	trusted []ssh.PublicKey // client keys accepted besides the server's own
}

// trust makes s accept other's client key too.
func (s *testServer) trust(t *testing.T, other *testServer) {
	t.Helper()
	signer, err := ssh.ParsePrivateKey(other.clientPEM)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.trusted = append(s.trusted, signer.PublicKey())
}

// commands returns every command line the server received.
func (s *testServer) commands() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.cmds, "\n")
}

func startServer(t *testing.T) *testServer {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	clientPub, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authorized, err := ssh.NewPublicKey(clientPub)
	if err != nil {
		t.Fatal(err)
	}

	keyDir := t.TempDir()
	plain, err := ssh.MarshalPrivateKey(clientPriv, "")
	if err != nil {
		t.Fatal(err)
	}
	s := &testServer{
		hostSigner: hostSigner,
		clientPEM:  pem.EncodeToMemory(plain),
		clientKey:  filepath.Join(keyDir, "id_ed25519"),
		encKey:     filepath.Join(keyDir, "id_ed25519_enc"),
		encPass:    "key-passphrase-123",
		sudoPass:   "sudo-secret",
		dir:        t.TempDir(),
		locks:      map[string]ssh.Channel{},
	}
	if err := os.WriteFile(s.clientKey, s.clientPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	enc, err := ssh.MarshalPrivateKeyWithPassphrase(clientPriv, "", []byte(s.encPass))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.encKey, pem.EncodeToMemory(enc), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if conn.User() != "deploy" {
				return nil, errors.New("unauthorized")
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			for _, k := range append([]ssh.PublicKey{authorized}, s.trusted...) {
				if bytes.Equal(key.Marshal(), k.Marshal()) {
					return &ssh.Permissions{}, nil
				}
			}
			return nil, errors.New("unauthorized")
		},
	}
	cfg.AddHostKey(hostSigner)
	// A second host key, which clients prefer over Ed25519. Tests pin only hostSigner, as
	// OpenSSH records only the negotiated key, so they check that the client asks for the
	// pinned key's algorithm rather than failing on the key it prefers.
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecSigner, err := ssh.NewSignerFromKey(ecKey)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AddHostKey(ecSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	s.host, s.port, _ = net.SplitHostPort(ln.Addr().String())
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(conn, cfg)
		}
	}()
	return s
}

func (s *testServer) portNum() int {
	p, _ := strconv.Atoi(s.port)
	return p
}

func (s *testServer) serve(raw net.Conn, cfg *ssh.ServerConfig) {
	conn, chans, reqs, err := ssh.NewServerConn(raw, cfg)
	if err != nil {
		_ = raw.Close()
		return
	}
	defer conn.Close()
	go ssh.DiscardRequests(reqs)

	for newCh := range chans {
		switch newCh.ChannelType() {
		case "session":
			ch, requests, err := newCh.Accept()
			if err == nil {
				go s.session(ch, requests)
			}
		case "direct-tcpip":
			var req struct {
				DestHost string
				DestPort uint32
				OrigHost string
				OrigPort uint32
			}
			if err := ssh.Unmarshal(newCh.ExtraData(), &req); err != nil {
				_ = newCh.Reject(ssh.Prohibited, "bad payload")
				continue
			}
			target, err := net.DialTimeout("tcp", net.JoinHostPort(req.DestHost, strconv.Itoa(int(req.DestPort))), 3*time.Second)
			if err != nil {
				_ = newCh.Reject(ssh.ConnectionFailed, err.Error())
				continue
			}
			ch, requests, err := newCh.Accept()
			if err != nil {
				_ = target.Close()
				continue
			}
			go ssh.DiscardRequests(requests)
			go func() {
				defer ch.Close()
				defer target.Close()
				done := make(chan struct{}, 2)
				go func() { _, _ = io.Copy(target, ch); done <- struct{}{} }()
				go func() { _, _ = io.Copy(ch, target); done <- struct{}{} }()
				<-done
			}()
		default:
			_ = newCh.Reject(ssh.UnknownChannelType, "unsupported")
		}
	}
}

func (s *testServer) session(ch ssh.Channel, requests <-chan *ssh.Request) {
	defer ch.Close()
	for req := range requests {
		if req.Type != "exec" {
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
			continue
		}
		var payload struct{ Command string }
		if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
			_ = req.Reply(false, nil)
			return
		}
		if req.WantReply {
			_ = req.Reply(true, nil)
		}
		code := s.exec(ch, payload.Command)
		_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(code)}))
		return
	}
}

// readLine reads one line byte by byte, as sudo -S reads the password, leaving the rest
// of stdin for the command.
func readLine(r io.Reader) string {
	var line []byte
	b := make([]byte, 1)
	for {
		if n, err := r.Read(b); n == 0 || err != nil || b[0] == '\n' {
			return string(line)
		}
		line = append(line, b[0])
	}
}

func (s *testServer) exec(ch ssh.Channel, cmd string) int {
	s.mu.Lock()
	s.cmds = append(s.cmds, cmd)
	s.mu.Unlock()
	const helperPath = "sudo -n /usr/local/libexec/local-deploy/helper "
	cmd = strings.TrimPrefix(cmd, "[ -x /usr/local/libexec/local-deploy/helper ] && ")
	switch {
	case cmd == "uname -m":
		_, _ = io.WriteString(ch, "aarch64\n")
		return 0
	case cmd == "sudo -n true":
		if s.nopasswd {
			return 0
		}
		_, _ = io.WriteString(ch.Stderr(), "sudo: a password is required\n")
		return 1
	case strings.HasPrefix(cmd, helperPath):
		if s.helper == "" {
			_, _ = io.WriteString(ch.Stderr(), "sudo: a password is required\n")
			return 1
		}
		args := strings.TrimPrefix(cmd, helperPath)
		if args == "'version'" {
			_, _ = io.WriteString(ch, s.helper+"\n")
			return 0
		}
		stdin, _ := io.ReadAll(ch)
		_, _ = io.WriteString(ch, "HELPER:"+args+"\nSTDIN:"+string(stdin))
		return 0
	case strings.HasPrefix(cmd, "sudo -n -- "):
		if !s.nopasswd {
			_, _ = io.WriteString(ch.Stderr(), "sudo: a password is required\n")
			return 1
		}
		stdin, _ := io.ReadAll(ch)
		_, _ = io.WriteString(ch, "NOPASSWD:"+strings.TrimPrefix(cmd, "sudo -n -- ")+"\nSTDIN:"+string(stdin))
		return 0
	case strings.HasPrefix(cmd, "sudo -S -k -p '' "):
		if readLine(ch) != s.sudoPass {
			_, _ = io.WriteString(ch.Stderr(), "sudo: incorrect password\n")
			return 1
		}
		stdin, _ := io.ReadAll(ch)
		_, _ = io.WriteString(ch, "SUDO:"+strings.TrimPrefix(cmd, "sudo -S -k -p '' -- ")+"\nSTDIN:"+string(stdin))
		return 0
	case strings.Contains(cmd, "exec flock "):
		if strings.Contains(cmd, "/forbidden/") {
			_, _ = io.WriteString(ch.Stderr(), "mkdir: cannot create directory '/forbidden': Permission denied\n")
			return 1
		}
		key := lastQuoted(strings.Split(cmd, " bash -c ")[0]) // the lock file
		s.mu.Lock()
		if s.locks[key] != nil {
			s.mu.Unlock()
			return 75 // flock -E 75: held by someone else
		}
		s.locks[key] = ch
		s.mu.Unlock()
		_, _ = io.WriteString(ch, "ACQUIRED\n")
		_, _ = io.Copy(io.Discard, ch)
		s.mu.Lock()
		delete(s.locks, key)
		s.mu.Unlock()
		return 0
	case strings.HasPrefix(cmd, "if [ -f "): // ReadFile
		data, err := os.ReadFile(s.local(firstQuoted(cmd)))
		if err != nil {
			return 44
		}
		_, _ = ch.Write(data)
		return 0
	case strings.Contains(cmd, "mktemp"): // WriteFile
		data, _ := io.ReadAll(ch)
		if err := os.WriteFile(s.local(lastQuoted(cmd)), data, 0o600); err != nil {
			return 1
		}
		return 0
	default:
		_, _ = io.WriteString(ch.Stderr(), "unknown command: "+cmd+"\n")
		return 127
	}
}

// dropLocks ends every lock session, as a dropped connection would.
func (s *testServer) dropLocks() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, ch := range s.locks {
		_ = ch.Close()
		delete(s.locks, key)
	}
}

func (s *testServer) local(remotePath string) string {
	return filepath.Join(s.dir, filepath.Base(remotePath))
}

func firstQuoted(cmd string) string {
	start := strings.IndexByte(cmd, '\'')
	end := strings.IndexByte(cmd[start+1:], '\'')
	return cmd[start+1 : start+1+end]
}

func lastQuoted(cmd string) string {
	end := strings.LastIndexByte(cmd, '\'')
	start := strings.LastIndexByte(cmd[:end], '\'')
	return cmd[start+1 : end]
}

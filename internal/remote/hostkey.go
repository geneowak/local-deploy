package remote

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// HostKeys verifies the server's host key against known_hosts data. Create it with
// KnownHosts or PinnedHostKeys.
type HostKeys struct {
	// load returns the current checker; for a known_hosts file it rereads the file, so keys
	// trusted earlier in this run are seen.
	load func() (ssh.HostKeyCallback, error)
	// unknown handles a host that has no key at all in the data: trust it or reject it.
	unknown func(hostname string, remote net.Addr, key ssh.PublicKey) error
}

// KnownHosts verifies host keys with an OpenSSH known_hosts file (default
// ~/.ssh/known_hosts). A changed key is always rejected. An unknown host is accepted only if
// trust returns true, and its key is then appended to the file; a nil trust rejects unknown hosts.
func KnownHosts(path string, trust func(host, keyType, fingerprint string) (bool, error)) (*HostKeys, error) {
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("locate known_hosts: %w", err)
		}
		path = filepath.Join(home, ".ssh", "known_hosts")
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, fmt.Errorf("create known_hosts directory: %w", err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			return nil, fmt.Errorf("create known_hosts: %w", err)
		}
	}

	load := func() (ssh.HostKeyCallback, error) {
		check, err := knownhosts.New(path)
		if err != nil {
			return nil, fmt.Errorf("load known_hosts %s: %w", path, err)
		}
		return check, nil
	}
	unknown := func(hostname string, _ net.Addr, key ssh.PublicKey) error {
		if trust == nil {
			return fmt.Errorf("unknown ssh host key for %s (%s)", hostname, ssh.FingerprintSHA256(key))
		}
		ok, err := trust(hostname, key.Type(), ssh.FingerprintSHA256(key))
		if err != nil {
			return fmt.Errorf("confirm ssh host key: %w", err)
		}
		if !ok {
			return fmt.Errorf("ssh host key for %s was not trusted", hostname)
		}
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
		if err != nil {
			return fmt.Errorf("open known_hosts: %w", err)
		}
		defer f.Close()
		line := knownhosts.Line([]string{knownhosts.Normalize(hostname)}, key) + "\n"
		if _, err := f.WriteString(line); err != nil {
			return fmt.Errorf("append to known_hosts: %w", err)
		}
		return nil
	}
	return &HostKeys{load: load, unknown: unknown}, nil
}

// PinnedHostKeys accepts only the keys listed in knownHostsData, which uses the OpenSSH
// known_hosts format (for example a CI secret). Unknown hosts are rejected.
func PinnedHostKeys(knownHostsData []byte) (*HostKeys, error) {
	dir, err := os.MkdirTemp("", "local-deploy-known-hosts-")
	if err != nil {
		return nil, fmt.Errorf("prepare pinned host keys: %w", err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "known_hosts")
	if err := os.WriteFile(path, knownHostsData, 0o600); err != nil {
		return nil, fmt.Errorf("prepare pinned host keys: %w", err)
	}
	// knownhosts.New parses the file eagerly, so the temporary copy can be removed right away.
	check, err := knownhosts.New(path)
	if err != nil {
		return nil, fmt.Errorf("parse DEPLOY_SSH_KNOWN_HOSTS: %w", err)
	}
	return &HostKeys{
		load: func() (ssh.HostKeyCallback, error) { return check, nil },
		unknown: func(hostname string, _ net.Addr, key ssh.PublicKey) error {
			return fmt.Errorf("ssh host %s is not in DEPLOY_SSH_KNOWN_HOSTS (%s)", hostname, ssh.FingerprintSHA256(key))
		},
	}, nil
}

// callback returns the ssh.HostKeyCallback for one connection.
func (h *HostKeys) callback() ssh.HostKeyCallback {
	var mu sync.Mutex
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		mu.Lock()
		defer mu.Unlock()
		check, err := h.load()
		if err != nil {
			return err
		}
		err = check(hostname, remote, key)
		keyErr, ok := errors.AsType[*knownhosts.KeyError](err)
		if !ok {
			return err
		}
		if len(keyErr.Want) > 0 {
			return fmt.Errorf("ssh host key for %s has changed (now %s): refusing to connect because this may be a man-in-the-middle attack",
				hostname, ssh.FingerprintSHA256(key))
		}
		return h.unknown(hostname, remote, key)
	}
}

// algorithms returns the host-key algorithms to offer when connecting to hostport: those
// of the keys already known for it, or nil (the library default) for an unknown host.
//
// Without this, the client may negotiate a key type the server has but known_hosts does
// not record (OpenSSH stores only the type it negotiated), and a valid server would look
// like a changed key (H-06, golang/go#29286).
func (h *HostKeys) algorithms(hostport string, remote net.Addr) []string {
	check, err := h.load()
	if err != nil {
		return nil
	}
	// A key that matches nothing makes knownhosts list every key it knows for the host.
	keyErr, ok := errors.AsType[*knownhosts.KeyError](check(hostport, remote, probeKey{}))
	if !ok {
		return nil
	}
	var algos []string
	for _, k := range keyErr.Want {
		for _, a := range keyAlgorithms(k.Key.Type()) {
			if !slices.Contains(algos, a) {
				algos = append(algos, a)
			}
		}
	}
	return algos
}

// keyAlgorithms maps a key type to the signature algorithms that can verify it.
func keyAlgorithms(keyType string) []string {
	if keyType == ssh.KeyAlgoRSA {
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}
	}
	return []string{keyType}
}

// probeKey is a public key that matches no known_hosts entry.
type probeKey struct{}

func (probeKey) Type() string                                 { return "local-deploy-probe" }
func (probeKey) Marshal() []byte                              { return []byte("local-deploy-probe") }
func (probeKey) Verify(data []byte, sig *ssh.Signature) error { return errors.New("probe key") }

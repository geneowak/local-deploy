package remote

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// KnownHosts returns a host-key callback backed by an OpenSSH known_hosts file
// (default ~/.ssh/known_hosts). A changed key is always rejected. An unknown host is
// accepted only if trust returns true, in which case its key is appended to the file;
// a nil trust rejects unknown hosts.
func KnownHosts(path string, trust func(host, keyType, fingerprint string) (bool, error)) (ssh.HostKeyCallback, error) {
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

	var mu sync.Mutex
	return func(hostname string, remoteAddr net.Addr, key ssh.PublicKey) error {
		mu.Lock()
		defer mu.Unlock()

		check, err := knownhosts.New(path)
		if err != nil {
			return fmt.Errorf("load known_hosts %s: %w", path, err)
		}
		err = check(hostname, remoteAddr, key)
		var keyErr *knownhosts.KeyError
		if err == nil || !errors.As(err, &keyErr) {
			return err
		}
		if len(keyErr.Want) > 0 {
			return hostKeyChangedError(hostname, key)
		}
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
	}, nil
}

// PinnedHostKeys returns a host-key callback that accepts only keys listed in knownHostsData,
// which uses the OpenSSH known_hosts format (for example a CI secret). Unknown hosts are rejected.
func PinnedHostKeys(knownHostsData []byte) (ssh.HostKeyCallback, error) {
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
	return func(hostname string, remoteAddr net.Addr, key ssh.PublicKey) error {
		err := check(hostname, remoteAddr, key)
		var keyErr *knownhosts.KeyError
		if err == nil || !errors.As(err, &keyErr) {
			return err
		}
		if len(keyErr.Want) > 0 {
			return hostKeyChangedError(hostname, key)
		}
		return fmt.Errorf("ssh host %s is not in DEPLOY_SSH_KNOWN_HOSTS (%s)", hostname, ssh.FingerprintSHA256(key))
	}, nil
}

func hostKeyChangedError(hostname string, key ssh.PublicKey) error {
	return fmt.Errorf("ssh host key for %s has changed (now %s): refusing to connect because this may be a man-in-the-middle attack",
		hostname, ssh.FingerprintSHA256(key))
}

package remote

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// KeyAuth selects SSH public-key credentials. The first configured source wins:
//
//  1. Key: private key content (PEM), for example from a CI secret;
//  2. KeyFile: a private key file;
//  3. the ssh-agent at AgentSocket (default $SSH_AUTH_SOCK);
//  4. DefaultKeyFiles (default ~/.ssh/id_ed25519 and ~/.ssh/id_rsa).
//
// Encrypted keys are decrypted with Passphrase, or PassphrasePrompt when Passphrase is empty.
// Without a Passphrase, an encrypted Key or KeyFile that the agent holds is used through the
// agent instead, so no passphrase is asked for.
type KeyAuth struct {
	Key              []byte
	KeyFile          string
	Passphrase       []byte
	PassphrasePrompt func(keyName string) ([]byte, error)
	AgentSocket      string
	DefaultKeyFiles  []string
}

// methods returns the SSH auth methods and, when an agent is used, its connection,
// which the caller must close once the SSH connection is no longer needed.
func (a KeyAuth) methods() ([]ssh.AuthMethod, io.Closer, error) {
	switch {
	case len(a.Key) > 0:
		return a.single(a.Key, "DEPLOY_SSH_KEY")
	case a.KeyFile != "":
		pemBytes, err := os.ReadFile(a.KeyFile)
		if err != nil {
			return nil, nil, fmt.Errorf("read ssh key: %w", err)
		}
		return a.single(pemBytes, a.KeyFile)
	}

	if signers, conn := a.agentSigners(); len(signers) > 0 {
		return []ssh.AuthMethod{ssh.PublicKeys(signers...)}, conn, nil
	}

	files := a.DefaultKeyFiles
	if len(files) == 0 {
		if home, err := os.UserHomeDir(); err == nil {
			files = []string{filepath.Join(home, ".ssh", "id_ed25519"), filepath.Join(home, ".ssh", "id_rsa")}
		}
	}
	var signers []ssh.Signer
	for _, f := range files {
		if _, err := os.Stat(f); err != nil {
			continue
		}
		signer, err := a.parseFile(f)
		if err != nil {
			return nil, nil, err
		}
		signers = append(signers, signer)
	}
	if len(signers) == 0 {
		return nil, nil, errors.New("no ssh key found: set DEPLOY_SSH_KEY_FILE, DEPLOY_SSH_KEY, or start ssh-agent")
	}
	return []ssh.AuthMethod{ssh.PublicKeys(signers...)}, nil, nil
}

// single returns the auth method for one configured key.
func (a KeyAuth) single(pemBytes []byte, name string) ([]ssh.AuthMethod, io.Closer, error) {
	_, err := ssh.ParsePrivateKey(pemBytes)
	if missing, ok := errors.AsType[*ssh.PassphraseMissingError](err); ok && missing.PublicKey != nil && len(a.Passphrase) == 0 {
		if signer, conn := a.agentSigner(missing.PublicKey); signer != nil {
			return []ssh.AuthMethod{ssh.PublicKeys(signer)}, conn, nil
		}
	}
	signer, err := a.parse(pemBytes, name)
	if err != nil {
		return nil, nil, err
	}
	return []ssh.AuthMethod{ssh.PublicKeys(signer)}, nil, nil
}

// agentSigner returns the agent's signer for pub and the agent connection, or nil.
func (a KeyAuth) agentSigner(pub ssh.PublicKey) (ssh.Signer, io.Closer) {
	signers, conn := a.agentSigners()
	for _, s := range signers {
		if bytes.Equal(s.PublicKey().Marshal(), pub.Marshal()) {
			return s, conn
		}
	}
	if conn != nil {
		_ = conn.Close()
	}
	return nil, nil
}

func (a KeyAuth) agentSigners() ([]ssh.Signer, io.Closer) {
	sock := a.AgentSocket
	if sock == "" {
		sock = os.Getenv("SSH_AUTH_SOCK")
	}
	if sock == "" {
		return nil, nil
	}
	conn, err := net.DialTimeout("unix", sock, 2*time.Second)
	if err != nil {
		return nil, nil
	}
	signers, err := agent.NewClient(conn).Signers()
	if err != nil || len(signers) == 0 {
		_ = conn.Close()
		return nil, nil
	}
	return signers, conn
}

func (a KeyAuth) parseFile(path string) (ssh.Signer, error) {
	pemBytes, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read ssh key: %w", err)
	}
	return a.parse(pemBytes, path)
}

func (a KeyAuth) parse(pemBytes []byte, name string) (ssh.Signer, error) {
	signer, err := ssh.ParsePrivateKey(pemBytes)
	if err == nil {
		return signer, nil
	}
	if _, ok := errors.AsType[*ssh.PassphraseMissingError](err); !ok {
		return nil, fmt.Errorf("parse ssh key %s: %w", name, err)
	}

	passphrase := a.Passphrase
	if len(passphrase) == 0 {
		if a.PassphrasePrompt == nil {
			return nil, fmt.Errorf("ssh key %s is encrypted: set DEPLOY_SSH_KEY_PASSPHRASE or run interactively", name)
		}
		if passphrase, err = a.PassphrasePrompt(name); err != nil {
			return nil, fmt.Errorf("read passphrase for %s: %w", name, err)
		}
		defer clear(passphrase)
	}
	signer, err = ssh.ParsePrivateKeyWithPassphrase(pemBytes, passphrase)
	if err != nil {
		return nil, fmt.Errorf("decrypt ssh key %s: %w", name, err)
	}
	return signer, nil
}

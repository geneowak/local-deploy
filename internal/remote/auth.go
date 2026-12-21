package remote

import (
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
		signer, err := a.parse(a.Key, "DEPLOY_SSH_KEY")
		if err != nil {
			return nil, nil, err
		}
		return []ssh.AuthMethod{ssh.PublicKeys(signer)}, nil, nil
	case a.KeyFile != "":
		signer, err := a.parseFile(a.KeyFile)
		if err != nil {
			return nil, nil, err
		}
		return []ssh.AuthMethod{ssh.PublicKeys(signer)}, nil, nil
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
	var missing *ssh.PassphraseMissingError
	if !errors.As(err, &missing) {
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

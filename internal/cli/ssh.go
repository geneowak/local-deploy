package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/deploy"
	"github.com/geneowak/local-deploy/internal/remote"
	"github.com/geneowak/local-deploy/internal/ui"
)

// sshConn adapts *remote.Client to deploy.Host.
type sshConn struct{ *remote.Client }

func (c sshConn) Lock(ctx context.Context, name string, wait time.Duration) (deploy.Lock, error) {
	l, err := c.AcquireLock(ctx, name, wait)
	if errors.Is(err, remote.ErrLockHeld) {
		return nil, ui.WithHint(err, "wait for it to finish, or pass --lock-timeout 10m to wait for it")
	}
	if err != nil {
		return nil, err
	}
	return l, nil
}

func (c sshConn) Privileged(ctx context.Context, action string, args []string, stdin []byte) (string, error) {
	out, err := c.Client.Privileged(ctx, action, args, stdin)
	return out, helperHint(err)
}

func (c sshConn) PrivilegeMode(ctx context.Context) (string, error) {
	mode, err := c.Client.PrivilegeMode(ctx)
	return mode, helperHint(err)
}

func helperHint(err error) error {
	if errors.Is(err, remote.ErrHelperUnavailable) {
		return ui.WithHint(err, "run `local-deploy init` to install or upgrade the helper, or set DEPLOY_PRIVILEGE=sudo")
	}
	return err
}

// dialSSH connects with the credentials in cfg (key content, key file, ssh-agent or the
// default key files, in that order) and asks p for anything missing.
func dialSSH(ctx context.Context, cfg *config.Config, p *ui.Prompter) (Conn, error) {
	hostKeys, err := hostKeyCallback(cfg, p)
	if err != nil {
		return nil, err
	}
	var jump *remote.Jump
	if j := cfg.Jump; j != nil {
		jump = &remote.Jump{Host: j.Host, Port: j.Port, User: j.User}
	}
	c, err := remote.Dial(ctx, remote.Options{
		Host: cmp.Or(cfg.HostName, cfg.Host),
		Port: cfg.Port,
		User: cfg.User,
		Jump: jump,
		Auth: remote.KeyAuth{
			Key:        []byte(cfg.SSHKey),
			KeyFile:    cfg.SSHKeyFile,
			Passphrase: []byte(cfg.SSHKeyPassphrase),
			PassphrasePrompt: func(name string) ([]byte, error) {
				s, err := p.Secret(fmt.Sprintf("Passphrase for %s: ", name))
				return []byte(s), err
			},
		},
		HostKeys:     hostKeys,
		SudoPassword: sudoPassword(cfg, p),
		Privilege:    cfg.Privilege,
	})
	if err != nil {
		return nil, err
	}
	return sshConn{c}, nil
}

// hostKeyCallback trusts only DEPLOY_SSH_KNOWN_HOSTS when it is set. Otherwise it uses
// ~/.ssh/known_hosts and asks before trusting a host seen for the first time.
func hostKeyCallback(cfg *config.Config, p *ui.Prompter) (*remote.HostKeys, error) {
	if cfg.KnownHosts != nil {
		return remote.PinnedHostKeys(cfg.KnownHosts)
	}
	return remote.KnownHosts("", func(host, keyType, fingerprint string) (bool, error) {
		ok, err := p.Confirm(fmt.Sprintf("%s is not in ~/.ssh/known_hosts. Its %s key fingerprint is %s.\nTrust it and remember it?",
			host, keyType, fingerprint))
		if err != nil {
			return false, ui.WithHint(err, "pin the host key with DEPLOY_SSH_KNOWN_HOSTS, or connect once with ssh")
		}
		return ok, nil
	})
}

// sudoPassword returns DEPLOY_SUDO_PASSWORD, a prompt for it, or nil when neither is
// available (passwordless sudo).
func sudoPassword(cfg *config.Config, p *ui.Prompter) func() (string, error) {
	if cfg.SudoPassword != "" {
		return func() (string, error) { return string(cfg.SudoPassword), nil }
	}
	if !p.Interactive() {
		return nil
	}
	return func() (string, error) {
		return p.Secret(fmt.Sprintf("[sudo] password for %s@%s: ", cfg.User, cfg.Host))
	}
}

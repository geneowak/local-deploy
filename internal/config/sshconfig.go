package config

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"strconv"
	"strings"

	"github.com/kevinburke/ssh_config"
)

// applySSHConfig fills in what the env file leaves to the ~/.ssh/config entry for
// DEPLOY_HOST (Q-09): HostName, Port, IdentityFile and one ProxyJump hop. DEPLOY_* values
// win. DEPLOY_USER is required, so the file's User only applies to the jump host. file ""
// skips the file. An unreadable file gives a warning and is skipped.
func applySSHConfig(cfg *Config, file string) (warning string, err error) {
	if file == "" {
		return "", nil
	}
	raw, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return fmt.Sprintf("ignoring %s: %v", file, err), nil
	}
	sc, err := ssh_config.DecodeBytes(raw)
	if err != nil {
		return fmt.Sprintf("ignoring %s, which local-deploy cannot read (%v); set DEPLOY_HOST, DEPLOY_PORT and DEPLOY_SSH_KEY_FILE instead", file, err), nil
	}
	get := func(host, key string) string {
		v, _ := sc.Get(host, key)
		return strings.TrimSpace(v)
	}

	if v := get(cfg.Host, "ProxyCommand"); v != "" && !strings.EqualFold(v, "none") {
		return "", fmt.Errorf("%s sets ProxyCommand for %s, which local-deploy does not support; use ProxyJump", file, cfg.Host)
	}
	if v := get(cfg.Host, "HostName"); v != "" {
		cfg.HostName = expandTokens(v, cfg.Host, cfg.User)
	}
	if !cfg.portSet {
		port, err := sshPort(get(cfg.Host, "Port"))
		if err != nil {
			return "", fmt.Errorf("%s: %s: %w", file, cfg.Host, err)
		}
		if port != 0 {
			cfg.Port = port
		}
	}
	if cfg.SSHKey == "" && cfg.SSHKeyFile == "" {
		ids, _ := sc.GetAll(cfg.Host, "IdentityFile")
		for _, id := range ids {
			path, err := ExpandHome(expandTokens(id, cfg.Host, cfg.User))
			if err != nil {
				return "", err
			}
			if _, err := os.Stat(path); err == nil {
				cfg.SSHKeyFile = path
				break
			}
		}
	}

	jump := get(cfg.Host, "ProxyJump")
	if jump == "" || strings.EqualFold(jump, "none") {
		return "", nil
	}
	if strings.Contains(jump, ",") {
		return "", fmt.Errorf("%s: ProxyJump %s for %s has several hops; local-deploy supports one", file, jump, cfg.Host)
	}
	j, err := parseJump(jump)
	if err != nil {
		return "", fmt.Errorf("%s: ProxyJump for %s: %w", file, cfg.Host, err)
	}
	// The jump host may be an alias too, but not one that jumps again.
	if v := get(j.Host, "ProxyJump"); v != "" && !strings.EqualFold(v, "none") {
		return "", fmt.Errorf("%s: the jump host %s has a ProxyJump of its own; local-deploy supports one hop", file, j.Host)
	}
	alias := j.Host
	if v := get(alias, "HostName"); v != "" {
		j.Host = expandTokens(v, alias, j.User)
	}
	if j.Port == 0 {
		if j.Port, err = sshPort(get(alias, "Port")); err != nil {
			return "", fmt.Errorf("%s: %s: %w", file, alias, err)
		}
	}
	if j.User == "" {
		j.User = get(alias, "User")
	}
	cfg.Jump = &j
	return "", nil
}

// parseJump parses a ProxyJump hop: [ssh://][user@]host[:port].
func parseJump(s string) (JumpHost, error) {
	var j JumpHost
	s = strings.TrimPrefix(s, "ssh://")
	if user, host, ok := strings.Cut(s, "@"); ok {
		j.User, s = user, host
	}
	j.Host = s
	if host, port, err := net.SplitHostPort(s); err == nil {
		j.Host = host
		if j.Port, err = sshPort(port); err != nil {
			return j, err
		}
	}
	if j.Host == "" {
		return j, fmt.Errorf("%q has no host", s)
	}
	return j, nil
}

func sshPort(s string) (int, error) {
	if s == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 {
		return 0, fmt.Errorf("port %q is not a port number", s)
	}
	return n, nil
}

// expandTokens expands the ssh_config tokens that make sense here: %d (the home
// directory), %h (the host alias), %r (the remote user) and %%.
func expandTokens(s, host, user string) string {
	home, _ := os.UserHomeDir()
	return strings.NewReplacer("%%", "%", "%d", home, "%h", host, "%r", user).Replace(s)
}

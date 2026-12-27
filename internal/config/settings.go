package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// setting describes one DEPLOY_* key. The settings table is the single source of truth for
// parsing, defaults, unknown-key errors and the README reference (see TestReadmeSettingsTable).
type setting struct {
	Key     string
	Default string // raw value used when the key is unset; "" means no default
	// DefaultDoc describes a computed default in the README, e.g. "driver"; it wins over Default.
	DefaultDoc string
	Doc        string
	Required   bool
	Env        bool // may come from the process environment instead of the file (credentials)
	Secret     bool // value is never printed; the file should be private (chmod 600)
	set        func(c *Config, v string) error
}

// renamed maps removed keys to their replacements, for a precise error message.
var renamed = map[string]string{
	"DEPLOY_SSH_KEY_PATH": "DEPLOY_SSH_KEY_FILE",
}

var settings = []setting{
	// Target.
	{Key: "DEPLOY_APP", Required: true, Doc: "App driver: `laravel`, `spa`, `hugo`, `go` or `generic` (see `local-deploy drivers`)",
		set: func(c *Config, v string) error { c.App = strings.ToLower(v); return nil }},
	{Key: "DEPLOY_HOST", Required: true, Doc: "Server IP address, hostname, or a `Host` alias from `~/.ssh/config`",
		set: func(c *Config, v string) error { c.Host = v; return nil }},
	{Key: "DEPLOY_USER", Required: true, Env: true, Doc: "SSH login user; also the sudo user",
		set: func(c *Config, v string) error { c.User = v; return nil }},
	{Key: "DEPLOY_PORT", Default: "22", DefaultDoc: "`Port` from `~/.ssh/config`, else `22`", Doc: "SSH port",
		set: intSetting(1, 65535, func(c *Config, n int) { c.Port = n })},
	{Key: "DEPLOY_DOMAIN", Required: true, Doc: "Primary public domain, e.g. `example.com`",
		set: func(c *Config, v string) error { c.Domain = strings.ToLower(v); return nil }},
	{Key: "DEPLOY_DOMAIN_ALIASES", Doc: "Comma-separated extra domains (e.g. `www.example.com`), included in the certificate",
		set: func(c *Config, v string) error {
			aliases, err := list(v, func(s string) error {
				if !domainRegex.MatchString(s) {
					return fmt.Errorf("%q is not a domain name", s)
				}
				return nil
			}, strings.ToLower)
			c.DomainAliases = aliases
			return err
		}},
	{Key: "DEPLOY_REDIRECT_ALIASES", Default: "true", Doc: "`true` redirects aliases to `DEPLOY_DOMAIN` (301); `false` serves the app on them",
		set: boolSetting(func(c *Config, b bool) { c.RedirectAliases = b })},

	// Credentials.
	{Key: "DEPLOY_SSH_KEY", Env: true, Secret: true, DefaultDoc: "ssh-agent, then `~/.ssh/id_ed25519`, `~/.ssh/id_rsa`",
		Doc: "Private key content: PEM, or base64-encoded PEM (so CI systems can mask it)",
		set: func(c *Config, v string) error {
			key, err := decodeKey(v)
			c.SSHKey = Secret(key)
			return err
		}},
	{Key: "DEPLOY_SSH_KEY_FILE", Env: true, Doc: "Path to a private key (`~` is expanded)",
		set: func(c *Config, v string) (err error) { c.SSHKeyFile, err = ExpandHome(v); return err }},
	{Key: "DEPLOY_SSH_KEY_PASSPHRASE", Env: true, Secret: true, DefaultDoc: "prompt when interactive",
		Doc: "Passphrase of an encrypted key",
		set: func(c *Config, v string) error { c.SSHKeyPassphrase = Secret(v); return nil }},
	{Key: "DEPLOY_SSH_KNOWN_HOSTS", Env: true, DefaultDoc: "`~/.ssh/known_hosts`, asking on first use",
		Doc: "Pinned `known_hosts` line(s) for the server; other host keys are rejected",
		set: func(c *Config, v string) error { c.KnownHosts = []byte(v + "\n"); return nil }},
	{Key: "DEPLOY_SSH_KNOWN_HOSTS_FILE", Env: true, Doc: "File with pinned `known_hosts` line(s)",
		set: func(c *Config, v string) (err error) { c.KnownHosts, err = readFile(v); return err }},
	{Key: "DEPLOY_SUDO_PASSWORD", Env: true, Secret: true, DefaultDoc: "passwordless sudo, else prompt when interactive",
		Doc: "Sudo password of `DEPLOY_USER`; sent over stdin only",
		set: func(c *Config, v string) error { c.SudoPassword = Secret(v); return nil }},
	{Key: "DEPLOY_SUDO_PASSWORD_FILE", Env: true, Doc: "File containing the sudo password",
		set: func(c *Config, v string) error {
			b, err := readFile(v)
			c.SudoPassword = Secret(strings.TrimRight(string(b), "\r\n"))
			return err
		}},

	// Build and transfer.
	{Key: "DEPLOY_PRIVILEGE", Default: "auto", Doc: "How deploys run their few root actions: `helper` (the helper `init` installs, no password), `sudo` (with `DEPLOY_SUDO_PASSWORD` or passwordless sudo), or `auto`: the helper when installed",
		set: oneOf([]string{"auto", "helper", "sudo"}, func(c *Config, v string) { c.Privilege = v })},
	{Key: "DEPLOY_PLATFORM", Default: "auto", Doc: "Image platform; `auto` matches the server's `uname -m`. Multi-platform lists are rejected",
		set: func(c *Config, v string) error { c.Platform = v; return ValidatePlatform(v) }},
	{Key: "DEPLOY_DOCKERFILE", Default: "Dockerfile", Doc: "Dockerfile path, relative to the project",
		set: func(c *Config, v string) error { c.Dockerfile = v; return nil }},
	{Key: "DEPLOY_COMPOSE_FILE", Default: "docker-compose.deploy.yml", Doc: "Compose file path, relative to the project",
		set: func(c *Config, v string) error { c.ComposeFile = v; return nil }},
	{Key: "DEPLOY_ENV_UNSET", Doc: "Comma-separated app env keys that deploys delete from the server's `shared/.env`, for example a retired secret",
		set: func(c *Config, v string) error {
			keys, err := list(v, func(s string) error {
				if !varNameRegex.MatchString(s) || strings.HasPrefix(strings.ToUpper(s), "DEPLOY_") {
					return fmt.Errorf("%q is not an app variable name", s)
				}
				return nil
			}, nil)
			c.EnvUnset = keys
			return err
		}},
	{Key: "DEPLOY_BUILD_ARGS", Doc: "Comma-separated env keys passed as `--build-arg`, on top of the driver's prefixes",
		set: func(c *Config, v string) error {
			args, err := list(v, func(s string) error {
				if !varNameRegex.MatchString(s) {
					return fmt.Errorf("%q is not a variable name", s)
				}
				return nil
			}, nil)
			c.BuildArgs = args
			return err
		}},
	{Key: "DEPLOY_TRANSFER_MODE", Default: "stream", Doc: "`stream` pipes the image over SSH; `file` uploads a resumable archive (for flaky links)",
		set: oneOf([]string{"stream", "file"}, func(c *Config, v string) { c.TransferMode = v })},

	// Server layout and proxy.
	{Key: "DEPLOY_PATH", Default: "/opt/deployments", Doc: "Base directory on the server; each site lives in `<path>/<site>`, the domain with dots as `_` (`example_com`)",
		set: func(c *Config, v string) error {
			c.DeployPath = strings.TrimRight(v, "/")
			if !strings.HasPrefix(v, "/") || c.DeployPath == "" {
				return fmt.Errorf("%q must be an absolute path other than /", v)
			}
			return nil
		}},
	{Key: "DEPLOY_WEBSERVER", Default: DefaultWebServer, Doc: "Reverse proxy on the server (only `nginx` today)",
		set: oneOf([]string{DefaultWebServer}, func(c *Config, v string) { c.WebServer = v })},
	{Key: "DEPLOY_NGINX_TEMPLATE_DIR", Default: DefaultNginxTemplateDir, Doc: "Project directory whose `*.conf.tmpl` files override the driver's nginx templates",
		set: func(c *Config, v string) error { c.NginxTemplateDir = v; return nil }},
	{Key: "DEPLOY_CLIENT_MAX_BODY_SIZE", DefaultDoc: "driver", Doc: "nginx `client_max_body_size`, e.g. `50m`",
		set: func(c *Config, v string) error { c.ClientMaxBodySize = v; return nil }},
	{Key: "DEPLOY_SSL_EMAIL", Doc: "Let's Encrypt account email, for notices about the account; without one, Certbot registers without an email",
		set: func(c *Config, v string) error { c.SSLEmail = v; return nil }},
	{Key: "DEPLOY_UFW", Default: "true", Doc: "Let `init` allow the SSH port, 80 and 443 in UFW and enable it; `false` when a cloud firewall is used",
		set: boolSetting(func(c *Config, b bool) { c.UFW = b })},

	// Containers.
	{Key: "DEPLOY_CONTAINER_PORT", DefaultDoc: "driver", Doc: "Port the `app` container listens on",
		set: intSetting(1, 65535, func(c *Config, n int) { c.ContainerPort = n })},
	{Key: "DEPLOY_CONTAINER_UID", DefaultDoc: "driver", Doc: "Container user ID, used to own the site's `data/` paths",
		set: intSetting(0, 1<<31-1, func(c *Config, n int) { c.ContainerUID = n })},
	{Key: "DEPLOY_CONTAINER_GID", DefaultDoc: "driver", Doc: "Container group ID, used to own the site's `data/` paths",
		set: intSetting(0, 1<<31-1, func(c *Config, n int) { c.ContainerGID = n })},
	{Key: "DEPLOY_BLUE_PORT", DefaultDoc: "allocated by `init`", Doc: "Host port (on 127.0.0.1) of the blue slot; set together with `DEPLOY_GREEN_PORT`",
		set: intSetting(1024, 65535, func(c *Config, n int) { c.BluePort = n })},
	{Key: "DEPLOY_GREEN_PORT", DefaultDoc: "allocated by `init`", Doc: "Host port (on 127.0.0.1) of the green slot",
		set: intSetting(1024, 65535, func(c *Config, n int) { c.GreenPort = n })},

	// Health and release.
	{Key: "DEPLOY_HEALTH_PATH", DefaultDoc: "driver", Doc: "HTTP path that must return 200 before traffic switches",
		set: func(c *Config, v string) error { c.HealthPath = "/" + strings.TrimPrefix(v, "/"); return nil }},
	{Key: "DEPLOY_HEALTH_TIMEOUT", Default: "60", Doc: "Seconds to wait for a healthy response",
		set: secondsSetting(1, func(c *Config, d time.Duration) { c.HealthTimeout = d })},
	{Key: "DEPLOY_HEALTH_INTERVAL", Default: "2", Doc: "Seconds between health checks",
		set: secondsSetting(1, func(c *Config, d time.Duration) { c.HealthInterval = d })},
	{Key: "DEPLOY_HEALTH_INITIAL_DELAY", Default: "3", Doc: "Seconds to wait before the first health check",
		set: secondsSetting(0, func(c *Config, d time.Duration) { c.HealthInitialDelay = d })},
	{Key: "DEPLOY_RELEASE_CMD", DefaultDoc: "driver", Doc: "Command run once per release in a one-off container of the new image, after backing services start and before the new slot does, such as database migrations. The image's entrypoint, if any, must run its arguments; `none` disables the driver's default",
		set: func(c *Config, v string) error {
			if strings.EqualFold(v, "none") {
				v = ""
			}
			c.ReleaseCmd = v
			return nil
		}},
	{Key: "DEPLOY_POST_START_CMD", Doc: "Command run in the new `app` container after it is healthy, before traffic switches",
		set: func(c *Config, v string) error { c.PostStartCmd = v; return nil }},
	{Key: "DEPLOY_KEEP_RELEASES", Default: strconv.Itoa(DefaultKeepReleases), Doc: "Number of app images kept on the server",
		set: intSetting(1, 100, func(c *Config, n int) { c.KeepReleases = n })},
	{Key: "DEPLOY_DISABLE_ROLLBACK", DefaultDoc: "driver", Doc: "`true` blocks `rollback`; `false` allows it where the driver permits",
		set: boolSetting(func(c *Config, b bool) { c.DisableRollback = b })},
	{Key: "DEPLOY_ALLOW_CI_CLEANUP", Default: "false", Doc: "`true` lets `cleanup` run in CI (with `--confirm-domain`); it deletes the site's data",
		set: boolSetting(func(c *Config, b bool) { c.AllowCICleanup = b })},
}

// appSetting is DEPLOY_APP, which Parse resolves first to learn the driver's defaults.
var appSetting, _ = lookupSetting("DEPLOY_APP")

func lookupSetting(key string) (setting, bool) {
	i := slices.IndexFunc(settings, func(s setting) bool { return s.Key == key })
	if i < 0 {
		return setting{}, false
	}
	return settings[i], true
}

// CredentialKeys returns the keys that authenticate to the server: the settings that may
// come from the process environment, except DEPLOY_USER. CI keeps them in secrets of their
// own, out of the CI config.
func CredentialKeys() []string {
	var keys []string
	for _, s := range settings {
		if s.Env && s.Key != "DEPLOY_USER" {
			keys = append(keys, s.Key)
		}
	}
	return keys
}

// SecretKeys returns the keys whose values must never be printed.
func SecretKeys() []string {
	var keys []string
	for _, s := range settings {
		if s.Secret {
			keys = append(keys, s.Key)
		}
	}
	return keys
}

func boolSetting(assign func(*Config, bool)) func(*Config, string) error {
	return func(c *Config, v string) error {
		switch strings.ToLower(v) {
		case "true", "1", "yes":
			assign(c, true)
		case "false", "0", "no":
			assign(c, false)
		default:
			return fmt.Errorf("%q is not true or false", v)
		}
		return nil
	}
}

func intSetting(minimum, maximum int, assign func(*Config, int)) func(*Config, string) error {
	return func(c *Config, v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n < minimum || n > maximum {
			return fmt.Errorf("%q is not a whole number from %d to %d", v, minimum, maximum)
		}
		assign(c, n)
		return nil
	}
}

func secondsSetting(minimum int, assign func(*Config, time.Duration)) func(*Config, string) error {
	return intSetting(minimum, 24*60*60, func(c *Config, n int) { assign(c, time.Duration(n)*time.Second) })
}

func oneOf(allowed []string, assign func(*Config, string)) func(*Config, string) error {
	return func(c *Config, v string) error {
		v = strings.ToLower(v)
		if !slices.Contains(allowed, v) {
			return fmt.Errorf("%q is not one of %s", v, strings.Join(allowed, ", "))
		}
		assign(c, v)
		return nil
	}
}

// list splits a comma-separated value, trimming and de-duplicating entries.
func list(v string, check func(string) error, normalize func(string) string) ([]string, error) {
	var out []string
	for item := range strings.SplitSeq(v, ",") {
		item = strings.TrimSpace(item)
		if normalize != nil {
			item = normalize(item)
		}
		if item == "" || slices.Contains(out, item) {
			continue
		}
		if err := check(item); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, nil
}

func readFile(name string) ([]byte, error) {
	name, err := ExpandHome(name)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(name)
}

// decodeKey accepts a PEM private key, or the same PEM encoded as base64 (one line).
func decodeKey(v string) (string, error) {
	v = strings.TrimSpace(v)
	if strings.HasPrefix(v, "-----BEGIN ") {
		return v + "\n", nil
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(v), ""))
	pem := strings.TrimSpace(string(decoded))
	if err != nil || !strings.HasPrefix(pem, "-----BEGIN ") {
		return "", errors.New("not a PEM private key or base64-encoded PEM")
	}
	return pem + "\n", nil
}

// closestKey returns the setting nearest to key by edit distance, or "" if none is close.
func closestKey(key string) string {
	best, bestDist := "", 4
	for _, s := range settings {
		if d := editDistance(key, s.Key); d < bestDist {
			best, bestDist = s.Key, d
		}
	}
	return best
}

// editDistance is the Levenshtein distance between a and b.
func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

func sortedKeys(m map[string]string) []string {
	return slices.Sorted(maps.Keys(m))
}

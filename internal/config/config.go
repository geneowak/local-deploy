// Package config loads a project's deploy settings from its gitignored .env.deploy.<env> file.
//
// A file mixes two kinds of keys. DEPLOY_* keys configure local-deploy itself and are described
// by one table (settings.go), which drives parsing, defaults, validation, unknown-key errors and the
// README reference. Every other key is application env, merged into the server's shared/.env.
// Parsing never consults the process environment, except for the few credential keys flagged Env.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Defaults that callers outside this package rely on.
const (
	DefaultWebServer         = "nginx"
	DefaultNginxTemplateDir  = ".deploy/nginx"
	DefaultClientMaxBodySize = "50m"
	DefaultKeepReleases      = 3
)

var (
	appNameRegex     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	domainRegex      = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)
	bodySizeRegex    = regexp.MustCompile(`^[1-9][0-9]*[kKmMgG]?$`)
	varNameRegex     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	environmentRegex = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`) // the <env> in .env.deploy.<env>
	// userRegex is a portable user name; it also ends up in the helper's sudoers rule.
	userRegex = regexp.MustCompile(`^[a-z_][a-z0-9_.-]{0,31}$`)
	// deployPathRegex limits DEPLOY_PATH to what the privileged helper accepts.
	deployPathRegex = regexp.MustCompile(`^(/[A-Za-z0-9_-][A-Za-z0-9._-]*)+$`)
)

// Defaults are an app driver's fallbacks for settings the env file leaves unset.
type Defaults struct {
	ContainerPort     int
	ContainerUID      int
	ContainerGID      int
	HealthPath        string
	ClientMaxBodySize string
	StopGracePeriod   time.Duration
	DisableRollback   bool
	ReleaseCmd        string
}

// Secret holds a credential. It prints as "[redacted]" so it cannot leak through fmt or logs;
// convert it with string(s) where the real value is needed.
type Secret string

func (Secret) String() string   { return "[redacted]" }
func (Secret) GoString() string { return `config.Secret("[redacted]")` }

// Config is the validated DEPLOY_* configuration for one environment.
type Config struct {
	App  string // driver name, e.g. "laravel"
	Host string // as written: an address or a ~/.ssh/config alias
	Port int    // SSH port
	User string
	// portSet records that DEPLOY_PORT was given, so ~/.ssh/config does not override it.
	portSet bool

	// Filled in from ~/.ssh/config by Load; they only affect how to connect.
	HostName string    // the address to dial, if not Host
	Jump     *JumpHost // a bastion to connect through, or nil

	Domain string
	// SanitizedDomain names the site's directory and Compose project.
	SanitizedDomain string
	DomainAliases   []string
	RedirectAliases bool

	// Credentials (§ "Credential keys" in the README). All are optional.
	SSHKey           Secret // private key content (PEM)
	SSHKeyFile       string // path to a private key
	SSHKeyPassphrase Secret
	KnownHosts       []byte // pinned known_hosts lines; nil means ~/.ssh/known_hosts with a first-use prompt
	SudoPassword     Secret
	Privilege        string // DEPLOY_PRIVILEGE: auto, helper or sudo

	DeployPath  string
	Platform    string
	Dockerfile  string
	ComposeFile string
	BuildArgs   []string

	WebServer         string
	NginxTemplateDir  string
	ClientMaxBodySize string
	SSLEmail          string   // "" registers with Let's Encrypt without an email
	EnvUnset          []string // keys deploys remove from the server's shared/.env
	UFW               bool

	ContainerPort   int
	ContainerUID    int
	ContainerGID    int
	BluePort        int // 0 means allocate automatically (together with GreenPort)
	GreenPort       int
	StopGracePeriod time.Duration

	HealthPath         string
	HealthTimeout      time.Duration
	HealthInterval     time.Duration
	HealthInitialDelay time.Duration
	ReleaseCmd         string // run once per release before the new slot starts; "" for none
	PostStartCmd       string

	KeepReleases    int
	DisableRollback bool
	AllowCICleanup  bool   // cleanup may run in CI
	TransferMode    string // "stream" or "file"
}

// JumpHost is a bastion host, from ProxyJump in ~/.ssh/config.
type JumpHost struct {
	Host string
	Port int
	User string
}

// Options control how an env file is turned into a Config.
type Options struct {
	// Defaults returns the fallbacks of the DEPLOY_APP driver, which the file names; an
	// error (for example an unknown driver) fails Parse. Nil means no driver defaults.
	Defaults func(app string) (Defaults, error)
	// Overrides are DEPLOY_* values from command-line flags (for example --platform);
	// they take precedence over the file.
	Overrides map[string]string
	// LookupEnv reads the process environment, which is consulted only for credential keys.
	// Nil means os.LookupEnv.
	LookupEnv func(key string) (string, bool)
	// SSHConfigFile is the ssh client configuration Load reads for DEPLOY_HOST, normally
	// ~/.ssh/config; "" skips it. Parse ignores it.
	SSHConfigFile string
}

// Parse builds a validated Config from parsed env-file values and returns the remaining
// application variables (all non-DEPLOY_* keys).
func Parse(values map[string]string, opts Options) (*Config, map[string]string, error) {
	deployEnv, appEnv := SplitDeployAndAppEnv(values)
	if err := checkKeys(deployEnv); err != nil {
		return nil, nil, err
	}
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}

	var d Defaults
	if app, _ := resolve(appSetting, deployEnv, opts.Overrides, lookup); app != "" && opts.Defaults != nil {
		var err error
		if d, err = opts.Defaults(strings.ToLower(app)); err != nil {
			return nil, nil, err
		}
	}
	cfg := &Config{
		ContainerPort:     d.ContainerPort,
		ContainerUID:      d.ContainerUID,
		ContainerGID:      d.ContainerGID,
		HealthPath:        d.HealthPath,
		ClientMaxBodySize: d.ClientMaxBodySize,
		StopGracePeriod:   d.StopGracePeriod,
		DisableRollback:   d.DisableRollback,
		ReleaseCmd:        d.ReleaseCmd,
	}
	if cfg.ContainerPort == 0 {
		cfg.ContainerPort = 8080
	}
	if cfg.HealthPath == "" {
		cfg.HealthPath = "/"
	}
	if cfg.ClientMaxBodySize == "" {
		cfg.ClientMaxBodySize = DefaultClientMaxBodySize
	}
	if cfg.StopGracePeriod == 0 {
		cfg.StopGracePeriod = 10 * time.Second
	}

	var missing []string
	set := map[string]bool{}
	for _, s := range settings {
		v, err := resolve(s, deployEnv, opts.Overrides, lookup)
		if err != nil {
			return nil, nil, err
		}
		if v == "" {
			if s.Required {
				missing = append(missing, s.Key)
			}
			v = s.Default
		} else {
			set[s.Key] = true
		}
		if v == "" {
			continue
		}
		if err := s.set(cfg, v); err != nil {
			return nil, nil, fmt.Errorf("invalid %s: %w", s.Key, err)
		}
	}
	if len(missing) > 0 {
		return nil, nil, fmt.Errorf("missing required settings: %s", strings.Join(missing, ", "))
	}
	for _, s := range settings {
		if strings.HasSuffix(s.Key, "_FILE") && set[s.Key] && set[strings.TrimSuffix(s.Key, "_FILE")] {
			return nil, nil, fmt.Errorf("set either %s or %s, not both", strings.TrimSuffix(s.Key, "_FILE"), s.Key)
		}
	}

	cfg.portSet = set["DEPLOY_PORT"]
	cfg.SanitizedDomain = SanitizeDomain(cfg.Domain)
	if err := cfg.validate(); err != nil {
		return nil, nil, err
	}
	for _, k := range cfg.EnvUnset {
		if _, ok := appEnv[k]; ok {
			return nil, nil, fmt.Errorf("DEPLOY_ENV_UNSET removes %s from the server, but the env file sets it: remove one of the two", k)
		}
	}
	return cfg, appEnv, nil
}

// resolve returns a setting's effective raw value: a command-line override, else the file,
// else (for Env keys only) the process environment. A credential set both in the file and in
// the process environment is an error, so it is always clear which one is used.
func resolve(s setting, file, overrides map[string]string, lookup func(string) (string, bool)) (string, error) {
	clean := func(v string) string {
		if s.Secret {
			return v // keep secrets byte-for-byte; only blank values count as unset
		}
		return strings.TrimSpace(v)
	}
	if v := clean(overrides[s.Key]); v != "" {
		return v, nil
	}
	fromFile := clean(file[s.Key])
	if !s.Env {
		return fromFile, nil
	}
	fromEnv, _ := lookup(s.Key)
	fromEnv = clean(fromEnv)
	if strings.TrimSpace(fromFile) != "" && strings.TrimSpace(fromEnv) != "" {
		return "", fmt.Errorf("%s is set both in the env file and in the process environment; remove one", s.Key)
	}
	if strings.TrimSpace(fromFile) != "" {
		return fromFile, nil
	}
	if strings.TrimSpace(fromEnv) == "" {
		return "", nil
	}
	return fromEnv, nil
}

// checkKeys rejects DEPLOY_* keys that are not settings, suggesting the closest valid key.
func checkKeys(deployEnv map[string]string) error {
	var errs []error
	for _, key := range sortedKeys(deployEnv) {
		if _, ok := lookupSetting(key); ok {
			continue
		}
		if newKey, ok := renamed[key]; ok {
			errs = append(errs, fmt.Errorf("%s was renamed to %s", key, newKey))
		} else if guess := closestKey(key); guess != "" {
			errs = append(errs, fmt.Errorf("unknown setting %s (did you mean %s?)", key, guess))
		} else {
			errs = append(errs, fmt.Errorf("unknown setting %s (keys starting with DEPLOY_ are reserved for local-deploy)", key))
		}
	}
	return errors.Join(errs...)
}

func (c *Config) validate() error {
	if !appNameRegex.MatchString(c.App) {
		return fmt.Errorf("invalid DEPLOY_APP %q: use a driver name such as laravel, spa, go or generic", c.App)
	}
	if !userRegex.MatchString(c.User) {
		return fmt.Errorf("invalid DEPLOY_USER %q: use a user name such as deploy", c.User)
	}
	if !deployPathRegex.MatchString(c.DeployPath) || slices.Contains(strings.Split(c.DeployPath, "/"), "..") {
		return fmt.Errorf("invalid DEPLOY_PATH %q: use an absolute path of letters, digits, '.', '_' and '-'", c.DeployPath)
	}
	if !domainRegex.MatchString(c.Domain) {
		return fmt.Errorf("invalid DEPLOY_DOMAIN %q: use a bare domain name without scheme or path", c.Domain)
	}
	if slices.Contains(c.DomainAliases, c.Domain) {
		return fmt.Errorf("DEPLOY_DOMAIN_ALIASES repeats DEPLOY_DOMAIN %q", c.Domain)
	}
	if (c.BluePort == 0) != (c.GreenPort == 0) {
		return errors.New("set both DEPLOY_BLUE_PORT and DEPLOY_GREEN_PORT, or neither for automatic allocation")
	}
	if c.BluePort != 0 && c.BluePort == c.GreenPort {
		return fmt.Errorf("DEPLOY_BLUE_PORT and DEPLOY_GREEN_PORT must differ (both are %d)", c.BluePort)
	}
	if c.ContainerPort < 1 || c.ContainerPort > 65535 {
		return fmt.Errorf("invalid container port %d", c.ContainerPort)
	}
	if !bodySizeRegex.MatchString(c.ClientMaxBodySize) {
		return fmt.Errorf("invalid DEPLOY_CLIENT_MAX_BODY_SIZE %q: use an nginx size such as 50m, 10M or 512k", c.ClientMaxBodySize)
	}
	return nil
}

// AppDeployDir returns the site's directory on the host, e.g. /opt/deployments/example_com.
func (c *Config) AppDeployDir() string {
	return c.DeployPath + "/" + c.SanitizedDomain
}

// AllDomains returns DEPLOY_DOMAIN followed by DEPLOY_DOMAIN_ALIASES.
func (c *Config) AllDomains() []string {
	return append([]string{c.Domain}, c.DomainAliases...)
}

// SanitizeDomain converts a domain into the site's name: its directory, Compose project and
// nginx file names. Dots become underscores, which hostnames never contain, so two domains
// never share a name (C-03): with dashes, foo-bar.example.com and foo.bar-example.com would.
func SanitizeDomain(domain string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(domain)), ".", "_")
}

// ValidatePlatform accepts "auto" or a single linux/<arch>[/<variant>] platform. Multi-platform
// lists are rejected: the image is built for, and shipped to, exactly one host.
func ValidatePlatform(platform string) error {
	p := strings.TrimSpace(platform)
	switch {
	case p == "":
		return errors.New("platform is empty")
	case strings.Contains(p, ","):
		return fmt.Errorf("multi-platform %q is not supported: the image is built for one host; use auto, linux/amd64 or linux/arm64", p)
	case p == "auto":
		return nil
	}
	parts := strings.Split(p, "/")
	if len(parts) < 2 || len(parts) > 3 || parts[0] != "linux" {
		return fmt.Errorf("platform %q: use auto or a Linux platform such as linux/amd64 or linux/arm64", p)
	}
	if slices.Contains(parts, "") {
		return fmt.Errorf("platform %q has an empty segment", p)
	}
	return nil
}

// ExpandHome expands a leading "~/" to the current user's home directory.
func ExpandHome(path string) (string, error) {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, strings.TrimPrefix(path[1:], "/")), nil
}

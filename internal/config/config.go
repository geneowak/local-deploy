package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultSSHPort           = 22
	DefaultDeployPath        = "/opt/deployments"
	DefaultPlatform          = "auto"
	DefaultDockerfile        = "Dockerfile"
	DefaultComposeFile       = "docker-compose.deploy.yml"
	DefaultWebServer         = "nginx"
	DefaultNginxTemplateDir  = ".deploy/nginx"
	DefaultContainerPort     = 8080
	DefaultHealthTimeoutSec  = 60
	DefaultHealthIntervalSec = 2
	DefaultHealthDelaySec    = 3
	DefaultKeepReleases      = 3
	DefaultTransferMode      = "stream"
	DefaultClientMaxBodySize = "50m"
)

var (
	domainRegex     = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)
	bodySizeRegex   = regexp.MustCompile(`^[1-9][0-9]*[kKmMgG]?$`)
	buildArgNameReg = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// DriverDefaults supplies framework-specific fallback settings when omitted from DEPLOY_* env vars.
type DriverDefaults struct {
	ContainerPort     int
	ContainerUID      int
	ContainerGID      int
	HealthPath        string
	ClientMaxBodySize string
	StopGracePeriod   time.Duration
	DisableRollback   bool
}

// CLIOverrides holds optional command-line flag overrides applied atop .env.deploy values.
type CLIOverrides struct {
	Platform         string
	TransferMode     string
	SSLEmail         string
	KeepReleases     *int
	UFW              *bool
	AllowPublicPorts bool
	Force            bool
	SetupSSL         bool
}

// Config contains all validated DEPLOY_* tool settings for a target environment.
type Config struct {
	Host               string
	User               string
	Domain             string
	SanitizedDomain    string
	DomainAliases      []string
	RedirectAliases    bool
	WebServer          string
	NginxTemplateDir   string
	Port               int
	SSHKeyPath         string
	DeployPath         string
	Platform           string
	Dockerfile         string
	ComposeFile        string
	ContainerPort      int
	ContainerUID       int
	ContainerGID       int
	BluePort           int
	GreenPort          int
	HealthPath         string
	HealthTimeout      time.Duration
	HealthInterval     time.Duration
	HealthInitialDelay time.Duration
	KeepReleases       int
	DisableRollback    bool
	DisableRollbackSet bool
	TransferMode       string
	UFW                bool
	SSLEmail           string
	ClientMaxBodySize  string
	BuildArgs          []string
	PostStartCmd       string
	StopGracePeriod    time.Duration

	AllowPublicPorts bool
	Force            bool
	SetupSSL         bool
}

// LoadFile parses an env file, splits DEPLOY_* settings from runtime application variables,
// applies driver defaults and CLI overrides, and validates the resulting Config.
func LoadFile(path string, defaults DriverDefaults, overrides CLIOverrides) (*Config, map[string]string, error) {
	raw, err := ParseEnvFile(path)
	if err != nil {
		return nil, nil, err
	}
	return BuildConfig(raw, defaults, overrides)
}

// BuildConfig constructs and validates Config + appEnv from a parsed env map.
func BuildConfig(raw map[string]string, defaults DriverDefaults, overrides CLIOverrides) (*Config, map[string]string, error) {
	deployEnv, appEnv := SplitDeployAndAppEnv(raw)

	containerPort := defaults.ContainerPort
	if containerPort == 0 {
		containerPort = DefaultContainerPort
	}
	healthPath := defaults.HealthPath
	if healthPath == "" {
		healthPath = "/"
	}
	maxBodySize := defaults.ClientMaxBodySize
	if maxBodySize == "" {
		maxBodySize = DefaultClientMaxBodySize
	}
	stopGrace := defaults.StopGracePeriod
	if stopGrace == 0 {
		stopGrace = 10 * time.Second
	}

	cfg := &Config{
		RedirectAliases:    true,
		WebServer:          DefaultWebServer,
		NginxTemplateDir:   DefaultNginxTemplateDir,
		Port:               DefaultSSHPort,
		DeployPath:         DefaultDeployPath,
		Platform:           DefaultPlatform,
		Dockerfile:         DefaultDockerfile,
		ComposeFile:        DefaultComposeFile,
		ContainerPort:      containerPort,
		ContainerUID:       defaults.ContainerUID,
		ContainerGID:       defaults.ContainerGID,
		HealthPath:         healthPath,
		HealthTimeout:      DefaultHealthTimeoutSec * time.Second,
		HealthInterval:     DefaultHealthIntervalSec * time.Second,
		HealthInitialDelay: DefaultHealthDelaySec * time.Second,
		KeepReleases:       DefaultKeepReleases,
		DisableRollback:    defaults.DisableRollback,
		TransferMode:       DefaultTransferMode,
		UFW:                true,
		ClientMaxBodySize:  maxBodySize,
		StopGracePeriod:    stopGrace,
		AllowPublicPorts:   overrides.AllowPublicPorts,
		Force:              overrides.Force,
		SetupSSL:           overrides.SetupSSL,
	}

	cfg.Host = strings.TrimSpace(deployEnv["DEPLOY_HOST"])
	cfg.User = strings.TrimSpace(deployEnv["DEPLOY_USER"])
	cfg.Domain = strings.ToLower(strings.TrimSpace(deployEnv["DEPLOY_DOMAIN"]))
	cfg.SanitizedDomain = SanitizeDomain(cfg.Domain)

	if v, ok := deployEnv["DEPLOY_DOMAIN_ALIASES"]; ok && strings.TrimSpace(v) != "" {
		aliases, err := parseAliases(v, cfg.Domain)
		if err != nil {
			return nil, nil, err
		}
		cfg.DomainAliases = aliases
	}
	if v, ok := deployEnv["DEPLOY_REDIRECT_ALIASES"]; ok && strings.TrimSpace(v) != "" {
		b, err := parseBool("DEPLOY_REDIRECT_ALIASES", v)
		if err != nil {
			return nil, nil, err
		}
		cfg.RedirectAliases = b
	}
	if v, ok := deployEnv["DEPLOY_WEBSERVER"]; ok && strings.TrimSpace(v) != "" {
		cfg.WebServer = strings.ToLower(strings.TrimSpace(v))
	}
	if v, ok := deployEnv["DEPLOY_NGINX_TEMPLATE_DIR"]; ok && strings.TrimSpace(v) != "" {
		cfg.NginxTemplateDir = strings.TrimSpace(v)
	}
	if v, ok := deployEnv["DEPLOY_PORT"]; ok && strings.TrimSpace(v) != "" {
		p, err := parsePort("DEPLOY_PORT", v, 1)
		if err != nil {
			return nil, nil, err
		}
		cfg.Port = p
	}
	if v, ok := deployEnv["DEPLOY_SSH_KEY_PATH"]; ok && strings.TrimSpace(v) != "" {
		expanded, err := ExpandHomePath(strings.TrimSpace(v))
		if err != nil {
			return nil, nil, fmt.Errorf("invalid DEPLOY_SSH_KEY_PATH: %w", err)
		}
		cfg.SSHKeyPath = expanded
	}
	if v, ok := deployEnv["DEPLOY_PATH"]; ok && strings.TrimSpace(v) != "" {
		cfg.DeployPath = strings.TrimRight(strings.TrimSpace(v), "/")
	}
	if v, ok := deployEnv["DEPLOY_PLATFORM"]; ok && strings.TrimSpace(v) != "" {
		cfg.Platform = strings.TrimSpace(v)
	}
	if v, ok := deployEnv["DEPLOY_DOCKERFILE"]; ok && strings.TrimSpace(v) != "" {
		cfg.Dockerfile = strings.TrimSpace(v)
	}
	if v, ok := deployEnv["DEPLOY_COMPOSE_FILE"]; ok && strings.TrimSpace(v) != "" {
		cfg.ComposeFile = strings.TrimSpace(v)
	}
	if v, ok := deployEnv["DEPLOY_CONTAINER_PORT"]; ok && strings.TrimSpace(v) != "" {
		p, err := parsePort("DEPLOY_CONTAINER_PORT", v, 1)
		if err != nil {
			return nil, nil, err
		}
		cfg.ContainerPort = p
	}
	if v, ok := deployEnv["DEPLOY_CONTAINER_UID"]; ok && strings.TrimSpace(v) != "" {
		uid, err := parseNonNegativeInt("DEPLOY_CONTAINER_UID", v)
		if err != nil {
			return nil, nil, err
		}
		cfg.ContainerUID = uid
	}
	if v, ok := deployEnv["DEPLOY_CONTAINER_GID"]; ok && strings.TrimSpace(v) != "" {
		gid, err := parseNonNegativeInt("DEPLOY_CONTAINER_GID", v)
		if err != nil {
			return nil, nil, err
		}
		cfg.ContainerGID = gid
	}
	if v, ok := deployEnv["DEPLOY_BLUE_PORT"]; ok && strings.TrimSpace(v) != "" {
		p, err := parsePort("DEPLOY_BLUE_PORT", v, 1024)
		if err != nil {
			return nil, nil, err
		}
		cfg.BluePort = p
	}
	if v, ok := deployEnv["DEPLOY_GREEN_PORT"]; ok && strings.TrimSpace(v) != "" {
		p, err := parsePort("DEPLOY_GREEN_PORT", v, 1024)
		if err != nil {
			return nil, nil, err
		}
		cfg.GreenPort = p
	}
	if v, ok := deployEnv["DEPLOY_HEALTH_PATH"]; ok && strings.TrimSpace(v) != "" {
		hp := strings.TrimSpace(v)
		if !strings.HasPrefix(hp, "/") {
			hp = "/" + hp
		}
		cfg.HealthPath = hp
	}
	if v, ok := deployEnv["DEPLOY_HEALTH_TIMEOUT"]; ok && strings.TrimSpace(v) != "" {
		secs, err := parsePositiveInt("DEPLOY_HEALTH_TIMEOUT", v)
		if err != nil {
			return nil, nil, err
		}
		cfg.HealthTimeout = time.Duration(secs) * time.Second
	}
	if v, ok := deployEnv["DEPLOY_HEALTH_INTERVAL"]; ok && strings.TrimSpace(v) != "" {
		secs, err := parsePositiveInt("DEPLOY_HEALTH_INTERVAL", v)
		if err != nil {
			return nil, nil, err
		}
		cfg.HealthInterval = time.Duration(secs) * time.Second
	}
	if v, ok := deployEnv["DEPLOY_HEALTH_INITIAL_DELAY"]; ok && strings.TrimSpace(v) != "" {
		secs, err := parseNonNegativeInt("DEPLOY_HEALTH_INITIAL_DELAY", v)
		if err != nil {
			return nil, nil, err
		}
		cfg.HealthInitialDelay = time.Duration(secs) * time.Second
	}
	if v, ok := deployEnv["DEPLOY_KEEP_RELEASES"]; ok && strings.TrimSpace(v) != "" {
		kr, err := parsePositiveInt("DEPLOY_KEEP_RELEASES", v)
		if err != nil {
			return nil, nil, err
		}
		cfg.KeepReleases = kr
	}
	if v, ok := deployEnv["DEPLOY_DISABLE_ROLLBACK"]; ok && strings.TrimSpace(v) != "" {
		b, err := parseBool("DEPLOY_DISABLE_ROLLBACK", v)
		if err != nil {
			return nil, nil, err
		}
		cfg.DisableRollback = b
		cfg.DisableRollbackSet = true
	}
	if v, ok := deployEnv["DEPLOY_TRANSFER_MODE"]; ok && strings.TrimSpace(v) != "" {
		cfg.TransferMode = strings.ToLower(strings.TrimSpace(v))
	}
	if v, ok := deployEnv["DEPLOY_UFW"]; ok && strings.TrimSpace(v) != "" {
		b, err := parseBool("DEPLOY_UFW", v)
		if err != nil {
			return nil, nil, err
		}
		cfg.UFW = b
	}
	if v, ok := deployEnv["DEPLOY_SSL_EMAIL"]; ok && strings.TrimSpace(v) != "" {
		cfg.SSLEmail = strings.TrimSpace(v)
	}
	if v, ok := deployEnv["DEPLOY_CLIENT_MAX_BODY_SIZE"]; ok && strings.TrimSpace(v) != "" {
		cfg.ClientMaxBodySize = strings.TrimSpace(v)
	}
	if v, ok := deployEnv["DEPLOY_BUILD_ARGS"]; ok && strings.TrimSpace(v) != "" {
		args, err := parseBuildArgNames(v)
		if err != nil {
			return nil, nil, err
		}
		cfg.BuildArgs = args
	}
	if v, ok := deployEnv["DEPLOY_POST_START_CMD"]; ok {
		cfg.PostStartCmd = strings.TrimSpace(v)
	}

	// Apply explicit CLI flag overrides.
	if strings.TrimSpace(overrides.Platform) != "" {
		cfg.Platform = strings.TrimSpace(overrides.Platform)
	}
	if strings.TrimSpace(overrides.TransferMode) != "" {
		cfg.TransferMode = strings.ToLower(strings.TrimSpace(overrides.TransferMode))
	}
	if strings.TrimSpace(overrides.SSLEmail) != "" {
		cfg.SSLEmail = strings.TrimSpace(overrides.SSLEmail)
	}
	if overrides.KeepReleases != nil {
		cfg.KeepReleases = *overrides.KeepReleases
	}
	if overrides.UFW != nil {
		cfg.UFW = *overrides.UFW
	}

	if cfg.SSLEmail == "" && cfg.Domain != "" {
		cfg.SSLEmail = "admin@" + cfg.Domain
	}

	if err := cfg.Validate(); err != nil {
		return nil, nil, err
	}
	return cfg, appEnv, nil
}

// Validate checks required fields, port invariants, single-arch platform rules, and proxy settings.
func (c *Config) Validate() error {
	var missing []string
	if c.Host == "" {
		missing = append(missing, "DEPLOY_HOST")
	}
	if c.User == "" {
		missing = append(missing, "DEPLOY_USER")
	}
	if c.Domain == "" {
		missing = append(missing, "DEPLOY_DOMAIN")
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required deploy configuration: %s", strings.Join(missing, ", "))
	}

	if !domainRegex.MatchString(c.Domain) {
		return fmt.Errorf("invalid DEPLOY_DOMAIN %q: must be a valid domain name without protocol or path", c.Domain)
	}
	if c.WebServer != DefaultWebServer {
		return fmt.Errorf("unsupported DEPLOY_WEBSERVER %q: only %q is supported in v1", c.WebServer, DefaultWebServer)
	}
	if !strings.HasPrefix(c.DeployPath, "/") || c.DeployPath == "/" {
		return fmt.Errorf("invalid DEPLOY_PATH %q: must be a non-root absolute Unix path", c.DeployPath)
	}
	if err := ValidatePlatform(c.Platform); err != nil {
		return err
	}
	if (c.BluePort == 0) != (c.GreenPort == 0) {
		return errors.New("DEPLOY_BLUE_PORT and DEPLOY_GREEN_PORT must either both be set or both be omitted for auto-allocation")
	}
	if c.BluePort != 0 && c.BluePort == c.GreenPort {
		return fmt.Errorf("DEPLOY_BLUE_PORT and DEPLOY_GREEN_PORT must be distinct (both set to %d)", c.BluePort)
	}
	if c.TransferMode != "stream" && c.TransferMode != "file" {
		return fmt.Errorf("invalid DEPLOY_TRANSFER_MODE %q: must be \"stream\" or \"file\"", c.TransferMode)
	}
	if c.KeepReleases < 1 {
		return fmt.Errorf("invalid DEPLOY_KEEP_RELEASES %d: must be >= 1", c.KeepReleases)
	}
	if !bodySizeRegex.MatchString(c.ClientMaxBodySize) {
		return fmt.Errorf("invalid DEPLOY_CLIENT_MAX_BODY_SIZE %q: expected Nginx size such as 50m, 10M, or 512k", c.ClientMaxBodySize)
	}
	return nil
}

// AppDeployDir returns the remote directory for this domain (e.g., /opt/deployments/find-mass-com).
func (c *Config) AppDeployDir() string {
	return c.DeployPath + "/" + c.SanitizedDomain
}

// AllDomains returns the primary DEPLOY_DOMAIN followed by any DEPLOY_DOMAIN_ALIASES.
func (c *Config) AllDomains() []string {
	out := make([]string, 0, 1+len(c.DomainAliases))
	out = append(out, c.Domain)
	out = append(out, c.DomainAliases...)
	return out
}

// SanitizeDomain converts a domain into a safe filesystem and Docker Compose project identifier.
func SanitizeDomain(domain string) string {
	d := strings.ToLower(strings.TrimSpace(domain))
	return strings.ReplaceAll(d, ".", "-")
}

// ValidatePlatform ensures DEPLOY_PLATFORM specifies either "auto" or a single valid linux/<arch> target.
// Multi-architecture comma-separated lists (e.g., "linux/amd64,linux/arm64") are explicitly rejected.
func ValidatePlatform(platform string) error {
	p := strings.TrimSpace(platform)
	if p == "" {
		return errors.New("DEPLOY_PLATFORM cannot be empty")
	}
	if strings.Contains(p, ",") {
		return fmt.Errorf(
			"invalid DEPLOY_PLATFORM %q: multi-architecture builds are not supported because local-deploy streams a single-architecture image directly to a single target server; use \"auto\", \"linux/amd64\", or \"linux/arm64\"",
			p,
		)
	}
	if p == "auto" {
		return nil
	}
	parts := strings.Split(p, "/")
	if len(parts) < 2 || len(parts) > 3 || parts[0] != "linux" {
		return fmt.Errorf("invalid DEPLOY_PLATFORM %q: expected \"auto\" or a Linux target such as \"linux/amd64\" or \"linux/arm64\"", p)
	}
	for _, part := range parts {
		if strings.TrimSpace(part) == "" {
			return fmt.Errorf("invalid DEPLOY_PLATFORM %q: empty platform segment", p)
		}
	}
	return nil
}

// NormalizeUnameArch maps remote `uname -m` output to a canonical Docker Linux platform string.
func NormalizeUnameArch(uname string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(uname)) {
	case "x86_64", "amd64":
		return "linux/amd64", nil
	case "aarch64", "arm64":
		return "linux/arm64", nil
	case "armv7l", "armhf":
		return "linux/arm/v7", nil
	default:
		return "", fmt.Errorf("unsupported remote server CPU architecture %q from uname -m", strings.TrimSpace(uname))
	}
}

// ResolveTargetPlatform resolves "auto" against remote `uname -m`, or verifies that an explicit
// DEPLOY_PLATFORM matches the remote server's CPU architecture before building locally.
func ResolveTargetPlatform(configuredPlatform, remoteUname string) (string, error) {
	if err := ValidatePlatform(configuredPlatform); err != nil {
		return "", err
	}
	remotePlatform, err := NormalizeUnameArch(remoteUname)
	if err != nil {
		return "", err
	}
	p := strings.TrimSpace(configuredPlatform)
	if p == "auto" {
		return remotePlatform, nil
	}
	if p != remotePlatform {
		return "", fmt.Errorf(
			"architecture mismatch: DEPLOY_PLATFORM is %q, but remote server (%s) requires %q; set DEPLOY_PLATFORM=auto or %q",
			p, strings.TrimSpace(remoteUname), remotePlatform, remotePlatform,
		)
	}
	return p, nil
}

// ExpandHomePath expands a leading "~/" against the current user's home directory.
func ExpandHomePath(path string) (string, error) {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if path == "~" {
			return home, nil
		}
		return filepath.Join(home, path[2:]), nil
	}
	return path, nil
}

func parseAliases(raw, primaryDomain string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		alias := strings.ToLower(strings.TrimSpace(part))
		if alias == "" {
			continue
		}
		if !domainRegex.MatchString(alias) {
			return nil, fmt.Errorf("invalid domain in DEPLOY_DOMAIN_ALIASES: %q", alias)
		}
		if alias == primaryDomain {
			return nil, fmt.Errorf("DEPLOY_DOMAIN_ALIASES cannot repeat primary DEPLOY_DOMAIN %q", primaryDomain)
		}
		if !seen[alias] {
			seen[alias] = true
			out = append(out, alias)
		}
	}
	return out, nil
}

func parseBuildArgNames(raw string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		name := strings.TrimSpace(part)
		if name == "" {
			continue
		}
		if !buildArgNameReg.MatchString(name) {
			return nil, fmt.Errorf("invalid variable name %q in DEPLOY_BUILD_ARGS", name)
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out, nil
}

func parseBool(name, raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1", "yes":
		return true, nil
	case "false", "0", "no":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean for %s: %q (expected true or false)", name, raw)
	}
}

func parsePort(name, raw string, minPort int) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < minPort || n > 65535 {
		return 0, fmt.Errorf("invalid port for %s: %q (must be an integer between %d and 65535)", name, raw, minPort)
	}
	return n, nil
}

func parsePositiveInt(name, raw string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 1 {
		return 0, fmt.Errorf("invalid value for %s: %q (must be an integer >= 1)", name, raw)
	}
	return n, nil
}

func parseNonNegativeInt(name, raw string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid value for %s: %q (must be an integer >= 0)", name, raw)
	}
	return n, nil
}

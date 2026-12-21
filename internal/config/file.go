package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// EnvFilePrefix is the name prefix of every env file: .env.deploy.<env>.
const EnvFilePrefix = ".env.deploy."

// File is a loaded env file.
type File struct {
	Path     string
	Config   *Config
	AppEnv   map[string]string // non-DEPLOY_* keys, merged into the server's shared/.env
	Warnings []string
}

// ResolvePath picks the env file to load:
//   - explicit (the --config flag), as given;
//   - otherwise .env.deploy.<env> in projectDir;
//   - otherwise the only .env.deploy.<name> file in projectDir, if there is exactly one.
func ResolvePath(projectDir, env, explicit string) (string, error) {
	switch {
	case explicit != "" && env != "":
		return "", errors.New("use either -e/--env or --config, not both")
	case explicit != "":
		if !filepath.IsAbs(explicit) {
			explicit = filepath.Join(projectDir, explicit)
		}
		return explicit, nil
	case env != "":
		if !environmentRegex.MatchString(env) || env == "example" {
			return "", fmt.Errorf("invalid environment name %q: use letters, digits, '-' or '_', e.g. production", env)
		}
		return filepath.Join(projectDir, EnvFilePrefix+env), nil
	}

	envs, err := Environments(projectDir)
	if err != nil {
		return "", err
	}
	switch len(envs) {
	case 0:
		return "", fmt.Errorf("no %s<env> file in %s: run `local-deploy setup <app>` and copy %sexample to %sproduction",
			EnvFilePrefix, projectDir, EnvFilePrefix, EnvFilePrefix)
	case 1:
		return filepath.Join(projectDir, EnvFilePrefix+envs[0]), nil
	default:
		return "", fmt.Errorf("several environments found (%s): choose one with -e <env>", strings.Join(envs, ", "))
	}
}

// Environments lists the <env> names of the .env.deploy.<env> files in projectDir, sorted,
// excluding the committed .env.deploy.example template.
func Environments(projectDir string) ([]string, error) {
	matches, err := filepath.Glob(filepath.Join(projectDir, EnvFilePrefix+"*"))
	if err != nil {
		return nil, err
	}
	var envs []string
	for _, m := range matches {
		name := strings.TrimPrefix(filepath.Base(m), EnvFilePrefix)
		if environmentRegex.MatchString(name) && name != "example" {
			envs = append(envs, name)
		}
	}
	slices.Sort(envs)
	return envs, nil
}

// Load reads and validates the env file at path, then applies opts.SSHConfigFile. It
// refuses files that git tracks or would pick up (they expose server details and
// credentials), and *.example templates.
func Load(ctx context.Context, path string, opts Options) (*File, error) {
	if strings.HasSuffix(path, ".example") {
		return nil, fmt.Errorf("%s is the committed template with placeholders: copy it to %sproduction (or another environment) and edit that",
			filepath.Base(path), EnvFilePrefix)
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("env file: %w", err)
	}
	if err := checkNotCommittable(ctx, path); err != nil {
		return nil, err
	}
	values, err := ParseEnvFile(path)
	if err != nil {
		return nil, err
	}
	cfg, appEnv, err := Parse(values, opts)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Base(path), err)
	}

	f := &File{Path: path, Config: cfg, AppEnv: appEnv}
	warning, err := applySSHConfig(cfg, opts.SSHConfigFile)
	if err != nil {
		return nil, err
	}
	if warning != "" {
		f.Warnings = append(f.Warnings, warning)
	}
	if info.Mode().Perm()&0o077 != 0 {
		if held := secretsIn(values); len(held) > 0 {
			f.Warnings = append(f.Warnings, fmt.Sprintf("%s holds %s but other users can read it; run: chmod 600 %s",
				filepath.Base(path), strings.Join(held, ", "), path))
		}
	}
	return f, nil
}

func secretsIn(values map[string]string) []string {
	var held []string
	for _, key := range SecretKeys() {
		if strings.TrimSpace(values[key]) != "" {
			held = append(held, key)
		}
	}
	return held
}

// Load refuses env files that could end up in git. The cli turns these into hints.
var (
	ErrEnvFileTracked    = errors.New("git tracks it")
	ErrEnvFileNotIgnored = errors.New("git does not ignore it")
)

// checkNotCommittable fails if path is tracked by git, or inside a work tree without being
// ignored. Paths outside a work tree, or machines without git, pass.
func checkNotCommittable(ctx context.Context, path string) error {
	if _, err := exec.LookPath("git"); err != nil {
		return nil
	}
	dir, name := filepath.Split(path)
	git := func(args ...string) error {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		return cmd.Run()
	}
	if err := git("rev-parse", "--is-inside-work-tree"); err != nil {
		return nil
	}
	if err := git("ls-files", "--error-unmatch", "--", name); err == nil {
		return fmt.Errorf("refusing to use %s: %w, so its server details and credentials are in the repository history", path, ErrEnvFileTracked)
	}
	err := git("check-ignore", "-q", "--", name)
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return fmt.Errorf("refusing to use %s: %w, so `git add .` would commit it", path, ErrEnvFileNotIgnored)
	}
	if err != nil {
		return fmt.Errorf("check whether git ignores %s: %w", path, err)
	}
	return nil
}

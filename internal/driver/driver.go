// Package driver defines how local-deploy learns about an application framework.
//
// A Driver is mostly data: defaults, a rollback policy, the build-arg prefixes it forwards,
// the runtime keys it requires, host paths it needs, nginx templates and scaffold files.
// Behaviour beyond that is expressed through a few optional, pure Hooks. Drivers never run
// remote commands; the deploy engine does that on their behalf, which keeps contributions
// safe to review.
//
// This package depends only on the standard library so it can later become a public API.
// Every driver must pass the conformance suite in package drivertest.
package driver

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"
	"time"
)

// Driver describes one application framework, for example Laravel.
type Driver struct {
	// Name is the DEPLOY_APP value and CLI identifier, e.g. "laravel" ([a-z0-9-]).
	Name        string
	Description string

	Defaults Defaults
	Rollback RollbackPolicy

	// BuildArgPrefixes select env keys passed to `docker build` as --build-arg, e.g. "VITE_".
	// Every selected key needs a matching ARG in the Dockerfile.
	BuildArgPrefixes []string
	// RequiredEnv lists runtime keys that must be set and non-empty, e.g. "APP_KEY".
	RequiredEnv []string
	// Paths are created on the host before the app starts, owned by the container user.
	Paths []Path

	// Templates holds the nginx templates upstream.conf.tmpl, site_http.conf.tmpl and
	// site_ssl.conf.tmpl. Projects can override any of them in .deploy/nginx/.
	Templates fs.FS
	// Scaffold holds the files `local-deploy setup` writes into a project: at least
	// Dockerfile, docker-compose.deploy.yml and .env.deploy.example.
	Scaffold fs.FS

	Hooks Hooks
}

// Defaults are the driver's values for settings the env file leaves unset.
type Defaults struct {
	ContainerPort     int
	ContainerUID      int
	ContainerGID      int
	HealthPath        string
	ClientMaxBodySize string // nginx size, e.g. "50m"
	StopGracePeriod   time.Duration
	// ReleaseCommand runs once per release in a one-off container of the new image, after
	// backing services start and before the new slot does; typically database migrations.
	// A failure stops the deploy with the live release untouched. Empty means none.
	ReleaseCommand string
}

// RollbackMode says whether `rollback` may switch traffic back to the previous release.
type RollbackMode int

const (
	// RollbackAllowed suits stateless apps. Users can still opt out with DEPLOY_DISABLE_ROLLBACK=true.
	RollbackAllowed RollbackMode = iota
	// RollbackGuarded is blocked unless DEPLOY_DISABLE_ROLLBACK=false, --force is passed,
	// and the user confirms a migration warning.
	RollbackGuarded
	// RollbackForbidden is never allowed; users fix forward with a new deploy.
	RollbackForbidden
)

func (m RollbackMode) String() string {
	switch m {
	case RollbackAllowed:
		return "allowed"
	case RollbackGuarded:
		return "guarded"
	case RollbackForbidden:
		return "forbidden"
	default:
		return fmt.Sprintf("RollbackMode(%d)", int(m))
	}
}

// RollbackPolicy is a driver's rollback rule and the reason shown when it blocks a rollback.
type RollbackPolicy struct {
	Mode   RollbackMode
	Reason string // required unless Mode is RollbackAllowed
}

// Hooks are optional extension points. Each receives narrow inputs and must not do I/O
// beyond what its documentation allows.
type Hooks struct {
	// ExtraBuildArgs computes build args (e.g. COMMIT_SHA) for ARGs the Dockerfile declares.
	// It may read the project directory, for example to ask git for the commit.
	ExtraBuildArgs func(ctx context.Context, in BuildInput) (map[string]string, error)
	// Validate checks framework-specific rules on the runtime env and returns warnings,
	// or an error to stop the deploy.
	Validate func(env map[string]string) (warnings []string, err error)
	// MergeEnv adjusts the merged server env in place (e.g. keeps a rotated APP_KEY in
	// APP_PREVIOUS_KEYS) and returns notes for the user. It must not delete keys.
	MergeEnv func(previous, merged map[string]string) (notes []string)
}

// BuildInput is what ExtraBuildArgs may look at.
type BuildInput struct {
	ProjectDir   string
	Env          map[string]string // runtime env from the env file
	DeclaredArgs map[string]bool   // ARG names declared in the Dockerfile
}

// PathKind is the type of a host path.
type PathKind int

const (
	Dir PathKind = iota
	File
)

func (k PathKind) String() string {
	if k == File {
		return "file"
	}
	return "dir"
}

// Path is a host path relative to the site directory, under data/, that must exist before
// the app starts. It is owned by the container user (DEPLOY_CONTAINER_UID/GID). Ownership is
// set on the path itself only, never recursively, so list parent directories explicitly
// when the container must write into them.
type Path struct {
	Rel  string // e.g. "data/storage/logs"
	Kind PathKind
	Mode fs.FileMode // e.g. 0o775
}

// Validate reports whether p is a clean relative path under data/ with a usable mode.
func (p Path) Validate() error {
	switch {
	case p.Rel == "" || path.IsAbs(p.Rel) || path.Clean(p.Rel) != p.Rel || strings.Contains(p.Rel, "\\"):
		return fmt.Errorf("path %q must be a clean, relative slash path", p.Rel)
	case !strings.HasPrefix(p.Rel, "data/") || slices.Contains(strings.Split(p.Rel, "/"), ".."):
		return fmt.Errorf("path %q must be inside data/", p.Rel)
	case p.Kind != Dir && p.Kind != File:
		return fmt.Errorf("path %q has an unknown kind %d", p.Rel, p.Kind)
	case p.Mode == 0 || p.Mode&^fs.ModePerm != 0:
		return fmt.Errorf("path %q needs permission bits only, such as 0o775 (got %v)", p.Rel, p.Mode)
	}
	return nil
}

// MustSub returns fs.Sub(fsys, dir) and panics if dir is invalid. It is meant for
// package-level driver variables built from embed.FS.
func MustSub(fsys fs.FS, dir string) fs.FS {
	sub, err := fs.Sub(fsys, dir)
	if err != nil {
		panic(err)
	}
	return sub
}

// BuildArgs returns the --build-arg values for a build: env keys matching BuildArgPrefixes,
// the extra keys listed in DEPLOY_BUILD_ARGS, and the ExtraBuildArgs hook's values. Every
// prefixed or extra key must have a matching Dockerfile ARG, so a value is never silently
// dropped; hook values are kept only for declared ARGs. Warnings flag names that look secret.
func (d *Driver) BuildArgs(ctx context.Context, projectDir string, env map[string]string, extra []string, dockerfile string) (map[string]string, []string, error) {
	declared := ParseDockerfileArgs(dockerfile)
	args := map[string]string{}
	for k, v := range env {
		if slices.ContainsFunc(d.BuildArgPrefixes, func(p string) bool { return strings.HasPrefix(k, p) }) {
			args[k] = v
		}
	}
	var undefined []string
	for _, k := range extra {
		v, ok := env[k]
		if !ok {
			undefined = append(undefined, k)
			continue
		}
		args[k] = v
	}
	if len(undefined) > 0 {
		return nil, nil, fmt.Errorf("DEPLOY_BUILD_ARGS lists keys that the env file does not set: %s", strings.Join(undefined, ", "))
	}

	var undeclared []string
	for _, k := range slices.Sorted(maps.Keys(args)) {
		if !declared[k] {
			undeclared = append(undeclared, k)
		}
	}
	if len(undeclared) > 0 {
		return nil, nil, fmt.Errorf("the Dockerfile has no ARG for build arg(s) %s, so docker would ignore them: add `ARG <name>` to the build stage",
			strings.Join(undeclared, ", "))
	}

	if d.Hooks.ExtraBuildArgs != nil {
		computed, err := d.Hooks.ExtraBuildArgs(ctx, BuildInput{ProjectDir: projectDir, Env: env, DeclaredArgs: declared})
		if err != nil {
			return nil, nil, fmt.Errorf("%s driver build args: %w", d.Name, err)
		}
		for k, v := range computed {
			if _, set := args[k]; !set && declared[k] {
				args[k] = v
			}
		}
	}

	var warnings []string
	for _, k := range slices.Sorted(maps.Keys(args)) {
		if upper := strings.ToUpper(k); strings.Contains(upper, "SECRET") || strings.Contains(upper, "PRIVATE") || strings.Contains(upper, "PASSWORD") {
			warnings = append(warnings, fmt.Sprintf("build arg %s is baked into the image (and into public assets for frontend builds); make sure it is not a secret", k))
		}
	}
	return args, warnings, nil
}

// Validate checks RequiredEnv and runs the Validate hook. env is the app's runtime env:
// the env file merged into the server's shared/.env.
func (d *Driver) Validate(env map[string]string) ([]string, error) {
	var missing []string
	for _, k := range d.RequiredEnv {
		if strings.TrimSpace(env[k]) == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("%s apps need these keys, in the env file or the server's shared/.env: %s", d.Name, strings.Join(missing, ", "))
	}
	if d.Hooks.Validate == nil {
		return nil, nil
	}
	return d.Hooks.Validate(env)
}

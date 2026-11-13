package drivers

import (
	"context"
	"fmt"
	"io/fs"
	"sort"
	"sync"

	"github.com/geneowak/local-deploy/internal/config"
)

// RollbackMode defines how a driver treats the `rollback` command with respect to database migrations.
type RollbackMode int

const (
	// RollbackAllowed permits zero-downtime slot rollback unless DEPLOY_DISABLE_ROLLBACK=true is set.
	RollbackAllowed RollbackMode = iota
	// RollbackGuarded blocks rollback by default (DEPLOY_DISABLE_ROLLBACK=true) and requires both
	// DEPLOY_DISABLE_ROLLBACK=false and --force (which triggers an interactive migration warning prompt).
	RollbackGuarded
	// RollbackForbidden unconditionally blocks rollback (even with --force) and directs users to deploy forward.
	RollbackForbidden
)

// RollbackDecision describes whether rollback may proceed and what interactive confirmation is required.
type RollbackDecision struct {
	RequiresStandardConfirm         bool
	RequiresMigrationWarningConfirm bool
	MigrationWarningMessage         string
}

// RemoteRunner abstracts SSH command execution needed by AppDriver.PrepareServer so drivers
// remain decoupled from concrete SSH transport types and trivial to unit-test with mocks.
type RemoteRunner interface {
	Run(ctx context.Context, command string) (string, error)
	RunSudo(ctx context.Context, command string) (string, error)
}

// AppDriver encapsulates framework-specific defaults, build-arg rules, .env hooks,
// host Nginx templates, rollback policies, and server preparation steps.
type AppDriver interface {
	Name() string
	Description() string
	Defaults() config.DriverDefaults
	RollbackPolicy() (mode RollbackMode, reason string)
	ProxyTemplates(webserver string) (fs.FS, error)
	ExtractBuildArgs(appEnv map[string]string, extraBuildArgs []string, dockerfileContent string) (args map[string]string, warnings []string, err error)
	ValidateConfig(cfg *config.Config, appEnv map[string]string, projectDir string) ([]string, error)
	OnEnvMerge(existing, incoming map[string]string) (merged map[string]string, notes []string)
	PrepareServer(ctx context.Context, runner RemoteRunner, cfg *config.Config, appEnv map[string]string, composePaths []string) error
	ExampleFS() fs.FS
}

// EvaluateRollback enforces the driver's migration-safety rollback policy against Config.
func EvaluateRollback(d AppDriver, cfg *config.Config) (RollbackDecision, error) {
	mode, reason := d.RollbackPolicy()

	switch mode {
	case RollbackForbidden:
		if reason == "" {
			reason = fmt.Sprintf(
				"rollback is disabled for %q applications because database migrations run automatically and rolling back can break schema compatibility; fix forward by running `local-deploy %s deploy`",
				d.Name(), d.Name(),
			)
		}
		return RollbackDecision{}, fmt.Errorf("rollback blocked: %s", reason)

	case RollbackGuarded:
		if cfg.DisableRollback {
			return RollbackDecision{}, fmt.Errorf(
				"rollback blocked for %q by default (%s); to roll back an app that does NOT run incompatible migrations, set DEPLOY_DISABLE_ROLLBACK=false in your deploy env file and pass --force, or deploy forward with `local-deploy %s deploy`",
				d.Name(), reason, d.Name(),
			)
		}
		if !cfg.Force {
			return RollbackDecision{}, fmt.Errorf(
				"rollback for %q with DEPLOY_DISABLE_ROLLBACK=false also requires --force to acknowledge database migration risks",
				d.Name(),
			)
		}
		return RollbackDecision{
			RequiresMigrationWarningConfirm: true,
			MigrationWarningMessage: fmt.Sprintf(
				"WARNING: If this %s application runs database migrations on startup, rolling back to an older image may break the application or corrupt data. Proceed anyway?",
				d.Name(),
			),
		}, nil

	case RollbackAllowed:
		if cfg.DisableRollback {
			return RollbackDecision{}, fmt.Errorf(
				"rollback is disabled via DEPLOY_DISABLE_ROLLBACK=true; deploy forward with `local-deploy %s deploy`",
				d.Name(),
			)
		}
		return RollbackDecision{
			RequiresStandardConfirm: !cfg.Force,
		}, nil

	default:
		return RollbackDecision{}, fmt.Errorf("unknown rollback policy mode %d", mode)
	}
}

var (
	registryMu sync.RWMutex
	registry   = map[string]AppDriver{}
)

// Register adds an AppDriver to the global driver registry. Panics on duplicate registration.
func Register(d AppDriver) {
	registryMu.Lock()
	defer registryMu.Unlock()
	name := d.Name()
	if _, exists := registry[name]; exists {
		panic(fmt.Sprintf("duplicate AppDriver registration: %q", name))
	}
	registry[name] = d
}

// Get looks up a registered AppDriver by name.
func Get(name string) (AppDriver, bool) {
	registryMu.RLock()
	defer registryMu.RUnlock()
	d, ok := registry[name]
	return d, ok
}

// All returns all registered AppDrivers sorted deterministically by Name().
func All() []AppDriver {
	registryMu.RLock()
	defer registryMu.RUnlock()
	names := make([]string, 0, len(registry))
	for name := range registry {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]AppDriver, 0, len(names))
	for _, name := range names {
		out = append(out, registry[name])
	}
	return out
}

package deploy

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"time"

	"github.com/geneowak/local-deploy/internal/ci"
	"github.com/geneowak/local-deploy/internal/helper"
	"github.com/geneowak/local-deploy/internal/ui"
)

// authorizedKeys is the deploy user's authorized_keys. SSH sessions start in the user's
// home directory, so the relative path resolves there.
const authorizedKeys = ".ssh/authorized_keys"

// keysLockWait bounds the wait for another site's `ci` command on the same host.
const keysLockWait = 30 * time.Second

// CIReadiness is what `ci setup` learns about the site before it creates anything.
type CIReadiness struct {
	State *State
	// Privilege is how CI deploys will run their root actions: "helper", "sudo-nopasswd" or
	// "sudo" (CI then needs DEPLOY_SUDO_PASSWORD).
	Privilege string
	// BuildArgs are the app variables the image build reads; the CI config keeps them.
	BuildArgs []string
	// Platform is the image platform, such as "linux/arm64": a runner of the same
	// architecture builds natively.
	Platform string
}

// CIReady checks that the site can be deployed from CI (PLAN-V2 §8.5): a release is live,
// so the server holds the runtime env, and privileged actions work in the configured mode.
func CIReady(ctx context.Context, d Deps, s Site) (*CIReadiness, error) {
	st, err := loadSite(ctx, d.Host, s)
	if err != nil {
		return nil, err
	}
	if st.Status != StatusActive {
		return nil, mark(ErrPreflight, ui.WithHint(fmt.Errorf("%s has no live release (status %s)", s.Config.Domain, st.Status),
			"deploy once from your machine first: the server then holds the app's runtime env, which CI deploys reuse"))
	}
	mode, err := d.Host.PrivilegeMode(ctx)
	if err != nil {
		return nil, mark(ErrPreflight, err)
	}
	if _, err := d.Host.Privileged(ctx, helper.Version, nil, nil); err != nil {
		return nil, mark(ErrPreflight, fmt.Errorf("check privileged actions (%s): %w", mode, err))
	}
	dockerfile, err := os.ReadFile(filepath.Join(s.Project, filepath.FromSlash(s.Config.Dockerfile)))
	if err != nil {
		return nil, mark(ErrPreflight, fmt.Errorf("read Dockerfile: %w", err))
	}
	args, _, err := s.Driver.BuildArgs(ctx, s.Project, s.AppEnv, s.Config.BuildArgs, string(dockerfile))
	if err != nil {
		return nil, mark(ErrPreflight, err)
	}
	platform, err := buildPlatform(ctx, d.Host, s.Config.Platform)
	if err != nil {
		return nil, mark(ErrPreflight, err)
	}
	return &CIReadiness{State: st, Privilege: mode, BuildArgs: slices.Sorted(maps.Keys(args)), Platform: platform}, nil
}

// CIKey is a deploy key that InstallCIKey created.
type CIKey struct {
	ci.Key
	PrivateKey []byte   // OpenSSH format; shown or stored once, never written to disk
	Line       string   // its authorized_keys line
	Removed    []ci.Key // the site's older keys, when replacing them
}

// InstallCIKey creates a deploy key for the site and adds it to the deploy user's
// authorized_keys, restricted to tunnels to the site's health ports. With replace, the
// site's other CI keys are removed in the same write (`ci rotate`).
func InstallCIKey(ctx context.Context, d Deps, s Site, st *State, replace bool) (*CIKey, error) {
	priv, line, err := ci.NewKey(s.Config.Domain, d.Now(), st.BluePort, st.GreenPort)
	if err != nil {
		return nil, fmt.Errorf("create the deploy key: %w", err)
	}
	key := &CIKey{Key: ci.Installed([]byte(line), s.Config.Domain)[0], PrivateKey: priv, Line: line}
	err = editAuthorizedKeys(ctx, d, s, func(content []byte) []byte {
		if replace {
			content, key.Removed = ci.Remove(content, s.Config.Domain, func(ci.Key) bool { return true })
		}
		if len(content) > 0 && content[len(content)-1] != '\n' {
			content = append(content, '\n')
		}
		return append(content, line+"\n"...)
	})
	if err != nil {
		return nil, err
	}
	d.Console.Successf("Added a CI deploy key for %s to %s@%s:~/%s", s.Config.Domain, s.Config.User, s.Config.Host, authorizedKeys)
	return key, nil
}

// CIKeys returns the site's CI keys in the deploy user's authorized_keys.
func CIKeys(ctx context.Context, d Deps, s Site) ([]ci.Key, error) {
	content, err := d.Host.ReadFile(ctx, authorizedKeys)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return ci.Installed(content, s.Config.Domain), nil
}

// RevokeCIKeys removes the site's CI keys created on date (yyyy-mm-dd), or all of them when
// date is "", and returns the keys it removed.
func RevokeCIKeys(ctx context.Context, d Deps, s Site, date string) ([]ci.Key, error) {
	var removed []ci.Key
	err := editAuthorizedKeys(ctx, d, s, func(content []byte) []byte {
		content, removed = ci.Remove(content, s.Config.Domain, func(k ci.Key) bool { return date == "" || k.Date == date })
		return content
	})
	if err != nil {
		return nil, err
	}
	if len(removed) == 0 {
		return nil, ui.WithHint(fmt.Errorf("no CI key of %s matches", s.Config.Domain), "run `local-deploy ci list` to see the installed keys")
	}
	return removed, nil
}

// editAuthorizedKeys replaces authorized_keys with edit(content), holding a host-wide lock
// so that `ci` commands of two sites cannot drop each other's keys. The file is written
// atomically with mode 0600, in a ~/.ssh created with mode 0700.
func editAuthorizedKeys(ctx context.Context, d Deps, s Site, edit func([]byte) []byte) error {
	held, err := d.Host.Lock(ctx, path.Join(s.Config.DeployPath, ".authorized_keys.lock"), keysLockWait)
	if err != nil {
		return fmt.Errorf("take the host's authorized_keys lock: %w", err)
	}
	defer held.Release()
	content, err := d.Host.ReadFile(ctx, authorizedKeys)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return d.Host.WriteFile(ctx, authorizedKeys, edit(content), 0o600)
}

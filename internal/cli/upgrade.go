package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/mod/semver"

	"github.com/geneowak/local-deploy/internal/deploy"
	"github.com/geneowak/local-deploy/internal/selfupdate"
	"github.com/geneowak/local-deploy/internal/ui"
)

// noUpdateCheckEnv turns the notice about new versions off.
const noUpdateCheckEnv = "LOCAL_DEPLOY_NO_UPDATE_CHECK"

// wantsNotice reports whether this command may mention a new version: only to a person at a
// terminal, and only for a binary that upgrade can replace.
func (inv *invocation) wantsNotice() bool {
	if inv.Updates == nil || inv.Updates.Build.Source == selfupdate.Checkout {
		return false
	}
	if off, _ := inv.LookupEnv(noUpdateCheckEnv); off != "" {
		return false
	}
	return inv.started && inv.ErrTerminal && !inv.noTTY && inv.ci == "" && inv.output == "text" &&
		inv.command != "upgrade" && !strings.HasPrefix(inv.command, "__") && !strings.HasPrefix(inv.command, "completion")
}

// checkForUpdate looks for a new version, at most once a day, while the command runs. The
// command never waits for it: a check that is still running when the command ends is lost,
// and the next command starts another.
func (inv *invocation) checkForUpdate(ctx context.Context) {
	if !inv.wantsNotice() {
		return
	}
	if _, fresh := inv.Updates.Cached(); !fresh {
		go func() { _, _ = inv.Updates.Refresh(ctx) }() // the notice reads what this caches
	}
}

// noticeUpdate mentions a newer version that this check or an earlier one found.
func (inv *invocation) noticeUpdate() {
	if !inv.wantsNotice() {
		return
	}
	if latest, _ := inv.Updates.Cached(); inv.Updates.Newer(latest) {
		fmt.Fprintf(inv.Err, "\n%s\nRun `local-deploy upgrade`. Changes: %s\n", inv.newVersion(latest), inv.Updates.Changes(latest))
	}
}

func (inv *invocation) newVersion(latest string) string {
	current := inv.Updates.Build.Version
	if selfupdate.Development(latest) {
		return fmt.Sprintf("local-deploy has newer commits: %s (you have %s).", latest, current)
	}
	return fmt.Sprintf("A new version of local-deploy is available: %s (you have %s).", latest, current)
}

func (inv *invocation) upgradeCmd() *cobra.Command {
	var checkOnly bool
	c := &cobra.Command{
		Use:     "upgrade [version]",
		Aliases: []string{"update"},
		Short:   "Replace this program with the newest version",
		Long: `Replace this program with the newest version, or with the one given: a release such as
v0.1.0, also an older one, or main for the newest commit (needs Go).

A binary from a release is replaced by a download checked against the release's checksums;
one from ` + "`go install`" + ` is reinstalled with Go. Servers and CI workflows are not touched.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			if inv.Updates.Build.Source == selfupdate.Checkout {
				return deploy.Refused(ui.WithHint(errors.New("this local-deploy was built from a working copy, which may hold unpublished changes"),
					"run `git pull && go install .` there, or `go install "+selfupdate.Module+"@latest` for the published version"))
			}
			if len(args) == 0 {
				return inv.upgradeToLatest(c.Context(), checkOnly)
			}
			if checkOnly {
				return usageError{errors.New("--check looks for the newest version, so it takes no version")}
			}
			return inv.upgradeTo(c.Context(), args[0])
		},
	}
	c.Flags().BoolVar(&checkOnly, "check", false, "only say whether there is a newer version")
	return c
}

func (inv *invocation) upgradeToLatest(ctx context.Context, checkOnly bool) error {
	latest, err := inv.Updates.Refresh(ctx)
	if err != nil {
		return upgradeHint(err)
	}
	if !inv.Updates.Newer(latest) {
		fmt.Fprintf(inv.Out, "local-deploy %s is up to date.\n", inv.Updates.Build.Version)
		return nil
	}
	if checkOnly {
		fmt.Fprintf(inv.Out, "%s\nChanges: %s\n", inv.newVersion(latest), inv.Updates.Changes(latest))
		return nil
	}
	return inv.install(ctx, latest)
}

func (inv *invocation) upgradeTo(ctx context.Context, version string) error {
	if version == "main" {
		var err error
		if version, err = inv.Updates.Resolve(ctx, version); err != nil {
			return upgradeHint(err)
		}
	}
	if !semver.IsValid(version) || semver.Canonical(version) != version { // v1 is valid but names no release
		return usageError{fmt.Errorf("%q is not a version: pass one such as v0.1.0, or main", version)}
	}
	if version == inv.Updates.Build.Version {
		fmt.Fprintf(inv.Out, "local-deploy is already %s.\n", version)
		return nil
	}
	return inv.install(ctx, version)
}

func (inv *invocation) install(ctx context.Context, version string) error {
	inv.con.Stepf("Installing local-deploy %s", version)
	if err := inv.Updates.Install(ctx, version); err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return ui.WithHint(err, fmt.Sprintf("run `sudo %s upgrade %s`", inv.Updates.Executable, version))
		}
		return upgradeHint(err)
	}
	fmt.Fprintf(inv.Out, "local-deploy is now %s (was %s). Changes: %s\n", version, inv.Updates.Build.Version, inv.Updates.Changes(version))
	fmt.Fprintln(inv.Out, "If deploys now ask for the sudo password, run `local-deploy init` again: it updates the helper on the server.")
	return nil
}

func upgradeHint(err error) error {
	if errors.Is(err, selfupdate.ErrNoGo) {
		return ui.WithHint(err, "install Go, or download a release from "+selfupdate.Repository+"/releases")
	}
	return err
}

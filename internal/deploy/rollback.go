package deploy

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/geneowak/local-deploy/internal/driver"
	"github.com/geneowak/local-deploy/internal/ui"
)

// RollbackDecision is the outcome of EvaluateRollback: a permitted rollback and the
// confirmation it needs.
type RollbackDecision struct {
	ConfirmStandard  bool   // a plain "roll back?" prompt (skipped with --force)
	ConfirmMigration bool   // the migration-risk prompt, which --force does not skip
	MigrationWarning string // shown before the migration-risk prompt

	evaluated bool
}

// EvaluateRollback applies the driver's rollback policy, DEPLOY_DISABLE_ROLLBACK and
// --force. The cli calls it before connecting, so a refused rollback fails fast.
func EvaluateRollback(d *driver.Driver, disabled, force bool) (RollbackDecision, error) {
	switch d.Rollback.Mode {
	case driver.RollbackForbidden:
		return RollbackDecision{}, Refused(ui.WithHint(
			fmt.Errorf("rollback is not available for %s apps: %s", d.Name, d.Rollback.Reason),
			"deploy a fix forward instead"))
	case driver.RollbackGuarded:
		if disabled {
			return RollbackDecision{}, Refused(ui.WithHint(
				fmt.Errorf("rollback is off by default for %s apps: %s", d.Name, d.Rollback.Reason),
				"if every release works with the previous release's database schema, set DEPLOY_DISABLE_ROLLBACK=false and pass --force; otherwise deploy a fix forward"))
		}
		if !force {
			return RollbackDecision{}, Refused(ui.WithHint(
				errors.New("rollback with DEPLOY_DISABLE_ROLLBACK=false needs --force"),
				"--force acknowledges the database migration risk"))
		}
		return RollbackDecision{
			ConfirmMigration: true,
			MigrationWarning: fmt.Sprintf("If this %s app migrated its database on start, the previous release may fail or corrupt data.", d.Name),
			evaluated:        true,
		}, nil
	case driver.RollbackAllowed:
		if disabled {
			return RollbackDecision{}, Refused(ui.WithHint(
				errors.New("rollback is disabled by DEPLOY_DISABLE_ROLLBACK=true"),
				"deploy a fix forward instead"))
		}
		return RollbackDecision{ConfirmStandard: !force, evaluated: true}, nil
	default:
		return RollbackDecision{}, fmt.Errorf("unknown rollback mode %v", d.Rollback.Mode)
	}
}

// Rollback moves traffic back to the previous release, which is still in the other slot.
// It starts that slot, waits until it is healthy, switches nginx, and points sidecars at
// the previous image. decision must come from EvaluateRollback. It returns the site's state
// afterwards.
func Rollback(ctx context.Context, d Deps, s Site, decision RollbackDecision) (*State, error) {
	con, cfg, h := d.Console, s.Config, d.Host
	if !decision.evaluated {
		return nil, errors.New("rollback: the rollback policy was not evaluated")
	}
	switch {
	case decision.ConfirmMigration:
		con.Warnf("%s", decision.MigrationWarning)
		ok, err := d.Prompt.Confirm("Roll back despite the database migration risk?")
		if errors.Is(err, ui.ErrNotInteractive) {
			return nil, ui.WithHint(err, "a guarded rollback must be confirmed at a terminal")
		}
		if err := answered(ok, err); err != nil {
			return nil, err
		}
	case decision.ConfirmStandard:
		if err := confirm(d, false, fmt.Sprintf("Roll %s on %s back to the previous release?", cfg.Domain, cfg.Host)); err != nil {
			return nil, err
		}
	}

	held, err := lock(ctx, d, s)
	if err != nil {
		return nil, err
	}
	defer held.Release()

	siteDir := s.dir()
	st, err := loadSite(ctx, h, s)
	if err != nil {
		return nil, err
	}
	if st.Status != StatusActive {
		return nil, mark(ErrPreflight, fmt.Errorf("%s has no active release to roll back", cfg.Domain))
	}
	if st.PreviousSlot == "" || st.PreviousImage == "" {
		return nil, mark(ErrPreflight, ui.WithHint(fmt.Errorf("%s has no previous release", cfg.Domain), "deploy forward instead"))
	}

	slot, image := st.PreviousSlot, st.PreviousImage
	port := st.Port(slot)
	slotCompose := siteCompose(siteDir, image, string(slot))

	con.Stepf("Starting %s (%s) on 127.0.0.1:%d", slot.Service(), image, port)
	if _, err := h.Run(ctx, slotCompose.String("up", "-d", "--no-deps", slot.Service())); err != nil {
		return nil, fmt.Errorf("start %s: %w", slot.Service(), err)
	}
	latency, err := PollHealth(ctx, h.DialTCP, healthOptions(cfg, port))
	if err != nil {
		_, _ = h.Run(context.WithoutCancel(ctx), slotCompose.String("stop", slot.Service())+" >/dev/null 2>&1")
		return nil, mark(ErrRelease, fmt.Errorf("the previous release is unhealthy; traffic was not moved: %w", err))
	}
	con.Successf("%s is healthy (%s)", slot.Service(), latency.Round(time.Millisecond))

	con.Stepf("Moving traffic back to %s (port %d)", slot, port)
	if err := d.Proxy.SwitchUpstream(ctx, s.proxySite(port, st.SSLEnabled)); err != nil {
		return nil, err
	}

	if len(st.Sidecars) > 0 {
		con.Stepf("Moving sidecars back to %s", image)
		if _, err := h.Run(ctx, siteCompose(siteDir, image, "sidecars").String("up", "-d")); err != nil {
			return nil, fmt.Errorf("update sidecars: %w", err)
		}
	}

	outSlot, outImage := st.ActiveSlot, st.ActiveImage
	st.ActiveSlot, st.ActiveImage = slot, image
	st.PreviousSlot, st.PreviousImage = outSlot, outImage
	st.Release, st.PreviousRelease = st.PreviousRelease, st.Release
	if err := SaveState(ctx, h, siteDir, st); err != nil {
		return nil, err
	}
	appendHistory(ctx, d, siteDir, HistoryEntry{Time: d.Now().UTC(), Action: "rollback", Image: image, Slot: slot, Origin: runBy(d.Origin)})
	if outSlot != "" && outSlot != slot {
		_, _ = h.Run(ctx, siteCompose(siteDir, outImage, string(outSlot)).String("stop", outSlot.Service())+" >/dev/null 2>&1")
	}
	con.Successf("%s is serving %s on %s again", cfg.Domain, image, slot)
	return st, nil
}

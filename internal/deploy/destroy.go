package deploy

import (
	"context"
	"fmt"
	"path"
	"strings"
)

// DestroyOptions are the command-line options of `destroy`.
type DestroyOptions struct {
	Force         bool   // skip typing the domain
	ConfirmDomain string // the domain, typed in advance; it must match
}

// Destroy takes the site offline, recoverably. It removes the site's containers, compose
// network, images and nginx site. It keeps Docker volumes, data/, shared/.env, the
// certificates and state.json (marked destroyed), so `deploy` brings the site back.
func Destroy(ctx context.Context, d Deps, s Site, opts DestroyOptions) error {
	con, cfg, h := d.Console, s.Config, d.Host
	warning := strings.Join([]string{
		fmt.Sprintf("This takes %s (%s) offline on %s.", cfg.Domain, s.Driver.Name, cfg.Host),
		"  Removed: containers, the compose network, the app's images and the nginx site.",
		"  Kept:    Docker volumes, data/, shared/.env, state.json and the TLS certificates.",
		"  `local-deploy deploy` restores the site; `local-deploy cleanup` deletes what is kept.",
	}, "\n")
	if err := confirmTyped(d, s, opts.Force, opts.ConfirmDomain, warning); err != nil {
		return err
	}

	held, err := lock(ctx, d, s)
	if err != nil {
		return err
	}
	defer held.Release()

	siteDir := s.dir()
	st, err := loadSite(ctx, h, s)
	if err != nil {
		return err
	}

	con.Stepf("Removing the containers of %s (volumes are kept)", cfg.Domain)
	down := fmt.Sprintf("if [ -f %s ]; then %s; fi && ids=$(docker ps -aq --filter label=com.docker.compose.project=%s) && if [ -n \"$ids\" ]; then docker rm -f $ids; fi",
		quote(path.Join(siteDir, "docker-compose.yml")),
		siteCompose(siteDir, "", allProfiles...).String("down", "--remove-orphans"),
		quote(cfg.SanitizedDomain))
	if _, err := h.Run(ctx, down); err != nil {
		return fmt.Errorf("remove containers: %w", err)
	}

	if images := appImages(ctx, h, cfg); len(images) > 0 {
		con.Stepf("Removing %d image(s)", len(images))
		quoted := make([]string, len(images))
		for i, img := range images {
			quoted[i] = quote(img)
		}
		if _, err := h.Run(ctx, "docker image rm -f "+strings.Join(quoted, " ")); err != nil {
			return fmt.Errorf("remove images: %w", err)
		}
	}

	con.Stepf("Removing the nginx site")
	if err := d.Proxy.RemoveSite(ctx, s.proxySite(0, false)); err != nil {
		return err
	}

	st.Status = StatusDestroyed
	st.ActiveSlot, st.ActiveImage, st.PreviousSlot, st.PreviousImage, st.Sidecars = "", "", "", "", nil
	st.Release, st.PreviousRelease = nil, nil
	if err := SaveState(ctx, h, siteDir, st); err != nil {
		return err
	}
	appendHistory(ctx, d, siteDir, HistoryEntry{Time: d.Now().UTC(), Action: "destroy", Origin: runBy(d.Origin)})
	con.Successf("%s is offline. Volumes, data/, shared/.env and certificates were kept.", cfg.Domain)
	return nil
}

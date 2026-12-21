package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/geneowak/local-deploy/internal/compose"
	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/docker"
	"github.com/geneowak/local-deploy/internal/driver"
	"github.com/geneowak/local-deploy/internal/ui"
)

// DeployOptions are the command-line options of `deploy`.
type DeployOptions struct {
	Force            bool // skip the confirmation
	SetupSSL         bool // run SSL after a successful deploy
	AllowPublicPorts bool // allow backing services to publish ports beyond 127.0.0.1
	Verbose          bool // stream `docker build` output
}

// release is one deploy in progress.
type release struct {
	d       Deps
	s       Site
	opts    DeployOptions
	project project
	image   string
	state   *State
	compose compose.TransformResult
	slot    Slot // the slot receiving this release
	lock    Lock
}

// Deploy builds the project's image locally, loads it on the host, starts it in the
// inactive slot and, once it is healthy, moves traffic to it.
//
// Until traffic moves, a failure removes the new slot and leaves the live release alone.
func Deploy(ctx context.Context, d Deps, s Site, opts DeployOptions) error {
	con, cfg := d.Console, s.Config

	con.Stepf("Validating project files")
	p, err := validateProject(ctx, con, s, opts.AllowPublicPorts)
	if err != nil {
		return err
	}
	if err := d.Docker.CheckDaemon(ctx); err != nil {
		return err
	}
	if err := confirm(d, opts.Force, fmt.Sprintf("Deploy %s to %s (%s)?", s.Driver.Name, cfg.Domain, cfg.Host)); err != nil {
		return err
	}

	held, err := lock(ctx, d, s)
	if err != nil {
		return err
	}
	defer held.Release()

	r := &release{d: d, s: s, opts: opts, project: p, lock: held}
	if err := r.build(ctx); err != nil {
		return err
	}
	if err := r.transfer(ctx); err != nil {
		return err
	}
	if err := r.prepare(ctx); err != nil {
		return err
	}
	if err := r.start(ctx); err != nil {
		return r.abort(ctx, err)
	}
	if err := r.cutover(ctx); err != nil {
		return r.abort(ctx, err)
	}
	return r.finalize(ctx)
}

// build builds the image for the host's platform.
func (r *release) build(ctx context.Context) error {
	con, cfg := r.d.Console, r.s.Config
	platform, err := buildPlatform(ctx, r.d.Host, cfg.Platform)
	if err != nil {
		return err
	}
	r.image = fmt.Sprintf("%s-app:%s", cfg.SanitizedDomain, r.d.Now().UTC().Format("20060102-150405"))
	con.Stepf("Building %s for %s", r.image, platform)
	var out io.Writer
	if r.opts.Verbose {
		out = con.Writer()
	}
	spec := docker.BuildSpec{
		ContextDir: r.s.Project,
		Dockerfile: cfg.Dockerfile,
		Platform:   platform,
		Tag:        r.image,
		BuildArgs:  r.project.buildArgs,
	}
	if err := r.d.Docker.Build(ctx, spec, out); err != nil {
		return err
	}
	con.Successf("Built %s", r.image)
	return nil
}

// transfer loads the image into the host's Docker daemon.
func (r *release) transfer(ctx context.Context) error {
	con, cfg := r.d.Console, r.s.Config
	con.Stepf("Sending %s to %s (%s)", r.image, cfg.Host, cfg.TransferMode)
	progress := ui.NewTransferReporter(con, "Sending "+r.image)
	var err error
	if cfg.TransferMode == "file" {
		err = docker.TransferImageFile(ctx, r.d.Docker, r.d.Host, r.image, path.Join(r.s.dir(), ".tmp-image.tar.gz"), 3, progress.Update)
	} else {
		err = docker.StreamImage(ctx, r.d.Docker, r.d.Host, r.image, progress.Update)
	}
	progress.Finish()
	if err != nil {
		return err
	}
	con.Successf("Loaded %s on the host", r.image)
	return nil
}

// prepare writes everything the new slot needs: state with ports, shared/.env, the
// server-side compose file and the driver's data paths. It also starts backing services.
func (r *release) prepare(ctx context.Context) error {
	con, cfg, h := r.d.Console, r.s.Config, r.d.Host
	siteDir := r.s.dir()

	st, err := LoadState(ctx, h, siteDir)
	if err != nil {
		return err
	}
	blue, green, err := AllocatePorts(ctx, h, cfg, st)
	if err != nil {
		return err
	}
	if st == nil {
		st = &State{
			AppType:         r.s.Driver.Name,
			WebServer:       cfg.WebServer,
			Status:          StatusInitialized,
			Domain:          cfg.Domain,
			DomainAliases:   cfg.DomainAliases,
			RedirectAliases: cfg.RedirectAliases,
			SanitizedDomain: cfg.SanitizedDomain,
		}
	}
	st.BluePort, st.GreenPort, st.ContainerPort = blue, green, cfg.ContainerPort
	r.state, r.slot = st, st.NextSlot()

	con.Stepf("Updating shared/.env")
	if err := syncSharedEnv(ctx, h, con, r.s); err != nil {
		return err
	}

	r.compose, err = compose.Transform(ctx, r.project.compose, compose.TransformOptions{
		ProjectName:      cfg.SanitizedDomain,
		BluePort:         blue,
		GreenPort:        green,
		ContainerPort:    cfg.ContainerPort,
		StopGracePeriod:  cfg.StopGracePeriod,
		AppEnv:           r.s.AppEnv,
		AllowPublicPorts: r.opts.AllowPublicPorts,
	})
	if err != nil {
		return err
	}
	if err := h.WriteFile(ctx, path.Join(siteDir, "docker-compose.yml"), r.compose.YAML, 0o644); err != nil {
		return err
	}
	if err := preparePaths(ctx, h, cfg, hostPaths(r.s.Driver, r.compose.BindMountPaths)); err != nil {
		return err
	}

	if len(r.compose.BackingServices) > 0 {
		con.Stepf("Starting backing services: %s", strings.Join(r.compose.BackingServices, ", "))
		if _, err := h.Run(ctx, siteCompose(siteDir, "").String("up", "-d")); err != nil {
			return fmt.Errorf("start backing services: %w", err)
		}
	}
	return nil
}

// start runs the new release in its slot and waits until it is healthy.
func (r *release) start(ctx context.Context) error {
	con, cfg, h := r.d.Console, r.s.Config, r.d.Host
	port := r.state.Port(r.slot)
	slotCompose := siteCompose(r.s.dir(), r.image, string(r.slot))

	con.Stepf("Starting %s on 127.0.0.1:%d", r.slot.Service(), port)
	if _, err := h.Run(ctx, slotCompose.String("up", "-d", "--force-recreate", r.slot.Service())); err != nil {
		return fmt.Errorf("start %s: %w", r.slot.Service(), err)
	}

	con.Stepf("Waiting for http://127.0.0.1:%d%s to answer 200", port, cfg.HealthPath)
	latency, err := PollHealth(ctx, h.DialTCP, healthOptions(cfg, port))
	if err != nil {
		return err
	}
	con.Successf("%s is healthy (%s)", r.slot.Service(), latency.Round(time.Millisecond))

	if cfg.PostStartCmd != "" {
		con.Stepf("Running DEPLOY_POST_START_CMD in %s", r.slot.Service())
		if _, err := h.Run(ctx, slotCompose.String("exec", "-T", r.slot.Service(), "sh", "-c", cfg.PostStartCmd)); err != nil {
			return fmt.Errorf("DEPLOY_POST_START_CMD: %w", err)
		}
	}
	return nil
}

// cutover moves traffic to the new slot. It writes the whole nginx site when the site is
// new, restored after destroy, or its domains changed; otherwise it swaps the upstream.
func (r *release) cutover(ctx context.Context) error {
	con, cfg, st := r.d.Console, r.s.Config, r.state
	port := st.Port(r.slot)
	// Without the lock another operation may be changing the site; do not switch traffic.
	if err := r.lock.Err(); err != nil {
		return err
	}
	con.Stepf("Moving traffic to %s (port %d)", r.slot, port)

	status, err := r.d.Proxy.Status(ctx, cfg.Domain, cfg.SanitizedDomain)
	if err != nil {
		return err
	}
	tls := st.SSLEnabled && status.CertExists
	site := r.s.proxySite(port, tls)
	domainsChanged := !slices.Equal(st.DomainAliases, cfg.DomainAliases) || st.RedirectAliases != cfg.RedirectAliases
	if !status.SiteConfigured || st.Status != StatusActive || domainsChanged {
		err = r.d.Proxy.ApplySite(ctx, site)
		st.SSLEnabled = tls
	} else {
		err = r.d.Proxy.SwitchUpstream(ctx, site)
	}
	if err != nil {
		return err
	}
	con.Successf("Traffic moved to %s (%s)", r.slot, r.image)
	return nil
}

// abort removes the failed slot after printing its last logs, and returns cause.
func (r *release) abort(ctx context.Context, cause error) error {
	ctx = context.WithoutCancel(ctx) // clean up even after Ctrl-C
	slotCompose := siteCompose(r.s.dir(), r.image, string(r.slot))
	if out, err := r.d.Host.Run(ctx, slotCompose.String("logs", "--tail", "100", r.slot.Service())+" 2>&1"); err == nil && strings.TrimSpace(out) != "" {
		r.d.Console.Errorf("Last logs of %s:\n%s", r.slot.Service(), strings.TrimSpace(out))
	}
	_, _ = r.d.Host.Run(ctx, slotCompose.String("rm", "-sf", r.slot.Service())+" >/dev/null 2>&1")
	return cause
}

// finalize records the release, updates sidecars, retires the previous slot, prunes old
// images and, if requested, enables HTTPS.
func (r *release) finalize(ctx context.Context) error {
	con, cfg, st, h := r.d.Console, r.s.Config, r.state, r.d.Host
	siteDir := r.s.dir()

	if len(r.compose.SidecarServices) > 0 {
		con.Stepf("Updating sidecars: %s", strings.Join(r.compose.SidecarServices, ", "))
		if _, err := h.Run(ctx, siteCompose(siteDir, r.image, "sidecars").String("up", "-d")); err != nil {
			return fmt.Errorf("update sidecars: %w", err)
		}
	}

	oldSlot, oldImage := st.ActiveSlot, st.ActiveImage
	st.Status = StatusActive
	st.DomainAliases, st.RedirectAliases = cfg.DomainAliases, cfg.RedirectAliases
	st.PreviousSlot, st.PreviousImage = oldSlot, oldImage
	st.ActiveSlot, st.ActiveImage = r.slot, r.image
	if err := SaveState(ctx, h, siteDir, st); err != nil {
		return err
	}

	if oldSlot != "" && oldSlot != r.slot {
		old := siteCompose(siteDir, oldImage, string(oldSlot))
		if rollbackEnabled(r.s.Driver, cfg) {
			con.Stepf("Stopping %s (kept for rollback)", oldSlot.Service())
			_, _ = h.Run(ctx, old.String("stop", oldSlot.Service()))
		} else {
			con.Stepf("Removing %s", oldSlot.Service())
			_, _ = h.Run(ctx, old.String("rm", "-sf", oldSlot.Service()))
		}
	}
	pruneImages(ctx, h, cfg, st.ActiveImage, st.PreviousImage)

	if r.opts.SetupSSL {
		if err := enableTLS(ctx, r.d, r.s, st); err != nil {
			return err
		}
	}
	con.Successf("%s is live on %s (%s)", cfg.Domain, r.slot, r.image)
	return nil
}

// syncSharedEnv merges the env file's app variables into the host's shared/.env. Keys
// that exist only on the host are kept; the driver's MergeEnv hook may adjust the result.
func syncSharedEnv(ctx context.Context, h Host, con *ui.Console, s Site) error {
	name := path.Join(s.dir(), "shared", ".env")
	existing := map[string]string{}
	raw, err := h.ReadFile(ctx, name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	default:
		if existing, err = config.ParseEnvBytes(raw); err != nil {
			return fmt.Errorf("parse the host's shared/.env: %w", err)
		}
	}

	merged := config.MergeServerEnv(existing, s.AppEnv, s.Driver.Hooks.MergeEnv)
	if len(merged.Added) > 0 {
		con.Infof("Added: %s", strings.Join(merged.Added, ", "))
	}
	if len(merged.Updated) > 0 {
		con.Infof("Updated: %s", strings.Join(merged.Updated, ", "))
	}
	if len(merged.Retained) > 0 {
		con.Infof("Kept %d host-only key(s): %s", len(merged.Retained), strings.Join(merged.Retained, ", "))
	}
	for _, note := range merged.Notes {
		con.Infof("%s", note)
	}
	return h.WriteFile(ctx, name, []byte(config.FormatEnvFile(merged.Merged)), 0o600)
}

func rollbackEnabled(d *driver.Driver, cfg *config.Config) bool {
	return d.Rollback.Mode != driver.RollbackForbidden && !cfg.DisableRollback
}

// pruneImages removes the site's images beyond DEPLOY_KEEP_RELEASES, never the active or
// previous release.
func pruneImages(ctx context.Context, h Host, cfg *config.Config, active, previous string) {
	keep := max(cfg.KeepReleases, 1)
	tags := appImages(ctx, h, cfg)
	if len(tags) <= keep {
		return
	}
	var remove []string
	for _, tag := range tags[keep:] {
		if tag != active && tag != previous {
			remove = append(remove, quote(tag))
		}
	}
	if len(remove) > 0 {
		_, _ = h.Run(ctx, "docker image rm "+strings.Join(remove, " ")+" >/dev/null 2>&1 || true")
	}
}

func healthOptions(cfg *config.Config, port int) PollOptions {
	return PollOptions{
		Port:         port,
		Path:         cfg.HealthPath,
		InitialDelay: cfg.HealthInitialDelay,
		Interval:     cfg.HealthInterval,
		Timeout:      cfg.HealthTimeout,
	}
}

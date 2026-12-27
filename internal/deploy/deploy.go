package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/geneowak/local-deploy/internal/compose"
	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/docker"
	"github.com/geneowak/local-deploy/internal/driver"
	"github.com/geneowak/local-deploy/internal/helper"
	"github.com/geneowak/local-deploy/internal/ui"
)

// DeployOptions are the command-line options of `deploy`.
type DeployOptions struct {
	Force            bool // skip the confirmation
	SetupSSL         bool // run SSL after a successful deploy
	AllowPublicPorts bool // allow backing services to publish ports beyond 127.0.0.1
	RecreateBacking  bool // apply changed backing-service configuration (restarts them)
	Verbose          bool // stream `docker build` output

	CacheFrom, CacheTo []string // build cache sources and destinations (docker build --cache-*)
}

// ErrFollowUp marks a deploy whose release is live, but some steps after the switch
// (sidecars, retiring the old slot, HTTPS) failed. The error's hint says how to retry them.
var ErrFollowUp = errors.New("the release is live, but follow-up steps failed")

// release is one deploy in progress.
type release struct {
	d       Deps
	s       Site
	opts    DeployOptions
	project project
	daemon  string // the local Docker daemon's platform
	lock    Lock
	state   *State
	slot    Slot // the slot receiving this release
	image   string

	env     config.MergeResult      // the env file merged into the host's shared/.env
	compose compose.TransformResult // the compose file that becomes docker-compose.yml
	tls     bool                    // the site is served over HTTPS
	// cutting is set just before traffic moves. From then on nginx may point at slot, also
	// when the command that moves it fails: the connection may drop after it took effect.
	cutting bool
	dropped []string // sidecars of the previous release that this one no longer has
}

// Deploy builds the project's image locally, loads it on the host, starts it in the idle
// slot and, once it is healthy, moves traffic to it.
//
// The release writes only staged files until traffic has moved. Then it commits by
// recording the new slot in state.json, and promotes the staged files to the live ones.
// A failure before the commit removes the new slot and the staged files, leaving the live
// release, its files and state.json as they were. After the commit, failures are reported
// with commands to retry them (ErrFollowUp). A deploy cut off between moving traffic and
// the commit is repaired by the next one (repairTraffic).
//
// Once the release is live, Deploy returns the site's state, also with ErrFollowUp.
func Deploy(ctx context.Context, d Deps, s Site, opts DeployOptions) (*State, error) {
	con, cfg := d.Console, s.Config

	con.Stepf("Validating project files")
	p, err := validateProject(ctx, con, s, opts.AllowPublicPorts)
	if err != nil {
		return nil, mark(ErrPreflight, err)
	}
	daemon, err := d.Docker.CheckDaemon(ctx)
	if err != nil {
		return nil, err
	}
	if err := Confirm(d, opts.Force, fmt.Sprintf("Deploy %s to %s (%s)?", s.Driver.Name, cfg.Domain, cfg.Host)); err != nil {
		return nil, err
	}

	held, err := lock(ctx, d, s)
	if err != nil {
		return nil, err
	}
	defer held.Release()

	// Conflicts surface now, not after minutes of building and uploading.
	st, err := loadSite(ctx, d.Host, s)
	if err != nil {
		return nil, err
	}
	if _, err := d.Host.Privileged(ctx, helper.Version, nil, nil); err != nil {
		return nil, mark(ErrPreflight, fmt.Errorf("the deploy cannot run its root actions: %w", err))
	}
	claimed, err := checkPeers(ctx, d.Host, cfg)
	if err != nil {
		return nil, mark(ErrPreflight, err)
	}
	if err := checkPorts(cfg, st, claimed); err != nil {
		return nil, mark(ErrPreflight, err)
	}
	if err := repairTraffic(ctx, d, s, st); err != nil {
		return nil, mark(ErrPreflight, err)
	}
	merged, err := mergeSharedEnv(ctx, d.Host, s)
	if err != nil {
		return nil, err
	}
	if err := checkEnv(con, s, merged.Merged); err != nil {
		return nil, mark(ErrPreflight, err)
	}

	r := &release{d: d, s: s, opts: opts, project: p, lock: held, state: st, slot: st.NextSlot(), env: merged, daemon: daemon}
	defer func() { _ = r.lock.Release() }() // reconnect may have replaced held
	if err := r.build(ctx); err != nil {
		return nil, err
	}
	if err := r.transfer(ctx); err != nil {
		return nil, err
	}
	for _, step := range []func(context.Context) error{r.stage, r.startBacking, r.runRelease, r.start, r.cutover} {
		err := r.lock.Err() // without the lock, another operation may be changing the site
		if err == nil {
			err = step(ctx)
		}
		if err != nil {
			return nil, r.abort(ctx, err)
		}
	}
	if err := r.commit(ctx); err != nil {
		return nil, r.abort(ctx, err)
	}
	return r.state, r.followUp(ctx)
}

// repairTraffic handles a deploy or rollback that was cut off (a killed process, a lost
// connection) after it moved traffic and before it recorded that. nginx then serves the
// slot that state calls idle, which the next release would replace while it is live. The
// recorded slot still runs, as it is stopped only after the commit, so traffic moves back.
func repairTraffic(ctx context.Context, d Deps, s Site, st *State) error {
	if st.Status != StatusActive {
		return nil
	}
	status, err := d.Proxy.Status(ctx, s.proxySite(0, false))
	if err != nil {
		return err
	}
	idle := st.NextSlot()
	if status.UpstreamPort != st.Port(idle) {
		return nil
	}
	d.Console.Warnf("nginx sends traffic to %s, but the recorded live release is on %s: an earlier command was cut off", idle, st.ActiveSlot)
	probe := PollOptions{Port: st.ActivePort(), Path: s.Config.HealthPath, Interval: time.Second, Timeout: 10 * time.Second}
	if _, err := PollHealth(ctx, d.Host.DialTCP, probe); err != nil {
		start := siteCompose(s.dir(), st.ActiveImage, string(st.ActiveSlot)).String("up", "-d", "--no-deps", st.ActiveSlot.Service())
		return ui.WithHint(fmt.Errorf("traffic stays on %s, because %s is not healthy: %w", idle, st.ActiveSlot, err),
			fmt.Sprintf("start %s, then try again: %s", st.ActiveSlot.Service(), onHost(s.Config, start)))
	}
	d.Console.Stepf("Moving traffic back to %s (port %d)", st.ActiveSlot, st.ActivePort())
	return d.Proxy.SwitchUpstream(ctx, s.proxySite(st.ActivePort(), st.SSLEnabled))
}

// build builds the image for the host's platform.
func (r *release) build(ctx context.Context) error {
	con, cfg := r.d.Console, r.s.Config
	platform, err := buildPlatform(ctx, r.d.Host, cfg.Platform)
	if err != nil {
		return err
	}
	r.image = cfg.SanitizedDomain + "-app:" + imageTag(r.d.Now(), r.d.Origin)
	emulated := docker.Emulated(r.daemon, platform)
	if emulated {
		con.Warnf("%s", emulationWarning(r.daemon, platform))
	}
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
		CacheFrom:  r.opts.CacheFrom,
		CacheTo:    r.opts.CacheTo,
	}
	if err := r.d.Docker.Build(ctx, spec, out); err != nil {
		if emulated {
			return ui.WithHint(err, "an emulated build needs QEMU: run `docker run --privileged --rm tonistiigi/binfmt --install all`, "+
				"or use docker/setup-qemu-action in GitHub Actions; a native "+platform+" machine or runner is faster")
		}
		return err
	}
	con.Successf("Built %s", r.image)
	return nil
}

// staleLockWait outlasts the lock of a connection that dropped without the host noticing
// (see remote.Lock).
const staleLockWait = 3 * time.Minute

// reconnect restores a connection that dropped during an upload. The site lock ended with
// it, so it is taken again, unless another operation changed the site in the meantime.
func (r *release) reconnect(ctx context.Context) error {
	r.d.Console.Warnf("The upload was cut off; reconnecting to %s", r.s.Config.Host)
	_ = r.lock.Release()
	if err := r.d.Host.Reconnect(ctx); err != nil {
		return err
	}
	d := r.d
	d.LockTimeout = max(d.LockTimeout, staleLockWait)
	held, err := lock(ctx, d, r.s)
	if err != nil {
		return err
	}
	r.lock = held
	st, err := loadSite(ctx, d.Host, r.s)
	if err != nil {
		return err
	}
	if !st.UpdatedAt.Equal(r.state.UpdatedAt) {
		return errors.New("another operation changed the site while the connection was down")
	}
	return nil
}

// transfer loads the image into the host's Docker daemon.
func (r *release) transfer(ctx context.Context) error {
	con, cfg := r.d.Console, r.s.Config
	con.Stepf("Sending %s to %s (%s)", r.image, cfg.Host, cfg.TransferMode)
	progress := ui.NewTransferReporter(con, "Sending "+r.image)
	var err error
	if cfg.TransferMode == "file" {
		err = docker.TransferImageFile(ctx, r.d.Docker, r.d.Host, r.image, path.Join(r.s.dir(), ".tmp-image.tar.gz"), r.reconnect, progress.Update)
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

// stage writes the release's env and compose files next to the live ones (see
// releaseComposeFile), and creates the driver's data paths.
func (r *release) stage(ctx context.Context) error {
	con, cfg, h, st := r.d.Console, r.s.Config, r.d.Host, r.state
	siteDir := r.s.dir()

	con.Stepf("Staging shared/.env and the compose file")
	reportMerge(con, r.env)
	if err := h.WriteFile(ctx, path.Join(siteDir, stagedEnvFile), []byte(config.FormatEnvFile(r.env.Merged)), 0o600); err != nil {
		return err
	}

	opts := compose.TransformOptions{
		ProjectName:      cfg.SanitizedDomain,
		BluePort:         st.BluePort,
		GreenPort:        st.GreenPort,
		ContainerPort:    cfg.ContainerPort,
		StopGracePeriod:  cfg.StopGracePeriod,
		AppEnv:           r.s.AppEnv,
		AllowPublicPorts: r.opts.AllowPublicPorts,
	}
	var err error
	if r.compose, err = compose.Transform(ctx, r.project.compose, opts); err != nil {
		return err
	}
	if err := h.WriteFile(ctx, path.Join(siteDir, stagedComposeFile), r.compose.YAML, 0o644); err != nil {
		return err
	}
	opts.EnvFile = "./" + stagedEnvFile
	run, err := compose.Transform(ctx, r.project.compose, opts)
	if err != nil {
		return err
	}
	if err := h.WriteFile(ctx, path.Join(siteDir, releaseComposeFile), run.YAML, 0o644); err != nil {
		return err
	}
	return preparePaths(ctx, h, cfg, hostPaths(r.s.Driver, r.compose.BindMountPaths))
}

// backingTimeout is how long backing services may take to start, unless DEPLOY_HEALTH_TIMEOUT
// is longer.
const backingTimeout = 2 * time.Minute

// startBacking creates backing services that do not exist yet. Running ones are left
// alone, so a release never restarts the database, unless --recreate-backing asks to apply
// a changed configuration. It returns when all of them run and pass their healthcheck, if they
// have one: a new database needs a while before the release command can use it.
func (r *release) startBacking(ctx context.Context) error {
	services := r.compose.BackingServices
	if len(services) == 0 {
		return nil
	}
	timeout := max(r.s.Config.HealthTimeout, backingTimeout)
	args := []string{"up", "-d", "--wait", "--wait-timeout", strconv.Itoa(int(timeout.Seconds())),
		"--quiet-pull"} // the progress of a pull would bury an error
	if r.opts.RecreateBacking {
		r.d.Console.Stepf("Starting backing services, recreating changed ones: %s", strings.Join(services, ", "))
	} else {
		r.d.Console.Stepf("Starting backing services that are not running: %s", strings.Join(services, ", "))
		args = append(args, "--no-recreate")
	}
	if _, err := r.d.Host.Run(ctx, releaseCompose(r.s.dir(), "").String(append(args, services...)...)); err != nil {
		return fmt.Errorf("start backing services: %w", err)
	}
	return nil
}

// runRelease runs DEPLOY_RELEASE_CMD once, in a one-off container of the new image with the
// staged env, before the new slot starts. It is not undone if a later step fails,
// so migrations must keep working with the live release (expand, then contract).
func (r *release) runRelease(ctx context.Context) error {
	cmd := r.s.Config.ReleaseCmd
	if cmd == "" {
		return nil
	}
	r.d.Console.Stepf("Running the release command: %s", cmd)
	run := releaseCompose(r.s.dir(), r.image, string(r.slot)).String("run", "--rm", "--no-deps", "-T", r.slot.Service(), "sh", "-c", cmd)
	// Its stdout is shown; stderr, where compose reports progress, only in the error.
	out, err := r.d.Host.Run(ctx, run)
	if err != nil {
		return ui.WithHint(fmt.Errorf("release command failed: %w", err),
			"nothing switched; fix the command or set DEPLOY_RELEASE_CMD (none disables it). "+
				"If it could not reach a database that was just created, give that service a healthcheck, which deploys wait for")
	}
	if out = strings.TrimSpace(out); out != "" {
		r.d.Console.Infof("%s", out)
	}
	return nil
}

// start runs the new release in its slot and waits until it is healthy.
func (r *release) start(ctx context.Context) error {
	con, cfg, h := r.d.Console, r.s.Config, r.d.Host
	port := r.state.Port(r.slot)
	slotCompose := releaseCompose(r.s.dir(), r.image, string(r.slot))

	con.Stepf("Starting %s on 127.0.0.1:%d", r.slot.Service(), port)
	if _, err := h.Run(ctx, slotCompose.String("up", "-d", "--no-deps", "--force-recreate", r.slot.Service())); err != nil {
		return fmt.Errorf("start %s: %w", r.slot.Service(), err)
	}

	con.Stepf("Waiting for http://127.0.0.1:%d%s to answer 200", port, cfg.HealthPath)
	opts := healthOptions(cfg, port)
	opts.Alive = slotAlive(h, slotCompose, r.slot)
	latency, err := PollHealth(ctx, h.DialTCP, opts)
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

// maxStartRestarts is how often a new slot may restart while it starts up, for example
// while a database it needs is still starting, before the deploy treats it as crashing.
const maxStartRestarts = 2

// slotAlive reports an error once the slot's container has stopped or keeps restarting.
// It reports nothing when the container's state cannot be read; the health timeout
// still applies then.
func slotAlive(h Host, c composeCmd, slot Slot) func(context.Context) error {
	cmd := fmt.Sprintf("id=$(%s) && [ -n \"$id\" ] && docker inspect --format '{{.State.Status}} {{.State.ExitCode}} {{.RestartCount}}' \"$id\"",
		c.String("ps", "-aq", slot.Service()))
	return func(ctx context.Context) error {
		out, err := h.Run(ctx, cmd)
		if err != nil {
			return nil
		}
		var status string
		var exitCode, restarts int
		if _, err := fmt.Sscan(out, &status, &exitCode, &restarts); err != nil {
			return nil
		}
		switch {
		case status == "exited" || status == "dead":
			return fmt.Errorf("%s stopped with exit code %d", slot.Service(), exitCode)
		case restarts > maxStartRestarts:
			return fmt.Errorf("%s keeps crashing: %d restarts, last exit code %d", slot.Service(), restarts, exitCode)
		}
		return nil
	}
}

// cutover moves traffic to the new slot. It writes the whole nginx site, so changed
// templates, domains and settings take effect with the release that has them.
func (r *release) cutover(ctx context.Context) error {
	con, cfg, st := r.d.Console, r.s.Config, r.state
	port := st.Port(r.slot)
	con.Stepf("Moving traffic to %s (port %d)", r.slot, port)

	// A live HTTPS site never falls back to HTTP: without its certificate, nginx rejects
	// the site and the release is undone. A site restored after destroy starts on HTTP then.
	r.tls = st.SSLEnabled
	if r.tls && st.Status != StatusActive {
		status, err := r.d.Proxy.Status(ctx, r.s.proxySite(0, false))
		if err != nil {
			return err
		}
		r.tls = status.CertExists
	}
	r.cutting = true
	if err := r.d.Proxy.ApplySite(ctx, r.s.proxySite(port, r.tls)); err != nil {
		return err
	}
	con.Successf("Traffic moved to %s (%s)", r.slot, r.image)
	if r.tls && !r.opts.SetupSSL && !slices.Equal(st.DomainAliases, cfg.DomainAliases) {
		con.Warnf("The domain aliases changed, but the certificate still has the old ones: run `local-deploy ssl`")
	}
	return nil
}

// commit makes the release the live one by recording it in state.json. This is the point
// of no return; followUp then promotes the files.
func (r *release) commit(ctx context.Context) error {
	cfg, st := r.s.Config, r.state
	for _, name := range st.Sidecars {
		if !slices.Contains(r.compose.SidecarServices, name) && !slices.Contains(r.compose.BackingServices, name) {
			r.dropped = append(r.dropped, name)
		}
	}
	next := *st
	next.Status = StatusActive
	next.ContainerPort, next.SSLEnabled = cfg.ContainerPort, r.tls
	next.DomainAliases, next.RedirectAliases = cfg.DomainAliases, cfg.RedirectAliases
	next.PreviousSlot, next.PreviousImage = st.ActiveSlot, st.ActiveImage
	next.ActiveSlot, next.ActiveImage = r.slot, r.image
	next.PreviousRelease, next.Release = st.Release, &Release{Origin: r.d.Origin, DeployedAt: r.d.Now().UTC()}
	next.Sidecars = r.compose.SidecarServices
	if err := commitState(ctx, r.d.Host, r.s.dir(), &next); err != nil {
		return err
	}
	*st = next
	return nil
}

// abort undoes a release that failed before its commit: it moves traffic back if it may
// have moved, shows the new slot's last logs, removes the slot and the staged files, and
// returns cause marked ErrRelease. The live release, its files and state.json are as before.
func (r *release) abort(ctx context.Context, cause error) error {
	ctx = context.WithoutCancel(ctx) // clean up even after Ctrl-C
	con, h, siteDir := r.d.Console, r.d.Host, r.s.dir()
	if err := r.lock.Err(); err != nil {
		// Another operation may have the lock by now, and be using the same slot and files.
		con.Warnf("%s and the staged files are left as they are (%v); the next deploy replaces them", r.slot.Service(), err)
		return mark(ErrRelease, cause)
	}
	remove := true
	if old := r.state.ActivePort(); r.cutting && old > 0 {
		con.Warnf("Making sure traffic goes to %s (port %d)", r.state.ActiveSlot, old)
		if err := r.d.Proxy.SwitchUpstream(ctx, r.s.proxySite(old, r.state.SSLEnabled)); err != nil {
			con.Errorf("Could not move traffic back: %v", err)
			con.Warnf("%s is left running, because nginx may still send traffic to it; the next deploy replaces it", r.slot.Service())
			remove = false
		}
	}
	slotCompose := releaseCompose(siteDir, r.image, string(r.slot))
	if out, err := h.Run(ctx, slotCompose.String("logs", "--tail", "100", r.slot.Service())+" 2>&1"); err == nil && strings.TrimSpace(out) != "" {
		con.Errorf("Last logs of %s:\n%s", r.slot.Service(), strings.TrimSpace(out))
	}
	if remove {
		_, _ = h.Run(ctx, slotCompose.String("rm", "-sf", r.slot.Service())+" >/dev/null 2>&1")
	}
	removeStaged(ctx, h, siteDir)
	return mark(ErrRelease, cause)
}

func removeStaged(ctx context.Context, h Host, siteDir string) {
	var files []string
	for _, f := range []string{stagedEnvFile, stagedComposeFile, releaseComposeFile} {
		files = append(files, quote(path.Join(siteDir, f)))
	}
	_, _ = h.Run(ctx, "rm -f "+strings.Join(files, " "))
}

// promoteCmd renames the staged files to the live ones. Renames within a directory are
// atomic, so each live file is either the old or the new one.
func promoteCmd(siteDir string) string {
	return fmt.Sprintf("cd %s && mv -f %s %s && mv -f %s %s && rm -f %s", quote(siteDir),
		stagedEnvFile, liveEnvFile, stagedComposeFile, liveComposeFile, releaseComposeFile)
}

// followUp runs the steps after the commit: the staged files become the live ones,
// sidecars move to the new image, the previous slot is stopped (or removed when rollback
// is off), old images are pruned and, if asked, HTTPS is enabled. Failures do not undo
// the release; they are reported with a command to retry each.
func (r *release) followUp(ctx context.Context) error {
	con, cfg, st, h := r.d.Console, r.s.Config, r.state, r.d.Host
	siteDir := r.s.dir()
	after := followUps{d: r.d, cfg: cfg}

	appendHistory(ctx, r.d, siteDir, HistoryEntry{Time: st.Release.DeployedAt, Action: "deploy", Image: r.image, Slot: r.slot, Origin: r.d.Origin})
	promoted := after.run(ctx, "promoting shared/.env and docker-compose.yml", promoteCmd(siteDir))
	if len(st.Sidecars) > 0 {
		con.Stepf("Updating sidecars: %s", strings.Join(st.Sidecars, ", "))
		if promoted {
			after.updateSidecars(ctx, siteDir, r.image, st.Sidecars)
		} else { // the sidecars would start with the previous files
			for _, name := range st.Sidecars {
				after.failed = append(after.failed, "updating "+name+", after promoting: "+onHost(cfg, sidecarCmd(siteDir, r.image, name)))
			}
		}
	}
	if len(r.dropped) > 0 {
		con.Stepf("Removing sidecars that are no longer in the compose file: %s", strings.Join(r.dropped, ", "))
		after.run(ctx, "removing sidecars", removeServicesCmd(cfg.SanitizedDomain, r.dropped))
	}
	if old := st.PreviousSlot; old != "" && old != r.slot {
		oldCompose := siteCompose(siteDir, st.PreviousImage, string(old))
		cmd := oldCompose.String("rm", "-sf", old.Service())
		if rollbackEnabled(r.s.Driver, cfg) {
			con.Stepf("Stopping %s (kept for rollback)", old.Service())
			cmd = oldCompose.String("stop", old.Service())
		} else {
			con.Stepf("Removing %s", old.Service())
		}
		after.run(ctx, "retiring "+old.Service(), cmd)
	}
	if err := pruneImages(ctx, h, cfg, st.ActiveImage, st.PreviousImage); err != nil {
		con.Warnf("Removing old images failed (the next deploy retries): %v", err)
	}
	if r.opts.SetupSSL {
		if err := enableTLS(ctx, r.d, r.s, st); err != nil {
			con.Warnf("Enabling HTTPS failed: %v", err)
			after.failed = append(after.failed, "enabling HTTPS: local-deploy ssl")
		}
	}
	if err := after.err(r.slot, r.image); err != nil {
		return err
	}
	con.Successf("%s is live on %s (%s)", cfg.Domain, r.slot, r.image)
	return nil
}

// followUps collects the steps that failed after a release went live, each with a command
// to retry it.
type followUps struct {
	d      Deps
	cfg    *config.Config
	failed []string
}

// run runs cmd on the host and reports whether it succeeded.
func (f *followUps) run(ctx context.Context, what, cmd string) bool {
	if _, err := f.d.Host.Run(ctx, cmd); err != nil {
		f.d.Console.Warnf("%s failed: %v", what, err)
		f.failed = append(f.failed, what+": "+onHost(f.cfg, cmd))
		return false
	}
	return true
}

// updateSidecars moves the sidecars to image, one at a time: compose stops all the services it
// is given before it starts any, so a worker with a long job to finish would keep the others down.
func (f *followUps) updateSidecars(ctx context.Context, siteDir, image string, sidecars []string) {
	for _, name := range sidecars {
		f.run(ctx, "updating "+name, sidecarCmd(siteDir, image, name))
	}
}

// err is an ErrFollowUp whose hint lists the failed steps, or nil if none failed.
func (f *followUps) err(slot Slot, image string) error {
	if len(f.failed) == 0 {
		return nil
	}
	return ui.WithHint(fmt.Errorf("%s is live on %s (%s), but %d follow-up step(s) failed: %w", f.cfg.Domain, slot, image, len(f.failed), ErrFollowUp),
		"retry them with:\n  "+strings.Join(f.failed, "\n  "))
}

// onHost is the ssh command line that runs cmd on the site's host.
func onHost(cfg *config.Config, cmd string) string {
	return fmt.Sprintf("ssh -p %d %s@%s %s", cfg.Port, cfg.User, cfg.Host, quote(cmd))
}

// mergeSharedEnv merges the env file's app variables into the host's shared/.env, without
// writing anything. Keys that exist only on the host are kept, DEPLOY_ENV_UNSET keys are
// removed, and the driver's MergeEnv hook may adjust the result.
func mergeSharedEnv(ctx context.Context, h Host, s Site) (config.MergeResult, error) {
	existing := map[string]string{}
	raw, err := h.ReadFile(ctx, path.Join(s.dir(), liveEnvFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return config.MergeResult{}, err
	default:
		if existing, err = config.ParseEnvBytes(raw); err != nil {
			return config.MergeResult{}, fmt.Errorf("parse the host's shared/.env: %w", err)
		}
	}
	return config.MergeServerEnv(existing, s.AppEnv, s.Driver.Hooks.MergeEnv, s.Config.EnvUnset), nil
}

// checkEnv validates the merged runtime env with the driver, so a key kept only in the
// server's shared/.env satisfies RequiredEnv, and prints the driver's warnings.
func checkEnv(con *ui.Console, s Site, env map[string]string) error {
	warnings, err := s.Driver.Validate(env)
	if err != nil {
		return err
	}
	for _, w := range warnings {
		con.Warnf("%s", w)
	}
	return nil
}

// reportMerge prints what a deploy changes in shared/.env: key names only.
func reportMerge(con *ui.Console, m config.MergeResult) {
	for _, line := range []struct {
		label string
		keys  []string
	}{{"Added", m.Added}, {"Updated", m.Updated}, {"Removed (DEPLOY_ENV_UNSET)", m.Removed}} {
		if len(line.keys) > 0 {
			con.Infof("%s: %s", line.label, strings.Join(line.keys, ", "))
		}
	}
	if len(m.Retained) > 0 {
		con.Infof("Kept %d host-only key(s): %s", len(m.Retained), strings.Join(m.Retained, ", "))
	}
	for _, note := range m.Notes {
		con.Infof("%s", note)
	}
}

func rollbackEnabled(d *driver.Driver, cfg *config.Config) bool {
	return d.Rollback.Mode != driver.RollbackForbidden && !cfg.DisableRollback
}

// pruneImages removes the site's images beyond DEPLOY_KEEP_RELEASES, never the active or
// previous release.
func pruneImages(ctx context.Context, h Host, cfg *config.Config, active, previous string) error {
	keep := max(cfg.KeepReleases, 1)
	tags := appImages(ctx, h, cfg)
	if len(tags) <= keep {
		return nil
	}
	var remove []string
	for _, tag := range tags[keep:] {
		if tag != active && tag != previous {
			remove = append(remove, quote(tag))
		}
	}
	if len(remove) == 0 {
		return nil
	}
	_, err := h.Run(ctx, "docker image rm "+strings.Join(remove, " "))
	return err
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

package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"reflect"
	"strings"
	"time"

	"github.com/geneowak/local-deploy/internal/compose"
	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/drivers"
	"github.com/geneowak/local-deploy/internal/proxy"
	"github.com/geneowak/local-deploy/internal/transport"
	"github.com/geneowak/local-deploy/internal/ui"
)

// ImageTransferFunc transfers a built image tag to the remote server.
type ImageTransferFunc func(ctx context.Context, exporter transport.ImageExporter, client HostClient, cfg *config.Config, imageTag string, con *ui.Console) error

// DeployOptions configures a zero-downtime blue-green deployment run.
type DeployOptions struct {
	Driver      drivers.AppDriver
	Config      *config.Config
	AppEnv      map[string]string
	ProjectDir  string
	LocalDocker LocalDocker
	Client      HostClient
	Proxy       proxy.ReverseProxy
	Transfer    ImageTransferFunc
	NowUTC      func() time.Time
	Console     *ui.Console
	In          io.Reader
	Verbose     bool
	NoTTY       bool
}

// RunDeploy orchestrates the complete zero-downtime blue-green + Smart Hybrid sidecar workflow.
func RunDeploy(ctx context.Context, opts DeployOptions) error {
	con := opts.Console
	if con == nil {
		con = ui.NewConsole(nil, true)
	}
	revProxy := opts.Proxy
	if revProxy == nil {
		var err error
		revProxy, err = proxy.New(opts.Config.WebServer)
		if err != nil {
			return err
		}
	}
	localDocker := opts.LocalDocker
	if localDocker == nil {
		localDocker = CLILocalDocker{}
	}
	transferFn := opts.Transfer
	if transferFn == nil {
		transferFn = defaultImageTransfer
	}
	nowFn := opts.NowUTC
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	// 1. Validate local project files, build args, Compose port safety, and local Docker daemon.
	con.Stepf("Validating project configuration and Compose services")
	artifacts, err := validateLocalProject(ctx, opts.Driver, opts.Config, opts.AppEnv, opts.ProjectDir, revProxy, con)
	if err != nil {
		return err
	}
	if err := localDocker.CheckDaemon(ctx); err != nil {
		return err
	}

	// 2. Interactive confirmation unless --force.
	if !opts.Config.Force {
		if opts.NoTTY {
			return errors.New("refusing interactive `deploy` prompt when --no-tty / CI mode is active; pass --force to confirm")
		}
		prompt := fmt.Sprintf("Deploy %s application to %s (%s)?", opts.Driver.Name(), opts.Config.Domain, opts.Config.Host)
		ok, err := ui.ConfirmYesNo(opts.In, con.Writer(), prompt)
		if err != nil {
			return err
		}
		if !ok {
			return ui.ErrAborted
		}
	}

	appDir := opts.Config.AppDeployDir()

	// 3. Acquire remote advisory flock (.deploy.lock) and detect/verify target CPU architecture.
	con.Stepf("Acquiring remote deployment lock on %s", opts.Config.Host)
	lock, err := opts.Client.AcquireLock(ctx, path.Join(appDir, ".deploy.lock"))
	if err != nil {
		return err
	}
	defer lock.Release()

	targetPlatform, err := resolvePlatformAgainstHost(ctx, opts.Client, opts.Config.Platform)
	if err != nil {
		return err
	}

	// 4. Build image locally targeting the exact remote architecture.
	imageTag := fmt.Sprintf("%s-app:%s", opts.Config.SanitizedDomain, nowFn().Format("20060102-150405"))
	con.Stepf("Building %s locally for %s", imageTag, targetPlatform)
	var buildOut io.Writer
	if opts.Verbose {
		buildOut = con.Writer()
	}
	if err := localDocker.Build(ctx, BuildSpec{
		ContextDir: opts.ProjectDir,
		Dockerfile: opts.Config.Dockerfile,
		Platform:   targetPlatform,
		Tag:        imageTag,
		BuildArgs:  artifacts.buildArgs,
	}, buildOut); err != nil {
		return err
	}
	con.Successf("Built %s", imageTag)

	// 5. Stream or file-transfer compressed image over SSH.
	con.Stepf("Transferring image to %s (mode: %s)", opts.Config.Host, opts.Config.TransferMode)
	if err := transferFn(ctx, localDocker.Exporter(), opts.Client, opts.Config, imageTag, con); err != nil {
		return err
	}
	con.Successf("Loaded %s on remote Docker daemon", imageTag)

	// 6. Load or initialize state & ports, then merge shared/.env safely without deleting keys.
	existingState, err := LoadState(ctx, opts.Client, appDir)
	if err != nil {
		return err
	}
	bluePort, greenPort, err := AllocateAndValidatePorts(ctx, opts.Client, opts.Config, existingState)
	if err != nil {
		return err
	}

	state := existingState
	if state == nil {
		state = &State{
			AppType:         opts.Driver.Name(),
			WebServer:       opts.Config.WebServer,
			Status:          StatusInitialized,
			Domain:          opts.Config.Domain,
			DomainAliases:   opts.Config.DomainAliases,
			RedirectAliases: opts.Config.RedirectAliases,
			SanitizedDomain: opts.Config.SanitizedDomain,
			BluePort:        bluePort,
			GreenPort:       greenPort,
			ContainerPort:   opts.Config.ContainerPort,
		}
	} else {
		state.BluePort = bluePort
		state.GreenPort = greenPort
		state.ContainerPort = opts.Config.ContainerPort
	}

	con.Stepf("Syncing runtime shared/.env safely")
	if err := syncRemoteSharedEnv(ctx, opts.Client, opts.Driver, appDir, opts.AppEnv, con); err != nil {
		return err
	}

	// 7. Transform and write server-side docker-compose.yml + run driver server prep.
	transformed, err := compose.Transform(ctx, artifacts.composeBytes, compose.TransformOptions{
		ProjectName:      opts.Config.SanitizedDomain,
		BluePort:         bluePort,
		GreenPort:        greenPort,
		ContainerPort:    opts.Config.ContainerPort,
		StopGracePeriod:  opts.Config.StopGracePeriod,
		AppEnv:           opts.AppEnv,
		AllowPublicPorts: opts.Config.AllowPublicPorts,
	})
	if err != nil {
		return err
	}
	if err := WriteRemoteFile(ctx, opts.Client, path.Join(appDir, "docker-compose.yml"), transformed.YAML, "0644"); err != nil {
		return err
	}
	if err := opts.Driver.PrepareServer(ctx, opts.Client, opts.Config, opts.AppEnv, transformed.BindMountPaths); err != nil {
		return err
	}

	// 8. Ensure backing services are running (default profile).
	if len(transformed.BackingServices) > 0 {
		con.Stepf("Ensuring backing service(s) are running: %s", strings.Join(transformed.BackingServices, ", "))
		upBackingCmd := fmt.Sprintf("cd %s && docker compose --env-file shared/.env up -d", transport.ShellQuote(appDir))
		if _, err := opts.Client.Run(ctx, upBackingCmd); err != nil {
			return fmt.Errorf("start backing services: %w", err)
		}
	}

	// 9. Start target inactive slot (`app-blue` or `app-green`).
	targetSlot, targetPort := state.InactiveSlot()
	targetService := "app-" + targetSlot
	con.Stepf("Starting %s on 127.0.0.1:%d", targetService, targetPort)

	startSlotCmd := fmt.Sprintf(
		"cd %s && APP_IMAGE=%s docker compose --env-file shared/.env --profile %s up -d --force-recreate %s",
		transport.ShellQuote(appDir),
		transport.ShellQuote(imageTag),
		targetSlot,
		targetService,
	)
	if _, err := opts.Client.Run(ctx, startSlotCmd); err != nil {
		return abortFailedTargetSlot(ctx, opts.Client, appDir, targetSlot, targetService, fmt.Errorf("start %s: %w", targetService, err), con)
	}

	// 10. Poll HTTP health check over SSH tunnel + optional DEPLOY_POST_START_CMD.
	con.Stepf("Polling HTTP health via SSH tunnel (127.0.0.1:%d%s)", targetPort, opts.Config.HealthPath)
	latency, err := PollHealth(ctx, opts.Client.DialTCP, PollOptions{
		Port:         targetPort,
		Path:         opts.Config.HealthPath,
		InitialDelay: opts.Config.HealthInitialDelay,
		Interval:     opts.Config.HealthInterval,
		Timeout:      opts.Config.HealthTimeout,
	})
	if err != nil {
		return abortFailedTargetSlot(ctx, opts.Client, appDir, targetSlot, targetService, err, con)
	}
	con.Successf("Slot %s is healthy (%s)", targetSlot, latency.Round(time.Millisecond))

	if opts.Config.PostStartCmd != "" {
		con.Stepf("Running DEPLOY_POST_START_CMD inside %s", targetService)
		postCmd := fmt.Sprintf(
			"cd %s && APP_IMAGE=%s docker compose --env-file shared/.env --profile %s exec -T %s sh -c %s",
			transport.ShellQuote(appDir),
			transport.ShellQuote(imageTag),
			targetSlot,
			targetService,
			transport.ShellQuote(opts.Config.PostStartCmd),
		)
		if _, err := opts.Client.Run(ctx, postCmd); err != nil {
			return abortFailedTargetSlot(ctx, opts.Client, appDir, targetSlot, targetService, fmt.Errorf("DEPLOY_POST_START_CMD failed: %w", err), con)
		}
	}

	// 11. Switch host reverse proxy (restoring full site config automatically if recovering from `destroy`
	//     or if domain aliases / redirect settings changed).
	con.Stepf("Switching %s upstream traffic to %s (port %d)", revProxy.Name(), targetSlot, targetPort)
	if err := cutoverReverseProxy(ctx, opts.Client, revProxy, opts.Driver, opts.Config, opts.ProjectDir, state, targetPort); err != nil {
		return abortFailedTargetSlot(ctx, opts.Client, appDir, targetSlot, targetService, err, con)
	}
	con.Successf("Traffic switched to %s (%s)", targetSlot, imageTag)

	// 12. Rolling-update Smart Hybrid Sidecars (`image: ${APP_IMAGE}`) AFTER web cutover.
	if len(transformed.SidecarServices) > 0 {
		con.Stepf("Updating sidecar service(s): %s", strings.Join(transformed.SidecarServices, ", "))
		sidecarCmd := fmt.Sprintf(
			"cd %s && APP_IMAGE=%s docker compose --env-file shared/.env --profile sidecars up -d",
			transport.ShellQuote(appDir),
			transport.ShellQuote(imageTag),
		)
		if _, err := opts.Client.Run(ctx, sidecarCmd); err != nil {
			return fmt.Errorf("update sidecar services: %w", err)
		}
	}

	// 13. Persist updated state.json.
	oldActiveSlot := state.ActiveSlot
	oldActiveImage := state.ActiveImage

	state.Status = StatusActive
	state.DomainAliases = opts.Config.DomainAliases
	state.RedirectAliases = opts.Config.RedirectAliases
	state.PreviousSlot = oldActiveSlot
	state.PreviousImage = oldActiveImage
	state.ActiveSlot = targetSlot
	state.ActiveImage = imageTag
	if err := SaveState(ctx, opts.Client, appDir, state); err != nil {
		return err
	}

	// 14. Stop outgoing slot (keep warm when rollback is permitted; remove cleanly when rollback is disabled).
	if oldActiveSlot != "" && oldActiveSlot != targetSlot {
		rollbackAllowed := isRollbackEnabled(opts.Driver, opts.Config)
		oldService := "app-" + oldActiveSlot
		var stopCmd string
		if rollbackAllowed {
			con.Stepf("Stopping outgoing slot %s (kept warm for rollback)", oldService)
			stopCmd = fmt.Sprintf(
				"cd %s && APP_IMAGE=%s docker compose --env-file shared/.env --profile %s stop %s",
				transport.ShellQuote(appDir),
				transport.ShellQuote(oldActiveImage),
				oldActiveSlot,
				oldService,
			)
		} else {
			con.Stepf("Stopping and removing outgoing slot %s", oldService)
			stopCmd = fmt.Sprintf(
				"cd %s && APP_IMAGE=%s docker compose --env-file shared/.env --profile %s rm -sf %s",
				transport.ShellQuote(appDir),
				transport.ShellQuote(oldActiveImage),
				oldActiveSlot,
				oldService,
			)
		}
		_, _ = opts.Client.Run(ctx, stopCmd)
	}

	// 15. Prune old image tags while protecting ActiveImage and PreviousImage.
	pruneOldAppImages(ctx, opts.Client, opts.Config.SanitizedDomain, opts.Config.KeepReleases, state.ActiveImage, state.PreviousImage)

	// 16. Optional `--setup-ssl` post-deploy workflow.
	if opts.Config.SetupSSL {
		if err := executeSSLSetup(ctx, opts.Client, revProxy, opts.Driver, opts.Config, opts.ProjectDir, state, con); err != nil {
			return err
		}
	}

	con.Successf("Deployment complete: %s is live on slot %s (%s)", opts.Config.Domain, targetSlot, imageTag)
	return nil
}

func defaultImageTransfer(
	ctx context.Context,
	exporter transport.ImageExporter,
	client HostClient,
	cfg *config.Config,
	imageTag string,
	con *ui.Console,
) error {
	reporter := ui.NewTransferReporter(con, "Uploading "+imageTag)
	defer reporter.Finish()

	if cfg.TransferMode == "file" {
		remoteTmp := path.Join(cfg.AppDeployDir(), ".tmp-image.tar.gz")
		return transport.TransferImageFile(ctx, exporter, client, imageTag, remoteTmp, 3, reporter.Update)
	}
	return transport.StreamImage(ctx, exporter, client, imageTag, reporter.Update)
}

func syncRemoteSharedEnv(
	ctx context.Context,
	client HostClient,
	drv drivers.AppDriver,
	appDir string,
	incomingAppEnv map[string]string,
	con *ui.Console,
) error {
	envPath := path.Join(appDir, "shared", ".env")
	rawExisting, exists, err := ReadRemoteFileIfExists(ctx, client, envPath)
	if err != nil {
		return err
	}

	existingMap := map[string]string{}
	if exists && strings.TrimSpace(rawExisting) != "" {
		existingMap, err = config.ParseEnvBytes([]byte(rawExisting))
		if err != nil {
			return fmt.Errorf("parse existing remote shared/.env: %w", err)
		}
	}

	merged := config.MergeServerEnv(existingMap, incomingAppEnv, drv.OnEnvMerge)
	if len(merged.Added) > 0 {
		con.Infof("Env added: %s", strings.Join(merged.Added, ", "))
	}
	if len(merged.Updated) > 0 {
		con.Infof("Env updated: %s", strings.Join(merged.Updated, ", "))
	}
	if len(merged.Retained) > 0 {
		con.Infof("Env retained (%d server-only key(s)): %s", len(merged.Retained), strings.Join(merged.Retained, ", "))
	}
	for _, note := range merged.Notes {
		con.Infof("Env hook: %s", note)
	}

	formatted := config.FormatEnvFile(merged.Merged)
	return WriteRemoteFile(ctx, client, envPath, []byte(formatted), "0600")
}

func cutoverReverseProxy(
	ctx context.Context,
	client HostClient,
	revProxy proxy.ReverseProxy,
	drv drivers.AppDriver,
	cfg *config.Config,
	projectDir string,
	state *State,
	targetPort int,
) error {
	sitePresent, err := revProxy.SiteFilesExist(ctx, client, cfg.SanitizedDomain)
	if err != nil {
		return err
	}

	aliasesChanged := !reflect.DeepEqual(state.DomainAliases, cfg.DomainAliases) || state.RedirectAliases != cfg.RedirectAliases
	needsFullSite := !sitePresent || state.Status == StatusDestroyed || state.Status == StatusInitialized || aliasesChanged

	enableSSL := false
	if state.SSLEnabled {
		if st, sErr := revProxy.CheckStatus(ctx, client, cfg.Domain, cfg.SanitizedDomain); sErr == nil && st.CertExists {
			enableSSL = true
		}
	}

	site := buildSiteConfig(drv, cfg, projectDir, targetPort, enableSSL)
	if needsFullSite {
		state.SSLEnabled = enableSSL
		return revProxy.SetupSite(ctx, client, site)
	}
	return revProxy.SwitchUpstream(ctx, client, site)
}

func abortFailedTargetSlot(
	ctx context.Context,
	client HostClient,
	appDir, targetSlot, targetService string,
	cause error,
	con *ui.Console,
) error {
	cleanupCtx := ctx
	if cleanupCtx.Err() != nil {
		cleanupCtx = context.Background()
	}

	logsCmd := fmt.Sprintf(
		"cd %s && docker compose --profile %s logs --tail 100 %s 2>&1 || true",
		transport.ShellQuote(appDir),
		targetSlot,
		targetService,
	)
	if logsOut, lErr := client.Run(cleanupCtx, logsCmd); lErr == nil && strings.TrimSpace(logsOut) != "" {
		con.Errorf("Last logs from failed %s:\n%s", targetService, strings.TrimSpace(logsOut))
	}

	rmCmd := fmt.Sprintf(
		"cd %s && APP_IMAGE=unused docker compose --env-file shared/.env --profile %s rm -sf %s >/dev/null 2>&1 || true",
		transport.ShellQuote(appDir),
		targetSlot,
		targetService,
	)
	_, _ = client.Run(cleanupCtx, rmCmd)

	return cause
}

func isRollbackEnabled(drv drivers.AppDriver, cfg *config.Config) bool {
	mode, _ := drv.RollbackPolicy()
	if mode == drivers.RollbackForbidden {
		return false
	}
	return !cfg.DisableRollback
}

func pruneOldAppImages(
	ctx context.Context,
	client HostClient,
	sanitizedDomain string,
	keep int,
	activeImage, previousImage string,
) {
	if keep < 1 {
		keep = config.DefaultKeepReleases
	}
	repo := sanitizedDomain + "-app"
	listCmd := fmt.Sprintf("docker image ls %s --format '{{.Repository}}:{{.Tag}}' 2>/dev/null || true", transport.ShellQuote(repo))
	out, err := client.Run(ctx, listCmd)
	if err != nil {
		return
	}

	var tags []string
	for _, line := range strings.Split(out, "\n") {
		tag := strings.TrimSpace(line)
		if tag == "" || strings.HasSuffix(tag, ":<none>") {
			continue
		}
		tags = append(tags, tag)
	}
	if len(tags) <= keep {
		return
	}

	var toRemove []string
	for _, tag := range tags[keep:] {
		if tag == activeImage || tag == previousImage {
			continue
		}
		toRemove = append(toRemove, transport.ShellQuote(tag))
	}
	if len(toRemove) > 0 {
		_, _ = client.Run(ctx, "docker image rm "+strings.Join(toRemove, " ")+" >/dev/null 2>&1 || true")
	}
}

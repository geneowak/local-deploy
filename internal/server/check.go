package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/geneowak/local-deploy/internal/compose"
	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/drivers"
	"github.com/geneowak/local-deploy/internal/proxy"
	"github.com/geneowak/local-deploy/internal/ui"
)

// CheckOptions configures a read-only pre-flight `check` audit.
type CheckOptions struct {
	Driver      drivers.AppDriver
	Config      *config.Config
	AppEnv      map[string]string
	ProjectDir  string
	LocalDocker LocalDocker
	Client      HostClient
	Proxy       proxy.ReverseProxy
	Console     *ui.Console
}

type localValidationArtifacts struct {
	dockerfileContent string
	composeBytes      []byte
	composeInspection compose.Inspection
	buildArgs         map[string]string
}

func validateLocalProject(
	ctx context.Context,
	drv drivers.AppDriver,
	cfg *config.Config,
	appEnv map[string]string,
	projectDir string,
	revProxy proxy.ReverseProxy,
	con *ui.Console,
) (localValidationArtifacts, error) {
	var out localValidationArtifacts

	dockerfilePath := filepath.Join(projectDir, filepath.FromSlash(cfg.Dockerfile))
	dfBytes, err := os.ReadFile(dockerfilePath)
	if err != nil {
		return out, fmt.Errorf("read Dockerfile %q: %w", dockerfilePath, err)
	}
	out.dockerfileContent = string(dfBytes)

	buildArgs, buildWarnings, err := drv.ExtractBuildArgs(appEnv, cfg.BuildArgs, out.dockerfileContent)
	if err != nil {
		return out, err
	}
	out.buildArgs = buildArgs
	for _, w := range buildWarnings {
		con.Warnf("%s", w)
	}

	composePath := filepath.Join(projectDir, filepath.FromSlash(cfg.ComposeFile))
	compBytes, err := os.ReadFile(composePath)
	if err != nil {
		return out, fmt.Errorf("read Compose file %q: %w", composePath, err)
	}
	out.composeBytes = compBytes

	inspection, err := compose.ValidateBytes(ctx, compBytes, compose.ValidationOptions{
		ProjectName:      cfg.SanitizedDomain,
		WorkingDir:       projectDir,
		AppEnv:           appEnv,
		AllowPublicPorts: cfg.AllowPublicPorts,
	})
	if err != nil {
		return out, err
	}
	out.composeInspection = inspection
	for _, w := range inspection.Warnings {
		con.Warnf("%s", w)
	}

	drvWarnings, err := drv.ValidateConfig(cfg, appEnv, projectDir)
	if err != nil {
		return out, err
	}
	for _, w := range drvWarnings {
		con.Warnf("%s", w)
	}

	if err := revProxy.ValidateTemplates(buildSiteConfig(drv, cfg, projectDir, 8080, false)); err != nil {
		return out, fmt.Errorf("validate %s templates: %w", revProxy.Name(), err)
	}

	return out, nil
}

func resolvePlatformAgainstHost(ctx context.Context, client HostClient, configured string) (string, error) {
	if err := config.ValidatePlatform(configured); err != nil {
		return "", err
	}
	remotePlatform, err := client.DetectRemoteArch(ctx)
	if err != nil {
		return "", err
	}
	if configured == "auto" {
		return remotePlatform, nil
	}
	if configured != remotePlatform {
		return "", fmt.Errorf(
			"architecture mismatch: DEPLOY_PLATFORM is %q, but remote server requires %q; set DEPLOY_PLATFORM=auto or %q",
			configured, remotePlatform, remotePlatform,
		)
	}
	return configured, nil
}

func buildSiteConfig(drv drivers.AppDriver, cfg *config.Config, projectDir string, activePort int, enableSSL bool) proxy.SiteConfig {
	return proxy.SiteConfig{
		Driver:            drv,
		ProjectDir:        projectDir,
		NginxTemplateDir:  cfg.NginxTemplateDir,
		Domain:            cfg.Domain,
		SanitizedDomain:   cfg.SanitizedDomain,
		DomainAliases:     cfg.DomainAliases,
		RedirectAliases:   cfg.RedirectAliases,
		ActivePort:        activePort,
		HealthPath:        cfg.HealthPath,
		ClientMaxBodySize: cfg.ClientMaxBodySize,
		SSLEmail:          cfg.SSLEmail,
		EnableSSL:         enableSSL,
	}
}

// RunCheck performs a read-only audit of local project files, build-arg parity, Compose port safety,
// local Docker daemon reachability, SSH connectivity, remote CPU architecture, sudo access,
// remote Docker/proxy readiness, and multi-site port/domain conflicts.
func RunCheck(ctx context.Context, opts CheckOptions) error {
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

	con.Stepf("Validating local project files, build args, Compose schema, and %s templates", revProxy.Name())
	artifacts, err := validateLocalProject(ctx, opts.Driver, opts.Config, opts.AppEnv, opts.ProjectDir, revProxy, con)
	if err != nil {
		return err
	}
	con.Successf("Local files valid (%d build arg(s), %d backing service(s), %d sidecar(s))",
		len(artifacts.buildArgs),
		len(artifacts.composeInspection.BackingServices),
		len(artifacts.composeInspection.SidecarServices),
	)

	con.Stepf("Checking local Docker daemon")
	if err := localDocker.CheckDaemon(ctx); err != nil {
		return err
	}
	con.Successf("Local Docker daemon reachable")

	con.Stepf("Verifying SSH connection, remote CPU architecture, and sudo capability on %s", opts.Config.Host)
	resolvedArch, err := resolvePlatformAgainstHost(ctx, opts.Client, opts.Config.Platform)
	if err != nil {
		return err
	}
	if _, err := opts.Client.RunSudo(ctx, "true"); err != nil {
		return fmt.Errorf("verify remote sudo capability: %w", err)
	}
	con.Successf("SSH and sudo verified (target build platform: %s)", resolvedArch)

	con.Stepf("Checking remote Docker Compose and %s readiness", revProxy.Name())
	if out, err := opts.Client.Run(ctx, "docker compose version"); err != nil {
		return fmt.Errorf(
			"remote Docker Compose is not ready (%w); run `local-deploy %s init` first",
			err, opts.Driver.Name(),
		)
	} else {
		con.Infof("%s", strings.TrimSpace(out))
	}

	proxyStatus, err := revProxy.CheckStatus(ctx, opts.Client, opts.Config.Domain, opts.Config.SanitizedDomain)
	if err != nil {
		return err
	}
	if !proxyStatus.ServiceActive {
		return errors.New("remote nginx service is not active; run `init` first to provision server packages")
	}

	existingState, err := LoadState(ctx, opts.Client, opts.Config.AppDeployDir())
	if err != nil {
		return err
	}
	bluePort, greenPort, err := AllocateAndValidatePorts(ctx, opts.Client, opts.Config, existingState)
	if err != nil {
		return err
	}
	con.Successf("Remote host ready (blue/green ports: %d/%d)", bluePort, greenPort)
	return nil
}

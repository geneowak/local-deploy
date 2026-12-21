package deploy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/geneowak/local-deploy/internal/compose"
	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/docker"
	"github.com/geneowak/local-deploy/internal/helper"
	"github.com/geneowak/local-deploy/internal/proxy"
	"github.com/geneowak/local-deploy/internal/ui"
)

// CheckOptions are the command-line options of `check`.
type CheckOptions struct {
	AllowPublicPorts bool
}

// project is the validated local project: what a deploy builds and ships.
type project struct {
	buildArgs map[string]string
	compose   []byte
	inspect   compose.Inspection
}

// validateProject checks the local files a deploy needs without touching the host: the
// Dockerfile and its build args, the compose file and the nginx templates. The runtime env
// is checked against the host's shared/.env too (checkEnv).
func validateProject(ctx context.Context, con *ui.Console, s Site, allowPublicPorts bool) (project, error) {
	var p project
	cfg := s.Config

	dockerfile, err := os.ReadFile(filepath.Join(s.Project, filepath.FromSlash(cfg.Dockerfile)))
	if err != nil {
		return p, fmt.Errorf("read Dockerfile: %w", err)
	}
	if err := docker.CheckContext(s.Project, cfg.Dockerfile, ".env.deploy*"); err != nil {
		return p, ui.WithHint(err, "add .env.deploy* to .dockerignore; they hold server credentials and secrets")
	}
	args, warnings, err := s.Driver.BuildArgs(ctx, s.Project, s.AppEnv, cfg.BuildArgs, string(dockerfile))
	if err != nil {
		return p, err
	}
	p.buildArgs = args

	p.compose, err = os.ReadFile(filepath.Join(s.Project, filepath.FromSlash(cfg.ComposeFile)))
	if err != nil {
		return p, fmt.Errorf("read compose file: %w", err)
	}
	p.inspect, err = compose.ValidateBytes(ctx, p.compose, compose.ValidationOptions{
		ProjectName:      cfg.SanitizedDomain,
		WorkingDir:       s.Project,
		AppEnv:           s.AppEnv,
		AllowPublicPorts: allowPublicPorts,
	})
	if err != nil {
		return p, err
	}
	warnings = append(warnings, p.inspect.Warnings...)

	if err := proxy.ValidateTemplates(s.proxySite(portRangeStart, false)); err != nil {
		return p, fmt.Errorf("nginx templates: %w", err)
	}
	for _, w := range warnings {
		con.Warnf("%s", w)
	}
	return p, nil
}

// buildPlatform returns the platform to build for: the host's, which DEPLOY_PLATFORM must
// match unless it is "auto".
// emulationWarning explains that building for platform on a daemon of another
// architecture is slow (CI-10).
func emulationWarning(daemon, platform string) string {
	return fmt.Sprintf("The server is %s but the local Docker is %s: the build runs under QEMU emulation, often 5-20 times slower. "+
		"Build on a %s machine, or in CI on a native runner such as GitHub's ubuntu-24.04-arm for arm64.", platform, daemon, platform)
}

func buildPlatform(ctx context.Context, h Host, configured string) (string, error) {
	if err := config.ValidatePlatform(configured); err != nil {
		return "", err
	}
	hostPlatform, err := h.Platform(ctx)
	if err != nil {
		return "", err
	}
	if configured != "auto" && configured != hostPlatform {
		return "", ui.WithHint(
			fmt.Errorf("DEPLOY_PLATFORM is %s but the host is %s", configured, hostPlatform),
			"set DEPLOY_PLATFORM=auto or "+hostPlatform)
	}
	return hostPlatform, nil
}

// Check validates the local project and checks, without changing anything, that the host
// is ready for a deploy: SSH, sudo, Docker, nginx, platform, the site's state and its ports.
// Every failure is marked ErrPreflight.
func Check(ctx context.Context, d Deps, s Site, opts CheckOptions) error {
	return mark(ErrPreflight, check(ctx, d, s, opts))
}

func check(ctx context.Context, d Deps, s Site, opts CheckOptions) error {
	con, cfg := d.Console, s.Config

	con.Stepf("Validating project files")
	p, err := validateProject(ctx, con, s, opts.AllowPublicPorts)
	if err != nil {
		return err
	}
	con.Successf("Project valid (%d build arg(s), %d backing service(s), %d sidecar(s))",
		len(p.buildArgs), len(p.inspect.BackingServices), len(p.inspect.SidecarServices))

	con.Stepf("Checking the local Docker daemon")
	daemon, err := d.Docker.CheckDaemon(ctx)
	if err != nil {
		return err
	}

	con.Stepf("Checking SSH, sudo and platform on %s", cfg.Host)
	platform, err := buildPlatform(ctx, d.Host, cfg.Platform)
	if err != nil {
		return err
	}
	mode, err := d.Host.PrivilegeMode(ctx)
	if err != nil {
		return err
	}
	if _, err := d.Host.Privileged(ctx, helper.Version, nil, nil); err != nil {
		return fmt.Errorf("privileged actions (%s): %w", mode, err)
	}
	con.Successf("SSH and privileged actions work (%s; build platform %s)", mode, platform)
	if docker.Emulated(daemon, platform) {
		con.Warnf("%s", emulationWarning(daemon, platform))
	}

	con.Stepf("Checking Docker, Docker Compose and nginx on the host")
	// `docker info` needs the daemon and access to it (the docker group), which deploys
	// need too; `docker compose version` works without either (L-07).
	out, err := d.Host.Run(ctx, "docker info --format '{{.ServerVersion}}'")
	if err != nil {
		return ui.WithHint(fmt.Errorf("%s cannot use Docker on the host: %w", cfg.User, err), "run `local-deploy init` first")
	}
	con.Infof("Docker %s", strings.TrimSpace(out))
	out, err = d.Host.Run(ctx, "docker compose version")
	if err != nil {
		return ui.WithHint(fmt.Errorf("docker compose is not available on the host: %w", err), "run `local-deploy init` first")
	}
	con.Infof("%s", strings.TrimSpace(out))
	st, err := d.Proxy.Status(ctx, s.proxySite(0, false))
	if err != nil {
		return err
	}
	if !st.ServiceActive {
		return ui.WithHint(errors.New("nginx is not running on the host"), "run `local-deploy init` first")
	}

	claimed, err := checkPeers(ctx, d.Host, cfg)
	if err != nil {
		return err
	}
	state, err := LoadState(ctx, d.Host, s.dir())
	if err != nil {
		return err
	}
	if state == nil {
		blue, green, err := allocatePorts(ctx, d.Host, cfg, nil, claimed)
		if err != nil {
			return err
		}
		con.Warnf("%s is not set up yet: `local-deploy init` would use ports %d/%d", cfg.Domain, blue, green)
		return checkEnv(con, s, config.MergeServerEnv(nil, s.AppEnv, s.Driver.Hooks.MergeEnv, cfg.EnvUnset).Merged)
	}
	if state, err = loadSite(ctx, d.Host, s); err != nil {
		return err
	}
	if err := checkPorts(cfg, state, claimed); err != nil {
		return err
	}
	merged, err := mergeSharedEnv(ctx, d.Host, s)
	if err != nil {
		return err
	}
	if err := checkEnv(con, s, merged.Merged); err != nil {
		return err
	}
	con.Successf("Host ready (blue/green ports %d/%d)", state.BluePort, state.GreenPort)
	return nil
}

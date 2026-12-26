// Package compose validates a project's docker-compose.deploy.yml and turns it into the
// file that runs on the server: the app service becomes app-blue and app-green on
// loopback ports, services using image: ${APP_IMAGE} become sidecars, and every other
// service is a backing service. It rejects settings that would break zero-downtime
// releases or expose ports publicly. It works on bytes only and never runs docker.
package compose

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/compose-spec/compose-go/v2/loader"
	"github.com/compose-spec/compose-go/v2/types"
	"gopkg.in/yaml.v3"
)

const appImageSentinel = "__LOCAL_DEPLOY_APP_IMAGE__"

// ValidationOptions controls how a user-authored docker-compose.deploy.yml is audited.
type ValidationOptions struct {
	ProjectName      string
	WorkingDir       string
	AppEnv           map[string]string
	AllowPublicPorts bool
}

// Inspection captures the validated classification of services and bind-mount paths
// discovered in a user's deployment Compose file.
type Inspection struct {
	BackingServices []string
	SidecarServices []string
	BindMountPaths  []string
	Warnings        []string
}

// ValidateFile reads and validates a deployment Compose file on disk.
func ValidateFile(ctx context.Context, composePath string, opts ValidationOptions) (Inspection, error) {
	data, err := os.ReadFile(composePath)
	if err != nil {
		return Inspection{}, fmt.Errorf("read compose file %q: %w", composePath, err)
	}
	return ValidateBytes(ctx, data, opts)
}

// ValidateBytes parses and validates deployment Compose YAML bytes:
//   - Requires a service named `app` (and forbids pre-existing `app-blue` / `app-green`).
//   - Rejects `build:` on non-`app` services (workers reuse `image: ${APP_IMAGE}`).
//   - Rejects container_name on non-`app` services.
//   - Rejects non-loopback (127.0.0.1 or ::1) host port bindings on non-`app` services unless AllowPublicPorts is true.
//   - Classifies non-`app` services into BackingServices vs. SidecarServices (services using image: ${APP_IMAGE}).
//   - Extracts host bind-mount paths and rejects `..` directory traversal on relative paths.
//   - Warns about project files that services use on the server, where only the image goes.
func ValidateBytes(ctx context.Context, data []byte, opts ValidationOptions) (Inspection, error) {
	var rawDoc map[string]any
	if err := yaml.Unmarshal(data, &rawDoc); err != nil {
		return Inspection{}, fmt.Errorf("parse compose YAML: %w", err)
	}
	if len(rawDoc) == 0 {
		return Inspection{}, errors.New("compose file is empty")
	}

	rawServices, ok := rawDoc["services"].(map[string]any)
	if !ok || len(rawServices) == 0 {
		return Inspection{}, errors.New("compose file must define a non-empty `services` section")
	}
	if _, hasApp := rawServices["app"]; !hasApp {
		return Inspection{}, errors.New("compose file must define an `app` service")
	}
	for _, reserved := range []string{"app-blue", "app-green"} {
		if _, exists := rawServices[reserved]; exists {
			return Inspection{}, fmt.Errorf("service name %q is reserved by local-deploy for blue-green switching", reserved)
		}
	}

	rawSidecars := make(map[string]bool)
	for svcName, svcVal := range rawServices {
		svcMap, ok := svcVal.(map[string]any)
		if !ok {
			return Inspection{}, fmt.Errorf("service %q definition must be a YAML mapping", svcName)
		}
		if svcName == "app" {
			continue
		}
		if _, hasBuild := svcMap["build"]; hasBuild {
			return Inspection{}, fmt.Errorf(
				"non-app service %q cannot use `build:`; use a fixed upstream image or `image: ${APP_IMAGE}` to reuse the built app image",
				svcName,
			)
		}
		imgVal, _ := svcMap["image"].(string)
		if strings.TrimSpace(imgVal) == "" {
			return Inspection{}, fmt.Errorf("non-app service %q must specify `image:`", svcName)
		}
		if isAppImageReference(imgVal) {
			rawSidecars[svcName] = true
		}
	}

	env := make(types.Mapping, len(opts.AppEnv)+1)
	maps.Copy(env, opts.AppEnv)
	env["APP_IMAGE"] = appImageSentinel

	projectName := strings.TrimSpace(opts.ProjectName)
	if projectName == "" {
		projectName = "local-deploy-validate"
	}

	details := types.ConfigDetails{
		WorkingDir: opts.WorkingDir,
		ConfigFiles: []types.ConfigFile{
			{
				Filename: "docker-compose.deploy.yml",
				Content:  data,
			},
		},
		Environment: env,
	}

	proj, err := loader.LoadWithContext(ctx, details, func(o *loader.Options) {
		o.SetProjectName(projectName, true)
		o.ResolvePaths = false
		o.SkipResolveEnvironment = true
	})
	if err != nil {
		return Inspection{}, fmt.Errorf("validate compose schema: %w", err)
	}

	var backing, sidecars, bindPaths, warnings []string
	seenBind := make(map[string]bool)

	appSvc, err := proj.GetService("app")
	if err != nil {
		return Inspection{}, errors.New("compose file must define an `app` service")
	}
	if len(appSvc.Ports) > 0 {
		warnings = append(warnings, "ports on `app` are ignored and replaced automatically with 127.0.0.1 blue/green host ports")
	}

	serviceNames := make([]string, 0, len(proj.Services))
	for name := range proj.Services {
		serviceNames = append(serviceNames, name)
	}
	slices.Sort(serviceNames)

	for _, name := range serviceNames {
		svc := proj.Services[name]

		if name != "app" {
			// Container names are global on the host: a fixed name collides with other sites
			// and with the next release of this one.
			if svc.ContainerName != "" {
				return Inspection{}, fmt.Errorf("service %q sets container_name %q: remove it; compose names containers per site", name, svc.ContainerName)
			}
			if rawSidecars[name] || svc.Image == appImageSentinel {
				sidecars = append(sidecars, name)
			} else {
				backing = append(backing, name)
			}

			if !opts.AllowPublicPorts {
				if err := checkServicePortsSafe(name, svc.Ports); err != nil {
					return Inspection{}, err
				}
			}
		}

		for _, vol := range svc.Volumes {
			if vol.Type != types.VolumeTypeBind || strings.TrimSpace(vol.Source) == "" {
				continue
			}
			src := strings.TrimSpace(vol.Source)
			if err := validateBindSource(name, src); err != nil {
				return Inspection{}, err
			}
			if !seenBind[src] {
				seenBind[src] = true
				bindPaths = append(bindPaths, src)
			}
			if inProject(src) {
				warnings = append(warnings, fmt.Sprintf("service %q mounts %s, which is not sent to the server, where Docker creates an empty directory instead: "+
					"keep data under ./data, and put files into an image", name, src))
			}
		}
		for _, f := range svc.EnvFiles {
			if inProject(f.Path) {
				warnings = append(warnings, fmt.Sprintf("service %q loads env_file %s, which is not sent to the server: "+
					"put the variables in .env.deploy.<env>, which every app container gets", name, f.Path))
			}
		}
	}

	slices.Sort(bindPaths)
	return Inspection{
		BackingServices: backing,
		SidecarServices: sidecars,
		BindMountPaths:  bindPaths,
		Warnings:        warnings,
	}, nil
}

func checkServicePortsSafe(serviceName string, ports []types.ServicePortConfig) error {
	for _, p := range ports {
		hostIP := strings.Trim(strings.TrimSpace(p.HostIP), "[]")
		if hostIP == "127.0.0.1" || hostIP == "::1" { // loopback only
			continue
		}
		shownIP := hostIP
		if shownIP == "" {
			shownIP = "0.0.0.0"
		}
		pub := p.Published
		if pub == "" {
			pub = "<random>"
		}
		return fmt.Errorf(
			"unsafe public port binding on service %q (%s:%s->%d) bypasses the firewall: bind to 127.0.0.1:%s:%d, remove ports: and use the compose network, or pass --allow-public-ports",
			serviceName, shownIP, pub, p.Target, p.Published, p.Target,
		)
	}
	return nil
}

func validateBindSource(serviceName, src string) error {
	if strings.HasPrefix(src, "/") {
		return nil
	}
	cleaned := path.Clean(src)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return fmt.Errorf(
			"service %q bind-mount source %q escapes the deployment directory via `..`; keep relative paths inside `./data/`",
			serviceName, src,
		)
	}
	return nil
}

// inProject reports whether a path in the compose file means a file of the project, rather
// than the site's data/ or shared/ directory or an absolute path on the server.
func inProject(p string) bool {
	p = path.Clean(p)
	first, _, _ := strings.Cut(p, "/")
	return !path.IsAbs(p) && first != "data" && first != "shared" && first != "~"
}

func isAppImageReference(img string) bool {
	trimmed := strings.TrimSpace(img)
	return trimmed == "${APP_IMAGE}" || trimmed == "$APP_IMAGE"
}

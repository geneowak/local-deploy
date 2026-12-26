package compose

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"time"

	"gopkg.in/yaml.v3"
)

// DefaultEnvFile is the runtime env file every app container loads, relative to the site directory.
const DefaultEnvFile = "./shared/.env"

// TransformOptions parameterizes the server-side blue/green/sidecar Compose transformation.
type TransformOptions struct {
	ProjectName      string
	BluePort         int
	GreenPort        int
	ContainerPort    int
	StopGracePeriod  time.Duration
	AppEnv           map[string]string
	AllowPublicPorts bool
	// EnvFile is the env file app containers load; empty means DefaultEnvFile. A release
	// stages its compose file with the staged env file, ./shared/.env.next.
	EnvFile string
}

// TransformResult holds the deterministic server-side docker-compose.yml bytes and service breakdown.
type TransformResult struct {
	YAML            []byte
	BackingServices []string
	SidecarServices []string
	BindMountPaths  []string
	Warnings        []string
}

// Transform validates userComposeYAML and transforms it into a server-ready Compose file with:
//   - `app-blue` (profile "blue", 127.0.0.1:<BluePort>:<ContainerPort>, image: ${APP_IMAGE}, ./shared/.env)
//   - `app-green` (profile "green", 127.0.0.1:<GreenPort>:<ContainerPort>, image: ${APP_IMAGE}, ./shared/.env)
//   - Backing services kept in the default profile with `restart: unless-stopped`
//   - Sidecars (`image: ${APP_IMAGE}`) placed in profile "sidecars" with `./shared/.env`
//     and any `depends_on: app` removed since `app` runs in isolated blue/green profiles.
//
// The app and the sidecars get StopGracePeriod unless they set stop_grace_period, so that
// a queue worker can finish its job; Docker's default is 10 seconds.
func Transform(ctx context.Context, userComposeYAML []byte, opts TransformOptions) (TransformResult, error) {
	if opts.BluePort < 1024 || opts.GreenPort < 1024 || opts.BluePort == opts.GreenPort {
		return TransformResult{}, fmt.Errorf(
			"invalid blue/green ports (%d, %d): both must be distinct ports >= 1024",
			opts.BluePort, opts.GreenPort,
		)
	}
	if opts.ContainerPort < 1 || opts.ContainerPort > 65535 {
		return TransformResult{}, fmt.Errorf("invalid container port %d", opts.ContainerPort)
	}

	inspection, err := ValidateBytes(ctx, userComposeYAML, ValidationOptions{
		ProjectName:      opts.ProjectName,
		AppEnv:           opts.AppEnv,
		AllowPublicPorts: opts.AllowPublicPorts,
	})
	if err != nil {
		return TransformResult{}, err
	}

	var doc map[string]any
	if err := yaml.Unmarshal(userComposeYAML, &doc); err != nil {
		return TransformResult{}, fmt.Errorf("unmarshal compose YAML: %w", err)
	}

	// Remove deprecated `version` attribute if present in older user files.
	delete(doc, "version")
	if opts.ProjectName != "" {
		doc["name"] = opts.ProjectName
	}

	envFile := opts.EnvFile
	if envFile == "" {
		envFile = DefaultEnvFile
	}
	rawServices := doc["services"].(map[string]any)
	appTemplate := rawServices["app"].(map[string]any)

	outServices := make(map[string]any, len(rawServices)+1)

	outServices["app-blue"] = buildSlotService(appTemplate, "blue", opts.BluePort, opts.ContainerPort, opts.StopGracePeriod, envFile)
	outServices["app-green"] = buildSlotService(appTemplate, "green", opts.GreenPort, opts.ContainerPort, opts.StopGracePeriod, envFile)

	sidecarSet := make(map[string]bool, len(inspection.SidecarServices))
	for _, s := range inspection.SidecarServices {
		sidecarSet[s] = true
	}

	serviceNames := make([]string, 0, len(rawServices))
	for name := range rawServices {
		if name != "app" {
			serviceNames = append(serviceNames, name)
		}
	}
	slices.Sort(serviceNames)

	for _, name := range serviceNames {
		svc := deepCopyMap(rawServices[name].(map[string]any))
		ensureDefaultRestart(svc)
		stripAppDependsOn(svc)

		if sidecarSet[name] {
			svc["image"] = "${APP_IMAGE}"
			svc["profiles"] = []string{"sidecars"}
			svc["env_file"] = prependUniqueEnvFile(svc["env_file"], envFile)
			ensureStopGracePeriod(svc, opts.StopGracePeriod)
		}

		outServices[name] = svc
	}

	doc["services"] = outServices

	rendered, err := marshalDeterministicYAML(doc)
	if err != nil {
		return TransformResult{}, fmt.Errorf("marshal transformed compose YAML: %w", err)
	}

	return TransformResult{
		YAML:            rendered,
		BackingServices: inspection.BackingServices,
		SidecarServices: inspection.SidecarServices,
		BindMountPaths:  inspection.BindMountPaths,
		Warnings:        inspection.Warnings,
	}, nil
}

func buildSlotService(
	appBase map[string]any,
	slot string,
	hostPort int,
	containerPort int,
	stopGrace time.Duration,
	envFile string,
) map[string]any {
	svc := deepCopyMap(appBase)
	delete(svc, "build")
	delete(svc, "container_name")

	svc["image"] = "${APP_IMAGE}"
	svc["profiles"] = []string{slot}
	svc["ports"] = []string{fmt.Sprintf("127.0.0.1:%d:%d", hostPort, containerPort)}
	svc["env_file"] = prependUniqueEnvFile(svc["env_file"], envFile)
	ensureDefaultRestart(svc)
	ensureStopGracePeriod(svc, stopGrace)

	return svc
}

func ensureStopGracePeriod(svc map[string]any, grace time.Duration) {
	if _, ok := svc["stop_grace_period"]; !ok && grace > 0 {
		svc["stop_grace_period"] = grace.String()
	}
}

func ensureDefaultRestart(svc map[string]any) {
	if _, ok := svc["restart"]; !ok {
		svc["restart"] = "unless-stopped"
	}
}

// prependUniqueEnvFile returns the env_file list with required first. Existing entries, in
// the short or the long form (path, required, format), follow in their order.
func prependUniqueEnvFile(existing any, required string) []any {
	out := []any{required}
	entries, ok := existing.([]any)
	if !ok {
		entries = []any{existing}
	}
	for _, e := range entries {
		if e != nil && e != "" && e != required {
			out = append(out, e)
		}
	}
	return out
}

func stripAppDependsOn(svc map[string]any) {
	raw, exists := svc["depends_on"]
	if !exists {
		return
	}
	switch dep := raw.(type) {
	case []any:
		var kept []any
		for _, item := range dep {
			if s, ok := item.(string); ok && s == "app" {
				continue
			}
			kept = append(kept, item)
		}
		if len(kept) == 0 {
			delete(svc, "depends_on")
		} else {
			svc["depends_on"] = kept
		}
	case map[string]any:
		delete(dep, "app")
		if len(dep) == 0 {
			delete(svc, "depends_on")
		} else {
			svc["depends_on"] = dep
		}
	}
}

func deepCopyMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = deepCopyValue(v)
	}
	return out
}

func deepCopyValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return deepCopyMap(val)
	case []any:
		cp := make([]any, len(val))
		for i, elem := range val {
			cp[i] = deepCopyValue(elem)
		}
		return cp
	case []string:
		cp := make([]string, len(val))
		copy(cp, val)
		return cp
	default:
		return val
	}
}

func marshalDeterministicYAML(doc map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/drivers"
	"github.com/geneowak/local-deploy/internal/proxy"
	"github.com/geneowak/local-deploy/internal/transport"
	"github.com/geneowak/local-deploy/internal/ui"
)

// StatusOptions configures `local-deploy <app> status`.
type StatusOptions struct {
	Driver  drivers.AppDriver
	Config  *config.Config
	Client  HostClient
	Proxy   proxy.ReverseProxy
	Console *ui.Console
	Out     io.Writer
	JSON    bool
}

// ContainerStatus summarizes a single Compose service container inspected on the server.
type ContainerStatus struct {
	Service string `json:"service"`
	Name    string `json:"name"`
	State   string `json:"state"`
	Status  string `json:"status"`
}

// SlotHealth summarizes HTTP reachability of a blue or green application slot.
type SlotHealth struct {
	Slot      string `json:"slot"`
	Port      int    `json:"port"`
	Running   bool   `json:"running"`
	Healthy   bool   `json:"healthy"`
	LatencyMS int64  `json:"latency_ms,omitempty"`
}

// StatusReport is the structured payload returned (and optionally serialized as JSON) by RunStatus.
type StatusReport struct {
	Initialized bool              `json:"initialized"`
	State       *State            `json:"state,omitempty"`
	Proxy       proxy.Status      `json:"proxy"`
	Blue        SlotHealth        `json:"blue"`
	Green       SlotHealth        `json:"green"`
	Services    []ContainerStatus `json:"services"`
	Images      []string          `json:"images"`
}

// RunStatus inspects remote state.json, running Compose services, live slot HTTP health,
// reverse-proxy / Let's Encrypt certificate expiry, and retained Docker image tags.
func RunStatus(ctx context.Context, opts StatusOptions) (*StatusReport, error) {
	con := opts.Console
	if con == nil {
		con = ui.NewConsole(opts.Out, true)
	}
	out := opts.Out
	if out == nil {
		out = con.Writer()
	}
	revProxy := opts.Proxy
	if revProxy == nil {
		var err error
		revProxy, err = proxy.New(opts.Config.WebServer)
		if err != nil {
			return nil, err
		}
	}

	appDir := opts.Config.AppDeployDir()
	state, err := LoadState(ctx, opts.Client, appDir)
	if err != nil {
		return nil, err
	}

	proxySt, err := revProxy.CheckStatus(ctx, opts.Client, opts.Config.Domain, opts.Config.SanitizedDomain)
	if err != nil {
		return nil, err
	}

	report := &StatusReport{
		Initialized: state != nil,
		State:       state,
		Proxy:       proxySt,
		Blue:        SlotHealth{Slot: "blue"},
		Green:       SlotHealth{Slot: "green"},
	}

	if state != nil {
		report.Blue.Port = state.BluePort
		report.Green.Port = state.GreenPort
		report.Services = inspectComposeContainers(ctx, opts.Client, appDir)
		report.Images = listAppImages(ctx, opts.Client, opts.Config.SanitizedDomain)

		for _, svc := range report.Services {
			isRunning := strings.EqualFold(svc.State, "running")
			if svc.Service == "app-blue" && isRunning {
				report.Blue.Running = true
				if lat, hErr := PollHealth(ctx, opts.Client.DialTCP, PollOptions{
					Port:     state.BluePort,
					Path:     opts.Config.HealthPath,
					Interval: 500 * time.Millisecond,
					Timeout:  2 * time.Second,
				}); hErr == nil {
					report.Blue.Healthy = true
					report.Blue.LatencyMS = lat.Milliseconds()
				}
			}
			if svc.Service == "app-green" && isRunning {
				report.Green.Running = true
				if lat, hErr := PollHealth(ctx, opts.Client.DialTCP, PollOptions{
					Port:     state.GreenPort,
					Path:     opts.Config.HealthPath,
					Interval: 500 * time.Millisecond,
					Timeout:  2 * time.Second,
				}); hErr == nil {
					report.Green.Healthy = true
					report.Green.LatencyMS = lat.Milliseconds()
				}
			}
		}
	}

	if opts.JSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return nil, fmt.Errorf("encode status JSON: %w", err)
		}
		return report, nil
	}

	fmt.Fprintln(out, con.RenderCard(fmt.Sprintf("Deployment Status: %s", opts.Config.Domain), formatStatusText(report, opts.Config)))
	return report, nil
}

func inspectComposeContainers(ctx context.Context, client HostClient, appDir string) []ContainerStatus {
	cmd := fmt.Sprintf(
		"if [ -f %s ]; then cd %s && APP_IMAGE=unused docker compose --env-file shared/.env --profile blue --profile green --profile sidecars ps -a --format json 2>/dev/null || true; fi",
		transport.ShellQuote(appDir+"/docker-compose.yml"),
		transport.ShellQuote(appDir),
	)
	out, err := client.Run(ctx, cmd)
	if err != nil || strings.TrimSpace(out) == "" {
		return nil
	}

	var list []ContainerStatus
	for _, line := range strings.Split(out, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
			continue
		}
		var raw struct {
			Service string `json:"Service"`
			Name    string `json:"Name"`
			State   string `json:"State"`
			Status  string `json:"Status"`
		}
		if err := json.Unmarshal([]byte(trimmed), &raw); err == nil && raw.Service != "" {
			list = append(list, ContainerStatus{
				Service: raw.Service,
				Name:    raw.Name,
				State:   raw.State,
				Status:  raw.Status,
			})
		}
	}
	return list
}

func listAppImages(ctx context.Context, client HostClient, sanitizedDomain string) []string {
	repo := sanitizedDomain + "-app"
	cmd := fmt.Sprintf("docker image ls %s --format '{{.Repository}}:{{.Tag}}' 2>/dev/null || true", transport.ShellQuote(repo))
	out, err := client.Run(ctx, cmd)
	if err != nil {
		return nil
	}
	var tags []string
	for _, line := range strings.Split(out, "\n") {
		tag := strings.TrimSpace(line)
		if tag != "" && !strings.HasSuffix(tag, ":<none>") {
			tags = append(tags, tag)
		}
	}
	return tags
}

func formatStatusText(r *StatusReport, cfg *config.Config) string {
	if !r.Initialized || r.State == nil {
		return fmt.Sprintf("Status:      uninitialized (run `init` to bootstrap %s)\nWebserver:   %s (active=%v)",
			cfg.Host, cfg.WebServer, r.Proxy.ServiceActive)
	}

	sslDesc := "disabled (HTTP)"
	if r.State.SSLEnabled {
		sslDesc = "enabled (HTTPS)"
		if !r.Proxy.CertExpiresAt.IsZero() {
			sslDesc = fmt.Sprintf("enabled (expires %s)", r.Proxy.CertExpiresAt.Format("2006-01-02"))
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Status:      %s\n", r.State.Status)
	fmt.Fprintf(&b, "App Type:    %s\n", r.State.AppType)
	fmt.Fprintf(&b, "Active Slot: %s (%s)\n", emptyDash(r.State.ActiveSlot), emptyDash(r.State.ActiveImage))
	fmt.Fprintf(&b, "Prev Slot:   %s (%s)\n", emptyDash(r.State.PreviousSlot), emptyDash(r.State.PreviousImage))
	fmt.Fprintf(&b, "Ports:       blue=%d (healthy=%v), green=%d (healthy=%v)\n",
		r.Blue.Port, r.Blue.Healthy, r.Green.Port, r.Green.Healthy)
	fmt.Fprintf(&b, "Webserver:   %s (running=%v, site=%v)\n",
		r.State.WebServer, r.Proxy.ServiceActive, r.Proxy.SiteConfigured)
	fmt.Fprintf(&b, "SSL:         %s\n", sslDesc)
	fmt.Fprintf(&b, "Images Kept: %d", len(r.Images))
	return b.String()
}

func emptyDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

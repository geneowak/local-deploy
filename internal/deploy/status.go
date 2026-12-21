package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/geneowak/local-deploy/internal/proxy"
)

// ContainerStatus is one compose container on the host.
type ContainerStatus struct {
	Service string `json:"service"`
	Name    string `json:"name"`
	State   string `json:"state"`
	Status  string `json:"status"`
}

// SlotHealth reports whether a slot's container runs and answers its health check.
type SlotHealth struct {
	Slot      Slot  `json:"slot"`
	Port      int   `json:"port"`
	Running   bool  `json:"running"`
	Healthy   bool  `json:"healthy"`
	LatencyMS int64 `json:"latency_ms,omitempty"`
}

// StatusReport is the output of Status; `status --json` prints it as JSON.
type StatusReport struct {
	Initialized bool              `json:"initialized"`
	Privilege   string            `json:"privilege"` // helper, sudo-nopasswd, sudo or unavailable
	State       *State            `json:"state,omitempty"`
	Proxy       proxy.Status      `json:"proxy"`
	Blue        SlotHealth        `json:"blue"`
	Green       SlotHealth        `json:"green"`
	Services    []ContainerStatus `json:"services"`
	Images      []string          `json:"images"`
}

// Status reports the site's state, containers, slot health, nginx and certificate status,
// and the image tags kept on the host. It changes nothing.
func Status(ctx context.Context, d Deps, s Site) (*StatusReport, error) {
	cfg, h := s.Config, d.Host
	st, err := LoadState(ctx, h, s.dir())
	if err != nil {
		return nil, err
	}
	if st != nil {
		if st, err = loadSite(ctx, h, s); err != nil {
			return nil, err
		}
	}
	proxyStatus, err := d.Proxy.Status(ctx, s.proxySite(0, false))
	if err != nil {
		return nil, err
	}
	privilege, err := h.PrivilegeMode(ctx)
	if err != nil { // DEPLOY_PRIVILEGE=helper without the helper; status still reports the rest
		privilege = "unavailable"
	}
	r := &StatusReport{
		Initialized: st != nil,
		Privilege:   privilege,
		State:       st,
		Proxy:       proxyStatus,
		Blue:        SlotHealth{Slot: Blue},
		Green:       SlotHealth{Slot: Green},
	}
	if st == nil {
		return r, nil
	}
	r.Services = containers(ctx, h, s.dir())
	r.Images = appImages(ctx, h, cfg)
	for _, slot := range []*SlotHealth{&r.Blue, &r.Green} {
		slot.Port = st.Port(slot.Slot)
		for _, c := range r.Services {
			if c.Service == slot.Slot.Service() && strings.EqualFold(c.State, "running") {
				slot.Running = true
			}
		}
		if !slot.Running {
			continue
		}
		quick := PollOptions{Port: slot.Port, Path: cfg.HealthPath, Interval: 500 * time.Millisecond, Timeout: 2 * time.Second}
		if latency, err := PollHealth(ctx, h.DialTCP, quick); err == nil {
			slot.Healthy, slot.LatencyMS = true, latency.Milliseconds()
		}
	}
	return r, nil
}

func containers(ctx context.Context, h Host, siteDir string) []ContainerStatus {
	cmd := fmt.Sprintf("[ -f %s ] && %s 2>/dev/null || true",
		quote(siteDir+"/docker-compose.yml"), siteCompose(siteDir, "", allProfiles...).String("ps", "-a", "--format", "json"))
	out, err := h.Run(ctx, cmd)
	if err != nil {
		return nil
	}
	var list []ContainerStatus
	for line := range strings.Lines(out) {
		var c struct{ Service, Name, State, Status string }
		if json.Unmarshal([]byte(line), &c) == nil && c.Service != "" {
			list = append(list, ContainerStatus(c))
		}
	}
	return list
}

// Text formats the report for a terminal.
func (r *StatusReport) Text() string {
	if r.State == nil {
		return fmt.Sprintf("Status:      not initialized (run `local-deploy init`)\nnginx:       running=%v\nPrivileges:  %s", r.Proxy.ServiceActive, r.Privilege)
	}
	st := r.State
	tls := "off (HTTP only)"
	if st.SSLEnabled {
		tls = "on"
		if !r.Proxy.CertExpiresAt.IsZero() {
			tls = "on (certificate expires " + r.Proxy.CertExpiresAt.Format("2006-01-02") + ")"
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Status:      %s\n", st.Status)
	fmt.Fprintf(&b, "App:         %s\n", st.AppType)
	fmt.Fprintf(&b, "Active:      %s (%s)\n", dash(string(st.ActiveSlot)), dash(st.ActiveImage))
	fmt.Fprintf(&b, "Previous:    %s (%s)\n", dash(string(st.PreviousSlot)), dash(st.PreviousImage))
	fmt.Fprintf(&b, "Ports:       blue=%d (healthy=%v), green=%d (healthy=%v)\n", r.Blue.Port, r.Blue.Healthy, r.Green.Port, r.Green.Healthy)
	fmt.Fprintf(&b, "nginx:       running=%v, site=%v\n", r.Proxy.ServiceActive, r.Proxy.SiteConfigured)
	fmt.Fprintf(&b, "HTTPS:       %s\n", tls)
	fmt.Fprintf(&b, "Privileges:  %s\n", r.Privilege)
	fmt.Fprintf(&b, "Images kept: %d", len(r.Images))
	return b.String()
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

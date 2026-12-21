package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/geneowak/local-deploy/internal/config"
)

// Slot is one of the two release slots: traffic goes to one while the other receives the
// next release.
type Slot string

const (
	Blue  Slot = "blue"
	Green Slot = "green"
)

// Other returns the opposite slot.
func (s Slot) Other() Slot {
	if s == Blue {
		return Green
	}
	return Blue
}

// Service is the slot's compose service name.
func (s Slot) Service() string { return "app-" + string(s) }

// SiteStatus is a site's lifecycle state.
type SiteStatus string

const (
	StatusInitialized SiteStatus = "initialized" // init ran; nothing deployed yet
	StatusActive      SiteStatus = "active"      // a release is serving traffic
	StatusDestroyed   SiteStatus = "destroyed"   // destroy ran; data is kept and deploy restores the site
)

// Automatic blue/green port allocation uses pairs in this range.
const (
	portRangeStart = 8080
	portRangeEnd   = 9998
)

// State is the site's <site dir>/state.json.
type State struct {
	AppType         string     `json:"app_type"`
	WebServer       string     `json:"webserver"`
	Status          SiteStatus `json:"status"`
	Domain          string     `json:"domain"`
	DomainAliases   []string   `json:"domain_aliases,omitempty"`
	RedirectAliases bool       `json:"redirect_aliases"`
	SanitizedDomain string     `json:"sanitized_domain"`
	BluePort        int        `json:"blue_port"`
	GreenPort       int        `json:"green_port"`
	ContainerPort   int        `json:"container_port"`
	ActiveSlot      Slot       `json:"active_slot"`
	ActiveImage     string     `json:"active_image"`
	PreviousSlot    Slot       `json:"previous_slot"`
	PreviousImage   string     `json:"previous_image"`
	SSLEnabled      bool       `json:"ssl_enabled"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

// Port returns the host port of slot, or 0 for an unknown slot.
func (s *State) Port(slot Slot) int {
	switch slot {
	case Blue:
		return s.BluePort
	case Green:
		return s.GreenPort
	}
	return 0
}

// ActivePort returns the host port serving traffic, or 0 if nothing is active.
func (s *State) ActivePort() int { return s.Port(s.ActiveSlot) }

// NextSlot returns the slot the next release goes to: the inactive one, blue at first.
func (s *State) NextSlot() Slot {
	if s.ActiveSlot == "" {
		return Blue
	}
	return s.ActiveSlot.Other()
}

func statePath(siteDir string) string { return path.Join(siteDir, "state.json") }

// LoadState reads the site's state.json. It returns nil, nil if the site has no state yet.
func LoadState(ctx context.Context, h Host, siteDir string) (*State, error) {
	raw, err := h.ReadFile(ctx, statePath(siteDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var st State
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("parse %s: %w", statePath(siteDir), err)
	}
	return &st, nil
}

// SaveState atomically replaces the site's state.json.
func SaveState(ctx context.Context, h Host, siteDir string, st *State) error {
	st.UpdatedAt = time.Now().UTC()
	payload, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	return h.WriteFile(ctx, statePath(siteDir), append(payload, '\n'), 0o644)
}

const stateSeparator = "---local-deploy-state---"

// peerStates loads the state of every other site under deployPath.
func peerStates(ctx context.Context, h Host, deployPath, self string) ([]State, error) {
	cmd := fmt.Sprintf(`for f in %s/*/state.json; do [ -f "$f" ] && cat "$f" && printf '\n%s\n'; done; true`,
		quote(deployPath), stateSeparator)
	out, err := h.Run(ctx, cmd)
	if err != nil {
		return nil, fmt.Errorf("read other sites' state: %w", err)
	}
	var peers []State
	for chunk := range strings.SplitSeq(out, stateSeparator) {
		var st State
		if strings.TrimSpace(chunk) == "" || json.Unmarshal([]byte(chunk), &st) != nil {
			continue // a damaged peer must not block this site
		}
		if st.SanitizedDomain != self {
			peers = append(peers, st)
		}
	}
	return peers, nil
}

// AllocatePorts returns the site's blue and green host ports. It rejects domains and ports
// claimed by other sites on the host, and a different web server. Explicit
// DEPLOY_BLUE_PORT/DEPLOY_GREEN_PORT win; otherwise the site keeps the ports in its state, or
// gets the lowest free pair from 8080/8081 that no process listens on.
func AllocatePorts(ctx context.Context, h Host, cfg *config.Config, existing *State) (blue, green int, err error) {
	peers, err := peerStates(ctx, h, cfg.DeployPath, cfg.SanitizedDomain)
	if err != nil {
		return 0, 0, err
	}
	claimedPorts := map[int]string{}
	claimedDomains := map[string]string{}
	for _, peer := range peers {
		if peer.WebServer != "" && peer.WebServer != cfg.WebServer {
			return 0, 0, fmt.Errorf("web server conflict: %s uses %s on this host, but %s is configured for %s",
				peer.Domain, peer.WebServer, cfg.Domain, cfg.WebServer)
		}
		for _, p := range []int{peer.BluePort, peer.GreenPort} {
			if p > 0 {
				claimedPorts[p] = peer.Domain
			}
		}
		for _, d := range append([]string{peer.Domain}, peer.DomainAliases...) {
			if d != "" {
				claimedDomains[d] = peer.Domain
			}
		}
	}
	for _, d := range cfg.AllDomains() {
		if owner, taken := claimedDomains[d]; taken {
			return 0, 0, fmt.Errorf("domain %s is already used on this host by the %s site", d, owner)
		}
	}

	listening, err := listeningPorts(ctx, h)
	if err != nil {
		return 0, 0, err
	}
	if existing != nil { // our own running slots are not conflicts
		delete(listening, existing.BluePort)
		delete(listening, existing.GreenPort)
	}
	free := func(p int) bool {
		_, claimed := claimedPorts[p]
		return !claimed && !listening[p]
	}

	if cfg.BluePort != 0 && cfg.GreenPort != 0 {
		for _, p := range []int{cfg.BluePort, cfg.GreenPort} {
			if owner, taken := claimedPorts[p]; taken {
				return 0, 0, fmt.Errorf("port %d is already used by the %s site", p, owner)
			}
			if listening[p] {
				return 0, 0, fmt.Errorf("port %d is already in use by another process on %s", p, cfg.Host)
			}
		}
		return cfg.BluePort, cfg.GreenPort, nil
	}
	if existing != nil && existing.BluePort > 0 && existing.GreenPort > 0 {
		_, blueTaken := claimedPorts[existing.BluePort]
		_, greenTaken := claimedPorts[existing.GreenPort]
		if !blueTaken && !greenTaken {
			return existing.BluePort, existing.GreenPort, nil
		}
	}
	for base := portRangeStart; base <= portRangeEnd; base += 2 {
		if free(base) && free(base+1) {
			return base, base + 1, nil
		}
	}
	return 0, 0, fmt.Errorf("no free blue/green port pair between %d and %d", portRangeStart, portRangeEnd+1)
}

// listeningPorts returns the TCP ports with a listener on the host.
func listeningPorts(ctx context.Context, h Host) (map[int]bool, error) {
	out, err := h.Run(ctx, "ss -tlnH 2>/dev/null | awk '{print $4}' || true")
	if err != nil {
		return nil, fmt.Errorf("list listening ports: %w", err)
	}
	ports := map[int]bool{}
	for line := range strings.Lines(out) {
		addr := strings.TrimSpace(line)
		i := strings.LastIndexByte(addr, ':')
		if i < 0 {
			continue
		}
		if p, err := strconv.Atoi(addr[i+1:]); err == nil && p > 0 {
			ports[p] = true
		}
	}
	return ports, nil
}

// appImages lists the site's image tags on the host, newest first.
func appImages(ctx context.Context, h Host, cfg *config.Config) []string {
	out, err := h.Run(ctx, fmt.Sprintf("docker image ls %s --format '{{.Repository}}:{{.Tag}}' 2>/dev/null || true",
		quote(cfg.SanitizedDomain+"-app")))
	if err != nil {
		return nil
	}
	var tags []string
	for line := range strings.Lines(out) {
		if tag := strings.TrimSpace(line); tag != "" && !strings.HasSuffix(tag, ":<none>") {
			tags = append(tags, tag)
		}
	}
	return tags
}

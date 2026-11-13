package server

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/transport"
)

const (
	StatusInitialized = "initialized"
	StatusActive      = "active"
	StatusDestroyed   = "destroyed"

	defaultPortRangeStart = 8080
	defaultPortRangeEnd   = 9998
)

// State represents `/opt/deployments/<sanitized-domain>/state.json`.
type State struct {
	AppType         string    `json:"app_type"`
	WebServer       string    `json:"webserver"`
	Status          string    `json:"status"`
	Domain          string    `json:"domain"`
	DomainAliases   []string  `json:"domain_aliases,omitempty"`
	RedirectAliases bool      `json:"redirect_aliases"`
	SanitizedDomain string    `json:"sanitized_domain"`
	BluePort        int       `json:"blue_port"`
	GreenPort       int       `json:"green_port"`
	ContainerPort   int       `json:"container_port"`
	ActiveSlot      string    `json:"active_slot"`
	ActiveImage     string    `json:"active_image"`
	PreviousSlot    string    `json:"previous_slot"`
	PreviousImage   string    `json:"previous_image"`
	SSLEnabled      bool      `json:"ssl_enabled"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// ActiveHostPort returns the host port corresponding to ActiveSlot (0 if none).
func (s *State) ActiveHostPort() int {
	switch s.ActiveSlot {
	case "blue":
		return s.BluePort
	case "green":
		return s.GreenPort
	default:
		return 0
	}
}

// InactiveSlot returns the target slot for the next blue-green deployment ("blue" on initial deploy).
func (s *State) InactiveSlot() (slot string, port int) {
	if s.ActiveSlot == "blue" {
		return "green", s.GreenPort
	}
	return "blue", s.BluePort
}

// SlotPort returns the host port assigned to the named slot.
func (s *State) SlotPort(slot string) int {
	if slot == "green" {
		return s.GreenPort
	}
	return s.BluePort
}

func stateFilePath(appDeployDir string) string {
	return path.Join(appDeployDir, "state.json")
}

// LoadState reads state.json from appDeployDir, returning (nil, nil) if the domain has not been initialized yet.
func LoadState(ctx context.Context, client HostClient, appDeployDir string) (*State, error) {
	raw, exists, err := ReadRemoteFileIfExists(ctx, client, stateFilePath(appDeployDir))
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}
	var st State
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return nil, fmt.Errorf("parse remote state.json: %w", err)
	}
	return &st, nil
}

// SaveState writes st atomically to `<appDeployDir>/state.json`.
func SaveState(ctx context.Context, client HostClient, appDeployDir string, st *State) error {
	st.UpdatedAt = time.Now().UTC()
	payload, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state.json: %w", err)
	}
	payload = append(payload, '\n')
	return WriteRemoteFile(ctx, client, stateFilePath(appDeployDir), payload, "0644")
}

// ScanPeerStates loads state.json from all other deployed domains under deployBaseDir.
func ScanPeerStates(ctx context.Context, client HostClient, deployBaseDir, excludeSanitizedDomain string) ([]State, error) {
	cmd := fmt.Sprintf(
		"if [ -d %s ]; then for f in %s/*/state.json; do [ -f \"$f\" ] && cat \"$f\" && printf '\\n---STATE_SEP---\\n'; done; fi",
		transport.ShellQuote(deployBaseDir),
		transport.ShellQuote(deployBaseDir),
	)
	out, err := client.Run(ctx, cmd)
	if err != nil {
		return nil, fmt.Errorf("scan peer deployment states: %w", err)
	}

	var peers []State
	for _, chunk := range strings.Split(out, "---STATE_SEP---") {
		trimmed := strings.TrimSpace(chunk)
		if trimmed == "" {
			continue
		}
		var st State
		if err := json.Unmarshal([]byte(trimmed), &st); err != nil {
			continue
		}
		if st.SanitizedDomain == excludeSanitizedDomain {
			continue
		}
		peers = append(peers, st)
	}
	return peers, nil
}

// AllocateAndValidatePorts checks shared-VPS webserver & domain collisions across peer state.json files,
// inspects active TCP listeners on the server, and either validates explicit ports, reuses existing
// domain ports, or allocates the lowest free even/odd pair starting at 8080/8081.
func AllocateAndValidatePorts(
	ctx context.Context,
	client HostClient,
	cfg *config.Config,
	existing *State,
) (bluePort, greenPort int, err error) {
	peers, err := ScanPeerStates(ctx, client, cfg.DeployPath, cfg.SanitizedDomain)
	if err != nil {
		return 0, 0, err
	}

	claimedPorts := make(map[int]string)
	claimedDomains := make(map[string]string)

	for _, peer := range peers {
		if peer.WebServer != "" && peer.WebServer != cfg.WebServer {
			return 0, 0, fmt.Errorf(
				"shared-VPS webserver conflict: domain %q uses %q, while %q is configured with %q",
				peer.Domain, peer.WebServer, cfg.Domain, cfg.WebServer,
			)
		}
		if peer.BluePort > 0 {
			claimedPorts[peer.BluePort] = peer.Domain
		}
		if peer.GreenPort > 0 {
			claimedPorts[peer.GreenPort] = peer.Domain
		}
		if peer.Domain != "" {
			claimedDomains[peer.Domain] = peer.Domain
		}
		for _, alias := range peer.DomainAliases {
			claimedDomains[alias] = peer.Domain
		}
	}

	for _, dom := range cfg.AllDomains() {
		if owner, taken := claimedDomains[dom]; taken {
			return 0, 0, fmt.Errorf("domain/alias %q is already claimed on this server by %q", dom, owner)
		}
	}

	listeningPorts, err := queryListeningTCPPorts(ctx, client)
	if err != nil {
		return 0, 0, err
	}
	// Do not treat our own already-allocated ports as foreign listener conflicts on re-init / re-deploy.
	if existing != nil {
		delete(listeningPorts, existing.BluePort)
		delete(listeningPorts, existing.GreenPort)
	}

	// 1. Explicit DEPLOY_BLUE_PORT & DEPLOY_GREEN_PORT override.
	if cfg.BluePort != 0 && cfg.GreenPort != 0 {
		for _, p := range []int{cfg.BluePort, cfg.GreenPort} {
			if owner, taken := claimedPorts[p]; taken {
				return 0, 0, fmt.Errorf("port %d is already claimed by deployed domain %q", p, owner)
			}
			if listeningPorts[p] {
				return 0, 0, fmt.Errorf("port %d is already bound by a running process on %s", p, cfg.Host)
			}
		}
		return cfg.BluePort, cfg.GreenPort, nil
	}

	// 2. Reuse ports already persisted in this domain's state.json when free of peer collisions.
	if existing != nil && existing.BluePort > 0 && existing.GreenPort > 0 {
		if _, bTaken := claimedPorts[existing.BluePort]; !bTaken {
			if _, gTaken := claimedPorts[existing.GreenPort]; !gTaken {
				return existing.BluePort, existing.GreenPort, nil
			}
		}
	}

	// 3. Auto-allocate lowest free even/odd pair starting at 8080/8081.
	for base := defaultPortRangeStart; base <= defaultPortRangeEnd; base += 2 {
		bPort, gPort := base, base+1
		if _, taken := claimedPorts[bPort]; taken {
			continue
		}
		if _, taken := claimedPorts[gPort]; taken {
			continue
		}
		if listeningPorts[bPort] || listeningPorts[gPort] {
			continue
		}
		return bPort, gPort, nil
	}

	return 0, 0, fmt.Errorf("unable to find a free blue/green port pair between %d and %d", defaultPortRangeStart, defaultPortRangeEnd+1)
}

func queryListeningTCPPorts(ctx context.Context, client HostClient) (map[int]bool, error) {
	out, err := client.Run(ctx, "ss -tlnH 2>/dev/null | awk '{print $4}' || true")
	if err != nil {
		return nil, fmt.Errorf("inspect remote listening TCP ports: %w", err)
	}
	ports := make(map[int]bool)
	for _, line := range strings.Split(out, "\n") {
		addr := strings.TrimSpace(line)
		if addr == "" {
			continue
		}
		idx := strings.LastIndexByte(addr, ':')
		if idx == -1 || idx+1 >= len(addr) {
			continue
		}
		if p, err := strconv.Atoi(addr[idx+1:]); err == nil && p > 0 {
			ports[p] = true
		}
	}
	return ports, nil
}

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
	"github.com/geneowak/local-deploy/internal/ui"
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

// stateSchema is the state.json format this version reads and writes.
const stateSchema = 1

// State is the site's <site dir>/state.json.
type State struct {
	SchemaVersion   int        `json:"schema_version"`
	AppType         string     `json:"app_type"`
	WebServer       string     `json:"webserver"`
	DeployUser      string     `json:"deploy_user"`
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
	Sidecars        []string   `json:"sidecars,omitempty"` // services running the app image
	Release         *Release   `json:"release,omitempty"`  // how the active release was deployed
	PreviousRelease *Release   `json:"previous_release,omitempty"`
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
	return parseState(statePath(siteDir), raw)
}

func parseState(name string, raw []byte) (*State, error) {
	var st State
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("parse %s: %w", name, err)
	}
	if st.SchemaVersion != stateSchema {
		return nil, ui.WithHint(fmt.Errorf("%s has schema version %d; this local-deploy reads version %d", name, st.SchemaVersion, stateSchema),
			"it was written by another local-deploy version: use that version for this site")
	}
	return &st, nil
}

// SaveState atomically replaces the site's state.json.
func SaveState(ctx context.Context, h Host, siteDir string, st *State) error {
	st.SchemaVersion = stateSchema
	st.UpdatedAt = time.Now().UTC()
	payload, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	return h.WriteFile(ctx, statePath(siteDir), append(payload, '\n'), 0o644)
}

// commitState saves next, which names a new live release. The connection may fail after the
// file was replaced, so an error counts only if state.json does not name that release.
func commitState(ctx context.Context, h Host, siteDir string, next *State) error {
	err := SaveState(ctx, h, siteDir, next)
	if err == nil {
		return nil
	}
	saved, loadErr := LoadState(context.WithoutCancel(ctx), h, siteDir)
	if loadErr == nil && saved != nil && saved.ActiveSlot == next.ActiveSlot && saved.ActiveImage == next.ActiveImage {
		return nil
	}
	return err
}

// loadSite loads the site's state and checks that it belongs to this env file: the same
// domain and the same app driver. A site without state needs `init`.
// These failures are marked ErrPreflight.
func loadSite(ctx context.Context, h Host, s Site) (*State, error) {
	st, err := LoadState(ctx, h, s.dir())
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, mark(ErrPreflight, ui.WithHint(fmt.Errorf("%s is not set up on %s", s.Config.Domain, s.Config.Host), "run `local-deploy init` first"))
	}
	if err := st.belongsTo(s); err != nil {
		return nil, mark(ErrPreflight, err)
	}
	if st.AppType != s.Driver.Name {
		return nil, mark(ErrPreflight, ui.WithHint(fmt.Errorf("%s was set up as a %s app, but DEPLOY_APP is %s", s.Config.Domain, st.AppType, s.Driver.Name),
			"to switch the app driver, run `local-deploy init` again"))
	}
	return st, nil
}

// belongsTo fails if the state in the site's directory is another domain's.
func (st *State) belongsTo(s Site) error {
	if st.Domain != s.Config.Domain {
		return fmt.Errorf("%s belongs to %s, not %s: refusing to touch another site", statePath(s.dir()), st.Domain, s.Config.Domain)
	}
	return nil
}

const stateMarker = "---local-deploy-state--- "

// peerStates loads the state of every other site under deployPath. An unreadable peer is
// an error: skipping it would treat its ports and domains as free.
func peerStates(ctx context.Context, h Host, deployPath, self string) ([]State, error) {
	cmd := fmt.Sprintf(`for f in %s/*/state.json; do [ -f "$f" ] && printf '\n%s%%s\n' "$f" && cat "$f"; done; true`,
		quote(deployPath), stateMarker)
	out, err := h.Run(ctx, cmd)
	if err != nil {
		return nil, fmt.Errorf("read other sites' state: %w", err)
	}
	var peers []State
	for chunk := range strings.SplitSeq(out, "\n"+stateMarker) {
		name, raw, _ := strings.Cut(chunk, "\n")
		if strings.TrimSpace(name) == "" || path.Base(path.Dir(name)) == self {
			continue
		}
		st, err := parseState(name, []byte(raw))
		if err != nil {
			return nil, ui.WithHint(err, "another site's state is unreadable; fix or remove it so its ports and domains stay reserved")
		}
		peers = append(peers, *st)
	}
	return peers, nil
}

// checkPeers applies the host-wide rules against the other sites: one web server and one
// deploy user per host, and no domain served twice. It returns the ports the other
// sites claim, with the domain claiming each.
func checkPeers(ctx context.Context, h Host, cfg *config.Config) (map[int]string, error) {
	peers, err := peerStates(ctx, h, cfg.DeployPath, cfg.SanitizedDomain)
	if err != nil {
		return nil, err
	}
	claimedPorts := map[int]string{}
	claimedDomains := map[string]string{}
	for _, peer := range peers {
		if peer.WebServer != "" && peer.WebServer != cfg.WebServer {
			return nil, fmt.Errorf("web server conflict: %s uses %s on this host, but %s is configured for %s",
				peer.Domain, peer.WebServer, cfg.Domain, cfg.WebServer)
		}
		if peer.DeployUser != "" && peer.DeployUser != cfg.User {
			return nil, ui.WithHint(fmt.Errorf("%s is deployed by %s on this host; local-deploy supports one deploy user per host", peer.Domain, peer.DeployUser),
				fmt.Sprintf("set DEPLOY_USER=%s", peer.DeployUser))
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
			return nil, fmt.Errorf("domain %s is already used on this host by the %s site", d, owner)
		}
	}
	return claimedPorts, nil
}

// allocatePorts returns the site's blue and green host ports. Explicit
// DEPLOY_BLUE_PORT/DEPLOY_GREEN_PORT win; otherwise the site keeps the ports in its state,
// or gets the lowest free pair from 8080/8081 that no other site claims and no process
// listens on. Callers hold the host's ports lock.
func allocatePorts(ctx context.Context, h Host, cfg *config.Config, existing *State, claimed map[int]string) (blue, green int, err error) {
	listening, err := listeningPorts(ctx, h)
	if err != nil {
		return 0, 0, err
	}
	if existing != nil { // our own running slots are not conflicts
		delete(listening, existing.BluePort)
		delete(listening, existing.GreenPort)
	}
	free := func(p int) bool {
		_, taken := claimed[p]
		return !taken && !listening[p]
	}

	if cfg.BluePort != 0 && cfg.GreenPort != 0 {
		for _, p := range []int{cfg.BluePort, cfg.GreenPort} {
			if owner, taken := claimed[p]; taken {
				return 0, 0, fmt.Errorf("port %d is already used by the %s site", p, owner)
			}
			if listening[p] {
				return 0, 0, fmt.Errorf("port %d is already in use by another process on %s", p, cfg.Host)
			}
		}
		return cfg.BluePort, cfg.GreenPort, nil
	}
	if existing != nil && existing.BluePort > 0 && existing.GreenPort > 0 {
		_, blueTaken := claimed[existing.BluePort]
		_, greenTaken := claimed[existing.GreenPort]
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

// checkPorts verifies, before a deploy builds anything, that the site's ports in
// state are still its own and match the env file.
func checkPorts(cfg *config.Config, st *State, claimed map[int]string) error {
	if (cfg.BluePort != 0 || cfg.GreenPort != 0) && (cfg.BluePort != st.BluePort || cfg.GreenPort != st.GreenPort) {
		return ui.WithHint(fmt.Errorf("DEPLOY_BLUE_PORT/DEPLOY_GREEN_PORT (%d/%d) differ from the site's ports (%d/%d)",
			cfg.BluePort, cfg.GreenPort, st.BluePort, st.GreenPort), "run `local-deploy init` to change the ports")
	}
	for _, p := range []int{st.BluePort, st.GreenPort} {
		if owner, taken := claimed[p]; taken {
			return ui.WithHint(fmt.Errorf("port %d of %s is also claimed by the %s site", p, cfg.Domain, owner),
				"run `local-deploy init` to pick free ports")
		}
	}
	return nil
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

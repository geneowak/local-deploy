package deploy_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/deploy"
)

func TestSlot(t *testing.T) {
	if deploy.Blue.Other() != deploy.Green || deploy.Green.Other() != deploy.Blue || deploy.Green.Service() != "app-green" {
		t.Fatal("Slot methods")
	}
	st := &deploy.State{BluePort: 8080, GreenPort: 8081}
	if st.NextSlot() != deploy.Blue || st.ActivePort() != 0 || st.Port("purple") != 0 {
		t.Fatalf("empty state: next %s, active port %d", st.NextSlot(), st.ActivePort())
	}
	st.ActiveSlot = deploy.Blue
	if st.NextSlot() != deploy.Green || st.ActivePort() != 8080 {
		t.Fatalf("blue active: next %s, active port %d", st.NextSlot(), st.ActivePort())
	}
}

func TestLoadState_Missing(t *testing.T) {
	h := newFakeHost()
	if st, err := deploy.LoadState(t.Context(), h, "/opt/deployments/x"); st != nil || err != nil {
		t.Fatalf("LoadState of a new site = %+v, %v", st, err)
	}
	h.files["/opt/deployments/x/state.json"] = "{not json"
	if _, err := deploy.LoadState(t.Context(), h, "/opt/deployments/x"); err == nil {
		t.Fatal("corrupt state.json was accepted")
	}
}

func TestAllocatePorts(t *testing.T) {
	h := newFakeHost()
	peer := &deploy.State{
		WebServer:       "nginx",
		Status:          deploy.StatusActive,
		Domain:          "peer.com",
		DomainAliases:   []string{"www.peer.com"},
		SanitizedDomain: "peer-com",
		BluePort:        8080,
		GreenPort:       8081,
	}
	if err := deploy.SaveState(t.Context(), h, "/opt/deployments/peer-com", peer); err != nil {
		t.Fatal(err)
	}
	h.files["/opt/deployments/broken/state.json"] = "{" // ignored, never blocking
	h.ssOutput = "127.0.0.1:8082\n0.0.0.0:80\n[::]:22\n"
	base := config.Config{Host: "203.0.113.10", Domain: "mine.com", SanitizedDomain: "mine-com", WebServer: "nginx", DeployPath: "/opt/deployments"}

	tests := []struct {
		name              string
		edit              func(*config.Config)
		existing          *deploy.State
		wantBlue, wantGrn int
		wantErr           string
	}{
		{name: "skips peer ports and listeners", wantBlue: 8084, wantGrn: 8085},
		{name: "keeps its own ports", existing: &deploy.State{BluePort: 8082, GreenPort: 8083}, wantBlue: 8082, wantGrn: 8083},
		{name: "explicit ports", edit: func(c *config.Config) { c.BluePort, c.GreenPort = 9000, 9001 }, wantBlue: 9000, wantGrn: 9001},
		{name: "explicit port of a peer", edit: func(c *config.Config) { c.BluePort, c.GreenPort = 8080, 9001 }, wantErr: "used by the peer.com site"},
		{name: "explicit port with a listener", edit: func(c *config.Config) { c.BluePort, c.GreenPort = 8082, 9001 }, wantErr: "in use by another process"},
		{name: "alias of a peer", edit: func(c *config.Config) { c.DomainAliases = []string{"www.peer.com"} }, wantErr: "www.peer.com is already used"},
		{name: "other web server", edit: func(c *config.Config) { c.WebServer = "caddy" }, wantErr: "web server conflict"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := base
			if tt.edit != nil {
				tt.edit(&cfg)
			}
			blue, green, err := deploy.AllocatePorts(t.Context(), h, &cfg, tt.existing)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || blue != tt.wantBlue || green != tt.wantGrn {
				t.Fatalf("AllocatePorts = %d, %d, %v; want %d, %d", blue, green, err, tt.wantBlue, tt.wantGrn)
			}
		})
	}
}

func TestPollHealth(t *testing.T) {
	var hits atomic.Int32
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ok.Close()
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	defer bad.Close()
	dialTo := func(addr string) deploy.TCPDialer {
		return func(ctx context.Context, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", addr)
		}
	}

	opts := deploy.PollOptions{Port: 8080, Path: "/up", Interval: 10 * time.Millisecond, Timeout: 500 * time.Millisecond}
	if _, err := deploy.PollHealth(t.Context(), dialTo(ok.Listener.Addr().String()), opts); err != nil || hits.Load() < 3 {
		t.Fatalf("PollHealth = %v after %d requests", err, hits.Load())
	}
	opts.Timeout = 60 * time.Millisecond
	if _, err := deploy.PollHealth(t.Context(), dialTo(bad.Listener.Addr().String()), opts); err == nil || !strings.Contains(err.Error(), "HTTP 502") {
		t.Fatalf("PollHealth on a failing app = %v, want the last status in the error", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := deploy.PollHealth(ctx, dialTo(bad.Listener.Addr().String()), opts); err != context.Canceled {
		t.Fatalf("PollHealth after cancel = %v", err)
	}
}

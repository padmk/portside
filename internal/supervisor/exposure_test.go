package supervisor

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/ports"
)

func exposureView(t *testing.T, s *Supervisor, name string) api.View {
	t.Helper()
	for _, v := range s.Snapshot(7878) {
		if v.Name == name {
			return v
		}
	}
	t.Fatalf("no view for %s", name)
	return api.View{}
}

// A running server's exposure comes from the sockets actually listening on
// its port, read with lsof or ss.
func TestCheckExposureReadsListeners(t *testing.T) {
	s := lifecycleSupervisor(t, listenCmd(t), config.RestartNo)
	editWeb(s, func(sv *config.Server) { sv.Port = freePort(t) })
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "web running", func() bool { return viewOf(s, "web").Status == api.Running })

	s.checkExposure(context.Background(), nil, time.Now())
	if v := exposureView(t, s, "web"); v.Exposure != ports.Loopback || v.NetworkWarning {
		t.Fatalf("Exposure = %q, NetworkWarning = %v; want loopback without a warning", v.Exposure, v.NetworkWarning)
	}
}

// Every listener of the server counts: one on its port and, through its
// process tree, one on another port that listens on all interfaces.
func TestServerExposureCountsAllListeners(t *testing.T) {
	t.Parallel()
	socks := []ports.Listener{
		{Port: 3000, PID: 10, Addresses: []string{"127.0.0.1", "[::1]"}},
		{Port: 24678, PID: 11, Addresses: []string{"*"}},         // the server's child
		{Port: 5432, PID: 99, Addresses: []string{"*"}},          // another program
		{Port: 3000, PID: 98, Addresses: []string{"100.64.1.2"}}, // on the server's port
	}
	own := func(pid int) bool { return pid == 10 || pid == 11 }
	tailscale := func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("100.64.1.2")} }
	if got := serverExposure(socks, 3000, own, tailscale); got != ports.Network {
		t.Errorf("with a wildcard child listener: %q, want network", got)
	}
	if got := serverExposure(socks[:1], 3000, own, tailscale); got != ports.Loopback {
		t.Errorf("loopback only: %q", got)
	}
	if got := serverExposure([]ports.Listener{socks[0], socks[3]}, 3000, own, tailscale); got != ports.Tailnet {
		t.Errorf("loopback and this machine's Tailscale address: %q", got)
	}
	if got := serverExposure([]ports.Listener{socks[0], socks[3]}, 3000, own, nil); got != ports.Network {
		t.Errorf("loopback and 100.64.1.2 without Tailscale: %q, want network", got)
	}
	if got := serverExposure(socks[2:3], 3000, own, tailscale); got != "" {
		t.Errorf("someone else's listener: %q, want none", got)
	}
}

// lan = true keeps the exposure but drops the warning; a stopped server
// shows neither.
func TestLANSilencesNetworkWarning(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	server := func(name string, lan bool) config.Server {
		return config.Server{Name: name, Cmd: "sleep 60", Dir: dir, Enabled: true, LAN: lan, Stop: time.Second}
	}
	cfg := &config.Config{Shell: "sh", Port: 19000, Servers: []config.Server{server("open", false), server("lan", true), server("stopped", false)}}
	s := testSupervisor(t, cfg, stateDir(t))
	for _, name := range []string{"open", "lan"} {
		if err := s.Start(name, StartOptions{}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, name+" running", func() bool { return viewOf(s, name).Status == api.Running })
	}
	s.mu.Lock()
	for _, name := range []string{"open", "lan", "stopped"} {
		r := s.currentLocked(name)
		r.exposure = ports.Network
	}
	s.mu.Unlock()

	if v := exposureView(t, s, "open"); v.Exposure != ports.Network || !v.NetworkWarning {
		t.Errorf("open: Exposure = %q, NetworkWarning = %v", v.Exposure, v.NetworkWarning)
	}
	if v := exposureView(t, s, "lan"); v.Exposure != ports.Network || v.NetworkWarning || !v.LAN {
		t.Errorf("lan: Exposure = %q, NetworkWarning = %v, LAN = %v", v.Exposure, v.NetworkWarning, v.LAN)
	}
	if v := exposureView(t, s, "stopped"); v.Exposure != "" || v.NetworkWarning {
		t.Errorf("stopped: Exposure = %q, NetworkWarning = %v", v.Exposure, v.NetworkWarning)
	}
	if NetworkWarning(ports.Tailnet, false) || NetworkWarning(ports.Loopback, false) || NetworkWarning("", false) {
		t.Error("only network exposure warns")
	}
}

package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/remote"
	"github.com/padmk/portside/internal/share"
	"github.com/padmk/portside/internal/tailnet"
)

func TestDoctorRemote(t *testing.T) {
	run := func(ov api.RemoteOverview) (oks, warns []string) {
		doctorRemote(ov,
			func(m string, a ...any) { oks = append(oks, fmt.Sprintf(m, a...)) },
			func(m string, a ...any) { warns = append(warns, fmt.Sprintf(m, a...)) })
		return oks, warns
	}
	if oks, warns := run(api.RemoteOverview{}); len(oks)+len(warns) != 0 {
		t.Errorf("no sharing and no connection: %q %q", oks, warns)
	}

	oks, warns := run(api.RemoteOverview{
		Share: share.Status{Enabled: true, Active: true, URL: "https://mbp.t.ts.net:7878",
			Devices: []share.DeviceStatus{{Connected: true}, {}}},
		Connection: &remote.Info{Peer: tailnet.Node{Name: "devbox"}, Status: remote.Open,
			Mirrors: []remote.Mirror{{State: "mirrored"}, {State: "mirrored"}, {State: "busy"}, {State: "off"}}},
	})
	if len(warns) != 0 || len(oks) != 2 ||
		!strings.Contains(oks[0], "2 paired, 1 connected now") ||
		!strings.Contains(oks[1], "connected to devbox (2 ports forwarded, 1 busy here, 1 turned off)") {
		t.Errorf("sharing and an open connection: %q %q", oks, warns)
	}

	_, warns = run(api.RemoteOverview{
		Share:      share.Status{Enabled: true, Error: "Tailscale is not running"},
		Connection: &remote.Info{Peer: tailnet.Node{Name: "devbox"}, Status: remote.Reconnecting, Error: "timeout"},
	})
	if len(warns) != 2 || !strings.Contains(warns[0], "Tailscale is not running") || !strings.Contains(warns[1], "reconnecting") {
		t.Errorf("inactive sharing and a lost connection: %q", warns)
	}
}

// doctor lists a run whose spec.json cannot be read, with its run ID,
// reason and what to do by hand, and changes nothing.
func TestDoctorListsUnreadableRuns(t *testing.T) {
	_, state, _ := isolateDaemon(t)
	shims := paths.ShimsDir(state)
	unreadable := filepath.Join(shims, "u1")
	if err := os.MkdirAll(unreadable, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unreadable, "spec.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	var lines []string
	bad := func(format string, a ...any) { lines = append(lines, fmt.Sprintf(format, a...)) }
	doctorUnreadableRuns(bad)
	if len(lines) != 1 {
		t.Fatalf("doctor listed %q, want the one run directory", lines)
	}
	if l := lines[0]; !strings.Contains(l, "run u1") || !strings.Contains(l, "spec.json cannot be read") || !strings.Contains(l, "remove") {
		t.Errorf("doctor line %q, want the run, its reason and what to do", l)
	}
	if _, err := os.Stat(unreadable); err != nil {
		t.Errorf("doctor changed the run directory: %v", err)
	}

}

// doctor names the IPv6 loopback address a running daemon does not hold,
// so the line says where browsers look first.
func TestDoctorNamesTheMissingIPv6Listener(t *testing.T) {
	_, state, port := isolateDaemon(t)
	serveStub(t, state, port, &stubDaemon{})
	var bads []string
	doctorIPv6(context.Background(), port, os.Getpid(),
		func(string, ...any) { t.Error("the daemon listens on ::1") },
		func(m string, a ...any) { bads = append(bads, fmt.Sprintf(m, a...)) })
	want := fmt.Sprintf("does not listen on http://[::1]:%d;", port)
	if len(bads) != 1 || !strings.Contains(bads[0], want) {
		t.Errorf("doctor's IPv6 lines %q, want one containing %q", bads, want)
	}
}

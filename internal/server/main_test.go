package server

import (
	"os"
	"testing"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/supervisor"
)

// The test binary is also the shim and its gate, as the daemon's binary is,
// so a supervisor under test can start real shims.
//
// Each test runs in parallel (t.Parallel), as its state directory, servers
// and ports are its own, except one that replaces launch and those using
// freePort, whose port another test could take before the bind.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "shim-gate":
			os.Exit(shim.GateMain(os.Args[2:]))
		case "shim":
			os.Exit(shim.Main(os.Args[2:]))
		}
	}
	os.Exit(m.Run())
}

// shortStateDir is a state directory for a supervisor under test. It is under
// $TMPDIR, not t.TempDir(), so <state>/shims/<id>/sock stays within the
// socket path limit (103 bytes on macOS).
func shortStateDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ps")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// openSupervisor is a supervisor for cfg in state with the inventory read
// there, as a daemon's start opens it.
func openSupervisor(cfg *config.Config, state string) *supervisor.Supervisor {
	return supervisor.Open(cfg, state, supervisor.ReadInventory(state))
}

// applyConfig applies cfg to sup as a reload of the file revision already
// applied does.
func applyConfig(sup *supervisor.Supervisor, cfg *config.Config) {
	rev, _ := sup.ConfigRead()
	sup.ApplyRead(cfg, rev, "", supervisor.Rename{})
}

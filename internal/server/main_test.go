package server

import (
	"os"
	"testing"

	"github.com/padmk/portside/internal/shim"
)

// The test binary is also the shim and its gate, as the daemon's binary is,
// so a supervisor under test can start real shims.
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

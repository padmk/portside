package daemon

import (
	"os"
	"path/filepath"
	"testing"
)

// Worktree copies come back only after an upgrade in place, so only then
// do their saved ports stay out of the ports the starting daemon assigns.
func TestSavedCopyPortsOnlyAfterAnUpgrade(t *testing.T) {
	state := t.TempDir()
	saved := `{"running":[],"temporary":[{"name":"web--wt","origin":"web","worktree":"/gone","rel":".","port":3005}]}`
	if err := os.WriteFile(filepath.Join(state, "state.json"), []byte(saved), 0o600); err != nil {
		t.Fatal(err)
	}
	if copyPorts(state, false)(3005) {
		t.Error("a cold start reserves the port of a copy it does not restore")
	}
	if !copyPorts(state, true)(3005) {
		t.Error("an upgrade in place gives away the port of a copy it restores")
	}
}

package supervisor

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/paths"
)

// When the copy of an unreadable state file cannot be kept, the file is
// not replaced during this daemon's life: a start that needs its intent
// saved does not go ahead, and a stop reports that its intent could not be
// saved, while the file stays as it was.
func TestUnreadableStateIsNotReplacedWhenItsCopyCannotBeKept(t *testing.T) {
	state := stateDir(t)
	old := []byte(`{"running": ["web"]}`)
	if err := os.WriteFile(statePath(state), old, 0o600); err != nil {
		t.Fatal(err)
	}
	// The copy cannot be written: its name is a directory.
	if err := os.Mkdir(unreadablePath(statePath(state)), paths.DirMode); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Shell: "sh", Port: 19000, Servers: []config.Server{{Name: "web", Cmd: "sleep 60", Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Stop: time.Second}}}
	s := testSupervisor(t, cfg, state)
	if msg := s.UnreadableState(); !strings.Contains(msg, "not replaced") {
		t.Fatalf("UnreadableState = %q, want it to say the file is not replaced", msg)
	}
	go func() { _ = s.Start("web", StartOptions{}) }()
	waitFor(t, "the refused save", func() bool { return s.SaveError() != "" })
	err := s.Stop("web")
	if err == nil || !strings.HasPrefix(err.Error(), StopNotSaved+": ") || !strings.Contains(err.Error(), "not replaced") || !strings.Contains(err.Error(), "may start again") {
		t.Fatalf("Stop = %v, want a report that it stopped but its intent could not be saved", err)
	}
	if got, _ := os.ReadFile(statePath(state)); !bytes.Equal(got, old) {
		t.Fatalf("state.json was replaced: %q", got)
	}
}

// A state file that wants a record it has no history for cannot attach that
// intent to any record: it is unreadable, kept and not restored.
func TestWantedRecordWithoutHistoryIsUnreadable(t *testing.T) {
	path := statePath(stateDir(t))
	data := []byte(`{"format": 3, "running": ["r7"], "servers": {"r1": {"name": "web", "status": "running"}}}`)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readStateFile(path); err == nil || !strings.Contains(err.Error(), "r7") {
		t.Fatalf("readStateFile = %v, want the wanted record r7 named as having no entry", err)
	}
}

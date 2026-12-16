package supervisor

import (
	"encoding/json"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/supervisor/loop"
)

// A config edit applied while a start is admitted does not mix into that
// launch: the launch is built from the definition the loop froze when it
// admitted the start, so the process gets its command and port from one
// definition. The edit then restarts the run through the reload rule.
func TestConfigEditAfterAdmissionDoesNotMixIntoTheLaunch(t *testing.T) {
	oldPort, newPort := freePort(t), freePort(t)
	cfg := &config.Config{Shell: "sh", Port: 19000, Servers: []config.Server{{
		Name: "web", Cmd: "sleep 60", Dir: t.TempDir(), Port: oldPort, Enabled: true, Restart: config.RestartNo, Stop: time.Second,
	}}}
	s := testSupervisor(t, cfg, stateDir(t))
	edited := *s.Config()
	edited.Servers = slices.Clone(edited.Servers)
	edited.Servers[0].Cmd, edited.Servers[0].Port = "sleep 61", newPort

	// What each staged spec launches, as the executor builds it.
	var mu sync.Mutex
	var launched []runMeta
	spec := s.spec
	applied := false
	s.spec = func(run loop.RunID, l loop.Launch) func() (shim.Spec, *loop.StageFailure) {
		if !applied {
			// The edit is submitted between the admission and the spec. The
			// loop applies it at a later step, after this spec is built, so
			// the spec holds the admitted definition.
			applied = true
			go s.apply(&edited)
		}
		build := spec(run, l)
		if build == nil {
			return nil
		}
		return func() (shim.Spec, *loop.StageFailure) {
			sp, fail := build()
			if fail == nil {
				var m runMeta
				if err := json.Unmarshal(sp.Meta, &m); err != nil {
					t.Error(err)
				}
				mu.Lock()
				launched = append(launched, m)
				mu.Unlock()
			}
			return sp, fail
		}
	}
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}

	// The admitted start launches the definition it was admitted with, and
	// every launch is one definition: the old one or the edited one, never a
	// command with the other's port. The edit ends in the edited run.
	mu.Lock()
	if len(launched) == 0 || launched[0].Def.Cmd != "sleep 60" || launched[0].Def.Port != oldPort {
		t.Fatalf("the admitted start launched %+v, want sleep 60 on port %d", launched, oldPort)
	}
	mu.Unlock()
	waitFor(t, "the edited run", func() bool {
		m := liveMetaOf(s, "web")
		if m != nil && (m.Def.Cmd == "sleep 60") != (m.Def.Port == oldPort) {
			t.Fatalf("the run shows command %q on port %d: two definitions mixed", m.Def.Cmd, m.Def.Port)
		}
		return m != nil && m.Def.Cmd == "sleep 61" && m.Def.Port == newPort
	})
	mu.Lock()
	defer mu.Unlock()
	for _, m := range launched {
		if (m.Def.Cmd == "sleep 60") != (m.Def.Port == oldPort) {
			t.Fatalf("a launch ran command %q on port %d: two definitions mixed", m.Def.Cmd, m.Def.Port)
		}
	}
}

// liveMetaOf is the definition the server's live run was started from, nil
// when no run holds the name.
func liveMetaOf(s *Supervisor, name string) *runMeta {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.snap.View(name)
	if !ok {
		return nil
	}
	return s.metaLocked(v.Run)
}

// A configuration read publishes its revision with its error: a read that
// fails sets both and keeps the applied configuration, and a read that
// parses sets the revision and clears the error, all in one step.
func TestConfigReadPublishesRevisionWithItsError(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{Shell: "sh", Port: 19000}
	s := testSupervisor(t, cfg, stateDir(t))
	applied := s.Config()

	s.ApplyRead(nil, "rev-2", "line 3: bad value", Rename{})
	if rev, errText := s.ConfigRead(); rev != "rev-2" || errText != "line 3: bad value" {
		t.Fatalf("after a failed read: revision %q, error %q", rev, errText)
	}
	if s.Config() != applied {
		t.Fatal("a failed read replaced the applied configuration")
	}

	s.ApplyRead(applied, "rev-3", "", Rename{})
	if rev, errText := s.ConfigRead(); rev != "rev-3" || errText != "" {
		t.Fatalf("after a read that parsed: revision %q, error %q", rev, errText)
	}
}

// A start whose intent never reached the state file is not restored: the
// daemon that comes back shows the server stopped, the state the user last
// saw, and starts nothing for it.
func TestStartWhoseIntentIsNotSavedIsNotRestored(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{Shell: "sh", Port: 19000, Restore: true, Servers: []config.Server{{
		Name: "web", Cmd: "sleep 60", Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Stop: time.Second,
	}}}
	state := stateDir(t)
	before := testSupervisor(t, cfg, state)
	acknowledged, _ := os.ReadFile(statePath(state)) // nil before the first save
	if err := before.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := before.Stop("web"); err != nil {
		t.Fatal(err)
	}
	// The crash: the intent save that followed the start never landed, so
	// only the acknowledged file is left.
	before.Shutdown(nil)
	next := stateDir(t)
	if acknowledged != nil {
		if err := os.WriteFile(statePath(next), acknowledged, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	after := testSupervisor(t, cfg, next)
	after.Recover()
	if v := viewOf(after, "web"); v.Status != api.Stopped || v.Wanted || v.PID != 0 {
		t.Fatalf("the restart shows %s (wanted %v, pid %d), want the stopped state the user saw", v.Status, v.Wanted, v.PID)
	}
}

// A row shows only the definition the loop applied: an edit the loop refuses,
// because the daemon is shutting down, leaves the row on its command.
func TestRefusedEditLeavesTheRowOnItsDefinition(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := &config.Config{Shell: "sh", Port: 19000, Servers: []config.Server{{
		Name: "web", Cmd: "sleep 60", Dir: dir, Enabled: true, Restart: config.RestartNo, Stop: time.Second,
	}}}
	s := testSupervisor(t, cfg, stateDir(t))
	s.Shutdown(nil)
	s.apply(&config.Config{Shell: "sh", Port: 19000, Servers: []config.Server{{
		Name: "web", Cmd: "sleep 61", Dir: dir, Enabled: true, Restart: config.RestartNo, Stop: time.Second,
	}}})
	if v, ok := s.Lookup("web"); !ok || v.Cmd != "sleep 60" {
		t.Fatalf("the row shows command %q after a refused edit, want the applied sleep 60", v.Cmd)
	}
}

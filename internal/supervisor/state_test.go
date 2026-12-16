package supervisor

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/supervisor/loop"
	"github.com/padmk/portside/internal/supervisor/shimclient"
)

// TestSavedCopyNamedAsConfiguredServerKeepsItsDefinitionAside: a saved copy
// whose name the user configured while the daemon was down gives its
// definition and history to nothing: the configured server runs its own
// command and starts with no history of the copy.
func TestSavedCopyNamedAsConfiguredServerKeepsItsDefinitionAside(t *testing.T) {
	t.Parallel()
	state := stateDir(t)
	origin := config.Server{Name: "origin", Cmd: "echo origin", Dir: t.TempDir(), Port: 4801, Enabled: true}
	copyCfg := config.Server{Name: "web", Cmd: "echo copy", Dir: t.TempDir(), Port: 4803, Enabled: true}
	code := 7
	def, err := (&temporary{Origin: "origin", Worktree: t.TempDir(), Rel: ".", Config: copyCfg}).definition()
	if err != nil {
		t.Fatal(err)
	}
	if err := writeState(statePath(state), persisted{
		Format: stateFormat,
		Servers: map[loop.RecordID]exitState{
			"r3": {Name: "web", Status: api.Crashed, Exit: loop.ExitFact{Code: code, Known: true}, Hooks: loop.HookState{Streak: 2}},
		},
		Temporary:  []temporaryState{{ID: "r3", Definition: json.RawMessage(def)}},
		NextRecord: 3,
	}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Shell: "sh", Port: 19000, Servers: []config.Server{origin, {Name: "web", Cmd: "echo configured", Dir: t.TempDir(), Port: 4802, Enabled: true}}}
	s := testSupervisor(t, cfg, state)
	r := s.recFor("web")
	if r == nil || r.cfg.Cmd != "echo configured" || r.temp != nil {
		t.Fatalf("the configured web runs %+v, want its own definition", r)
	}
	if v := viewOf(s, "web"); v.ExitCode != nil || hooksOf(s, "web").Streak != 0 {
		t.Errorf("the configured web took the copy's history: exit %v, streak %d", v.ExitCode, hooksOf(s, "web").Streak)
	}
	if id := s.recordIDLocked("web"); id == "r3" {
		t.Errorf("the configured web took the copy's record %s", id)
	}
}

// TestStateRoundTripKeepsCopyDefinitionAndTimesUnderTheirRecords: a daemon
// writes a copy's definition and its task's end and success times under
// their record ids; a daemon of the same boot that loads the file shows
// them under the same ids, and the file it writes keeps them.
func TestStateRoundTripKeepsCopyDefinitionAndTimesUnderTheirRecords(t *testing.T) {
	t.Parallel()
	state := stateDir(t)
	boot, _ := shimclient.BootID()
	const settled, done = int64(1_700_000_000_000_000_000), int64(1_700_000_000_500_000_000)
	origin := config.Server{Name: "migrate", Cmd: "true", Dir: t.TempDir(), Oneshot: true, Enabled: true}
	copyCfg := config.Server{Name: "migrate--feature", Cmd: "echo copy", Dir: t.TempDir(), Port: 4803, Enabled: true}
	def, err := (&temporary{Origin: "migrate", Worktree: t.TempDir(), Rel: ".", Config: copyCfg}).definition()
	if err != nil {
		t.Fatal(err)
	}
	if err := writeState(statePath(state), persisted{
		Format: stateFormat, Boot: boot, NextRecord: 3, Running: []loop.RecordID{},
		Servers: map[loop.RecordID]exitState{
			"r1": {Name: "migrate", Status: api.Exited, Note: "done", Done: true, SettledAt: settled, DoneAt: done},
			"r3": {Name: "migrate--feature", Status: api.Stopped},
		},
		Temporary: []temporaryState{{ID: "r3", Definition: json.RawMessage(def)}},
	}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Shell: "sh", Port: 19000, Servers: []config.Server{origin}}
	first := testSupervisor(t, cfg, state)
	if v := loopViewOf(first, "migrate"); v.ID != "r1" || v.SettledAt != settled || v.DoneAt != done {
		t.Fatalf("migrate loads as record %s at %d and %d, want r1 at %d and %d", v.ID, v.SettledAt, v.DoneAt, settled, done)
	}
	if v := loopViewOf(first, "migrate--feature"); v.ID != "r3" || v.Definition != def {
		t.Fatalf("the copy loads as record %s with definition %q", v.ID, v.Definition)
	}
	if r := first.recFor("migrate--feature"); r == nil || r.cfg.Cmd != "echo copy" || r.cfg.Port != 4803 {
		t.Fatalf("the copy runs %+v, want its admitted definition", r)
	}
	first.Shutdown(nil)

	st, _, err := readStateFile(statePath(state))
	if err != nil {
		t.Fatal(err)
	}
	if e := st.Servers["r1"]; e.SettledAt != settled || e.DoneAt != done {
		t.Fatalf("the file keeps migrate at %d and %d, want %d and %d", e.SettledAt, e.DoneAt, settled, done)
	}
	if len(st.Temporary) != 1 || st.Temporary[0].ID != "r3" || string(st.Temporary[0].Definition) != def {
		t.Fatalf("the file keeps the copy as %+v, want record r3 with its definition", st.Temporary)
	}

	second := testSupervisor(t, cfg, state)
	if v := loopViewOf(second, "migrate"); v.ID != "r1" || v.SettledAt != settled || v.DoneAt != done {
		t.Errorf("after a restart migrate is record %s at %d and %d", v.ID, v.SettledAt, v.DoneAt)
	}
	if v := loopViewOf(second, "migrate--feature"); v.ID != "r3" || v.Definition != def {
		t.Errorf("after a restart the copy is record %s with definition %q", v.ID, v.Definition)
	}
	if r := second.recFor("migrate--feature"); r == nil || r.cfg.Cmd != "echo copy" {
		t.Errorf("after a restart the copy runs %+v", r)
	}
}

// TestOnlyTheExecutorWritesState: writeState is the one function that
// writes state.json, and only the executor's save calls it.
func TestOnlyTheExecutorWritesState(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var callers []string
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "writeState" {
						callers = append(callers, fn.Name.Name)
					}
				}
				return true
			})
		}
	}
	if !slices.Equal(callers, []string{"save"}) {
		t.Fatalf("writeState is called from %v, want only the executor's save", callers)
	}
}

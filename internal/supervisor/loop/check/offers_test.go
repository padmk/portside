package check

import (
	"strings"
	"testing"

	"github.com/padmk/portside/internal/supervisor/loop"
	rv "github.com/padmk/portside/internal/supervisor/runview"
)

// offers is what a view offers: CanStart, CanStop and CanRestart.
type offers struct{ start, stop, restart bool }

func offersOf(v loop.View) offers { return offers{v.CanStart, v.CanStop, v.CanRestart} }

// offerCases bring a into a state and name what its view offers there;
// the guard's states (guardStates) come first.
var offerCases = []struct {
	name string
	defs []loop.ServerDef
	set  func(*world)
	want offers
}{
	{"stopped", guardDefs, func(*world) {}, offers{start: true}},
	{"running", guardDefs, func(w *world) {
		w.request("start", "a")
		w.runAll(nil)
	}, offers{stop: true, restart: true}},
	// The daemon shuts down: nothing is taken any more.
	{"shutdown", guardDefs, guardSet("shutdown"), offers{}},
	// A Stop is under way: a second one has nothing to do.
	{"stopping", guardDefs, guardSet("stopping"), offers{}},
	// A Stop cancels the start that follows the restart's stop.
	{"restarting", guardDefs, guardSet("restarting"), offers{stop: true}},
	// The new record of a waits for the old one's run, which stops: it
	// has nothing to stop yet, and a Start would be busy.
	{"renaming", guardDefs, guardSet("renaming"), offers{}},
	// A Start would join the start under way.
	{"starting", guardDefs, guardSet("starting"), offers{stop: true}},
	// A Start starts now; a Stop cancels the automatic restart.
	{"backoff", guardDefs, guardSet("backoff"), offers{start: true, stop: true}},
	// A run past its stop's deadline: a Stop stops it again.
	{"stop expired", guardDefs, func(w *world) {
		w.request("start", "a")
		w.runAll(nil)
		w.dropConn(w.runOf("a").id)
		w.runAll(runEffectOf[rv.ProbeRun](""))
		w.request("stop", "a")
		w.fire(loop.DefaultGrace + loop.TermWait + loop.KillWait + loop.StopMargin)
	}, offers{stop: true}},
	// a runs while its prerequisite b stops: a Restart or Start of a
	// would end busy.
	{"prerequisite stopping", []loop.ServerDef{srv("a", 1, "b"), srv("b", 2)}, func(w *world) {
		w.request("start", "a")
		w.runAll(nil)
		w.ready("b")
		w.runAll(nil)
		if v := w.view("a"); v.Status != loop.Running {
			w.fail("script: a is %s, want running", v.Status)
		}
		w.request("stop", "b")
		w.runAll(writes)
	}, offers{stop: true}},
	{"prerequisite stopping, a stopped", []loop.ServerDef{srv("a", 1, "b"), srv("b", 2)}, func(w *world) {
		w.request("start", "b")
		w.runAll(nil)
		w.request("stop", "b")
		w.runAll(writes)
	}, offers{}},
}

// guardSet is the guard state's script named name.
func guardSet(name string) func(*world) {
	for _, st := range guardStates {
		if st.name == name {
			return st.set
		}
	}
	panic("no guard state " + name)
}

// TestOffers: in each state a's view offers what the daemon takes and has
// something to do, and each request it offers is not answered busy (I31,
// which the world checks at every request).
func TestOffers(t *testing.T) {
	for _, c := range offerCases {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(1, c.defs)
			w.calm = true
			w.script(func(w *world) {
				c.set(w)
				v := w.view("a")
				if got := offersOf(v); got != c.want {
					w.fail("script: a (%s) offers %+v, want %+v", v.Status, got, c.want)
					return
				}
				// Each request checks I31 against the view; a busy
				// answer changes nothing, so the next one sees the same
				// state.
				w.request("restart", "a")
				if !v.CanRestart {
					w.request("start", "a")
				}
			})
			if w.bad != "" {
				t.Fatalf("%s\n%s", w.bad, strings.Join(w.trace, "\n"))
			}
		})
	}
}

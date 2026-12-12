package check

import (
	"strings"
	"testing"

	"github.com/padmk/portside/internal/supervisor/loop"
)

// guardDefs are the servers of the guard's scripts: a restarts on failure,
// so it can be in restart backoff.
var guardDefs = []loop.ServerDef{onFailure("a", 1), srv("b", 2)}

// guardStates bring a into each transition the guard knows, and the
// daemon into its shutdown.
var guardStates = []struct {
	name string
	set  func(*world)
}{
	{"shutdown", func(w *world) {
		w.request("start", "a")
		w.runAll(nil)
		w.request("shutdown", "")
		w.runAll(saves) // the final save stays out
	}},
	{"stopping", func(w *world) {
		w.request("start", "a")
		w.runAll(nil)
		w.request("stop", "a")
		w.runAll(writes) // the run stays: no signal reaches it
	}},
	{"restarting", func(w *world) {
		w.request("start", "a")
		w.runAll(nil)
		w.request("restart", "a")
		w.runAll(writes)
	}},
	{"renaming", func(w *world) {
		w.request("start", "a")
		w.runAll(nil)
		replaceA(w) // the new record of a waits for the old one's run
		w.runAll(writes)
	}},
	{"starting", func(w *world) {
		w.request("start", "a")
		w.runAll(stageOf("")) // the staging stays out
	}},
	{"backoff", func(w *world) {
		w.request("start", "a")
		w.runAll(nil)
		w.childEnds(w.runOf("a"), 1, 1000)
		w.runAll(nil) // the backoff's timer stays out
	}},
}

// guardAnswer is what a request gets at once in a state: busy, ok (an
// immediate OK), or join (the start under way, or one it starts now,
// answers it).
func guardAnswer(state, kind string) string {
	switch kind {
	case "schedule":
		return "ok"
	case "addcopy":
		if state == "shutdown" {
			return "busy"
		}
		return "ok"
	case "restart":
		return "busy"
	}
	if state == "starting" || state == "backoff" {
		return "join"
	}
	return "busy"
}

// TestGuard is the guard's table: in each transition of a, and while the
// daemon shuts down, a Start, a bulk start, a Restart, a copy and a
// schedule get busy at once with nothing changed, an immediate OK, or
// join the start under way.
func TestGuard(t *testing.T) {
	for _, st := range guardStates {
		for _, kind := range []string{"start", "start-together", "restart", "addcopy", "schedule"} {
			t.Run(st.name+"/"+kind, func(t *testing.T) {
				w := newWorld(1, guardDefs)
				w.calm = true
				w.script(func(w *world) {
					st.set(w)
					guardCase(w, st.name, kind)
				})
				if w.bad != "" {
					t.Fatalf("%s\n%s", w.bad, strings.Join(w.trace, "\n"))
				}
			})
		}
	}
}

// guardCase sends one request of kind for a in state and checks its
// answer.
func guardCase(w *world, state, kind string) {
	server := "a"
	if kind == "start-together" {
		server = "a+b"
	}
	if kind == "addcopy" {
		server = ""
	}
	before, dirs := w.view("a"), w.dirsOf("a")
	id := w.request(kind, server)
	got := w.waiters[id]
	switch want := guardAnswer(state, kind); want {
	case "busy":
		w.expectErr(id, loop.Busy, loop.ErrBusy)
		if after := w.view("a"); after.Wanted != before.Wanted || after.Starting != before.Starting ||
			after.RestartPending != before.RestartPending || after.Status != before.Status || after.Run != before.Run {
			w.fail("script: a busy %s changed a: %+v, was %+v", kind, after, before)
		}
		w.runAll(nil)
		if got.replies != 1 {
			w.fail("script: the busy %s has %d replies", kind, got.replies)
		}
	case "ok":
		w.expect(id, loop.OK)
	case "join":
		if got.replies != 0 {
			w.fail("script: the %s that joins a start was answered at once: %+v", kind, got.outcome)
			return
		}
		w.until(func() bool { return got.replies > 0 })
		w.expect(id, loop.OK)
		if n := w.dirsOf("a"); n != dirs+1 && !(state == "starting" && n == dirs) {
			w.fail("script: the %s that joins started %d runs", kind, n-dirs)
		}
	}
}

// TestStopWins: a Stop in each transition of a is never answered busy: it
// is answered OK, or NotStopped at its deadline, and a is not started again
// without a new request.
func TestStopWins(t *testing.T) {
	for _, st := range guardStates {
		if st.name == "shutdown" {
			continue // after the seal a Stop is busy: nothing can be signalled
		}
		t.Run(st.name, func(t *testing.T) {
			w := newWorld(1, guardDefs)
			w.calm = true
			w.script(func(w *world) {
				st.set(w)
				stop := w.request("stop", "a")
				if o := w.waiters[stop].outcome; w.waiters[stop].replies > 0 && o.Kind == loop.Busy {
					w.fail("script: the Stop was answered busy")
					return
				}
				w.until(func() bool { return w.waiters[stop].replies > 0 })
				if o := w.waiters[stop].outcome; o.Kind != loop.OK && o.Kind != loop.NotStopped {
					w.fail("script: the Stop was answered %+v", o)
					return
				}
				dirs := w.dirsOf("a")
				w.until(func() bool { return false })
				if w.dirsOf("a") != dirs || w.view("a").Wanted {
					w.fail("script: a was started again after the Stop (%d runs, was %d)", w.dirsOf("a"), dirs)
				}
				if d := w.runOf("a"); d != nil && d.alive {
					w.fail("script: a's run %s still runs after the Stop", d.id)
				}
			})
			if w.bad != "" {
				t.Fatalf("%s\n%s", w.bad, strings.Join(w.trace, "\n"))
			}
		})
	}
}

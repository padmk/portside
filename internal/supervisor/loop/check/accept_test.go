package check

import (
	"strings"
	"testing"

	"github.com/padmk/portside/internal/supervisor/loop"
)

// TestAcceptance holds the scripts of the acceptance rule: a Start or
// Restart that does not wait for readiness, of a server that depends on
// others, is answered Accepted at the end of the step that took it, unless
// that step answered it otherwise; any other start waits for its run's
// session. Each runs for a bulk Start and a Restart.
func TestAcceptance(t *testing.T) {
	type script struct {
		name string
		defs []loop.ServerDef
		run  func(*world)
	}
	var scripts []script
	for _, kind := range []string{"start-together", "restart"} {
		for _, targets := range []string{"slow+app", "app+slow"} {
			scripts = append(scripts, script{
				kind + ": " + targets + " answers app in its own step and slow at its session",
				[]loop.ServerDef{srv("db", 1), srv("slow", 2), srv("app", 3, "db")},
				func(w *world) { acceptTogether(w, kind, targets) },
			})
		}
		scripts = append(scripts, script{
			kind + ": a refusal decided in the step that took it is the one answer",
			[]loop.ServerDef{srv("db", 1), srv("x", 3), srv("app", 3, "db")},
			func(w *world) { acceptRefused(w, kind) },
		})
	}
	for _, c := range scripts {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(1, c.defs)
			w.calm = true
			w.script(c.run)
			if w.bad != "" {
				t.Fatalf("%s\n%s", w.bad, strings.Join(w.trace, "\n"))
			}
		})
	}
}

// targetWaiter is the waiter of target name of the request whose first
// waiter is first: further targets take the next ids in order.
func targetWaiter(first loop.WaiterID, targets, name string) loop.WaiterID {
	for i, t := range strings.Split(targets, "+") {
		if t == name {
			return first + loop.WaiterID(i)
		}
	}
	return 0
}

// acceptTogether: app, which needs db, is accepted in the step that took
// the request, while slow, which needs nothing, is answered only once its
// run holds a session; app's start goes on and answers nothing more.
func acceptTogether(w *world, kind, targets string) {
	if kind == "restart" {
		w.request("start", "db")
		w.runAll(nil)
		w.ready("db")
		w.request("start", "slow")
		w.request("start", "app")
		w.runAll(nil)
		w.ready("app")
	}
	first := w.request(kind, targets)
	app, slow := targetWaiter(first, targets, "app"), targetWaiter(first, targets, "slow")
	w.expect(app, loop.Accepted)
	w.noReply(slow)
	w.runAll(nil)
	w.ready("db")
	w.runAll(nil)
	w.expect(slow, loop.OK)
	if d := w.runOf("app"); d == nil || !d.alive || w.dirsOf("app") != map[string]int{"start-together": 1, "restart": 2}[kind] {
		w.fail("script: app did not start once db was ready")
	}
	w.expect(app, loop.Accepted)
}

// acceptRefused: app's port is held by x when db is ready, so the step
// that takes the request fails it PortBusy; that is its only answer.
func acceptRefused(w *world, kind string) {
	w.request("start", "db")
	w.runAll(nil)
	w.ready("db")
	w.request("start", "x")
	w.runAll(nil)
	if kind == "start-together" {
		kind = "start"
	}
	st := w.request(kind, "app")
	w.expectErr(st, loop.PortBusy, "port 3 is in use by x")
	w.runAll(nil)
	w.expect(st, loop.PortBusy)
}

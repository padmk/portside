package host

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/padmk/portside/internal/supervisor/loop"
)

// A run that ignores INT and TERM is still alive at the stop-all's
// deadline: it is reported as a survivor with its processes, the error is
// non-nil, and the call returns at the deadline.
func TestStopAllReportsSurvivorsAtItsDeadline(t *testing.T) {
	e := newHostEnv(t)
	h := e.host(t, "a", nil, "sh", "-c", "trap '' INT TERM; echo armed; sleep 60")
	ask(t, h, "start", func(w loop.WaiterID) loop.Event {
		return loop.Start{Name: "web", Record: hostRecord(h, "web"), Waiter: w}
	})
	v := awaitView(t, h, "running", func(v loop.View) bool { return v.Status == loop.Running })
	// The view is running before sh has run its trap: wait for the marker
	// the trap is armed before, so SIGINT cannot end the survivor first.
	eventuallyTrue(t, "the survivor to arm its trap", func() bool { return strings.Contains(e.text(v.Run), "armed") })
	ask(t, h, "detach", func(w loop.WaiterID) loop.Event { return loop.Shutdown{Waiter: w} })
	if err := h.Close(soon()); err != nil {
		t.Fatal(err)
	}

	began := time.Now()
	verdict := StopAll(StopAllConfig{Shims: e.shims, Servers: webDefs, Image: e.saved(), Save: e.save, Deadline: began.Add(3 * time.Second)})
	left, err := verdict.Left, verdict.Err
	if took := time.Since(began); took > 6*time.Second {
		t.Fatalf("stop-all returned after %v, want at its 3 s deadline", took)
	}
	if err == nil {
		t.Fatal("stop-all with a survivor returned no error")
	}
	if len(left) != 1 || left[0].Server != "web" || len(left[0].Pids) == 0 {
		t.Fatalf("survivors %+v, want web with its processes", left)
	}
}

// A run the stop-all can never end (its spec.json cannot be read, so it
// is unknown and never signalled) fails the stop-all at the stop-all's own
// deadline, not at the shutdown's margin before it, and the verdict names
// it with its reason.
func TestStopAllFailsAnUnknownRunOnlyAtItsDeadline(t *testing.T) {
	e := newHostEnv(t)
	dir := RunDir(e.shims, "u1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "spec.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	wait := time.Duration(loop.ShutdownMargin) + 3*time.Second
	began := time.Now()
	v := StopAll(StopAllConfig{Shims: e.shims, Servers: webDefs, Image: e.saved(), Save: e.save, Deadline: began.Add(wait)})
	if took := time.Since(began); took < wait-time.Second {
		t.Fatalf("the verdict came after %v, before the %v deadline", took, wait)
	}
	if v.OK() || len(v.Left) != 1 || v.Left[0].ID != "u1" || !strings.Contains(v.Left[0].Why, "spec.json") {
		t.Fatalf("verdict %+v %v, want the unknown run u1 with its reason", v.Left, v.Err)
	}
}

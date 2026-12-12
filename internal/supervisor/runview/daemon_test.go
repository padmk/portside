package runview

import (
	"slices"
	"testing"

	"github.com/padmk/portside/internal/shim/core"
)

var r1 = Lane{Run: "r1"}

const conn1 = 7

var inventoried = Found{ID: "r1", Server: "a", Port: 1, SpecOK: true}

func status() core.Status { return core.Status{Proto: core.Proto, ID: "r1", Phase: core.Running} }

// serving is a daemon past its inventory, which found the runs found.
func serving(t *testing.T, found ...Found) *Daemon {
	t.Helper()
	d := &Daemon{}
	d.Step(Inventoried{Found: found})
	return d
}

func (d *Daemon) wait() Try { return Try{r1, d.Run("r1").Op} }

// launched is a spawn of r1 whose shim is forked and whose dial returned
// a connection: the hello is out.
func launched(t *testing.T) *Daemon {
	t.Helper()
	d := serving(t)
	d.Step(Spawn{Lane: r1, Server: "a", Port: 1})
	d.Step(Staged{Lane: r1, OK: true})
	d.Step(PublishDone{Lane: r1, Outcome: PublishedOK})
	d.Step(ShimForked{Lane: r1, OK: true})
	d.Step(Dialed{Try: d.wait(), Conn: conn1})
	return d
}

// held is launched with the hello answered.
func held(t *testing.T) *Daemon {
	t.Helper()
	d := launched(t)
	out := d.Step(StatusFrame{On: On{r1, conn1}, Status: status()})
	if !slices.Contains(out, Effect(Held{Lane: r1, Status: status()})) {
		t.Fatalf("hello reply: %v", out)
	}
	return d
}

// signalled is held with SIGINT sent as number 1.
func signalled(t *testing.T, d *Daemon) {
	t.Helper()
	out := d.Step(Signal{Lane: r1, Sig: core.SigInt})
	if !slices.Contains(out, Effect(SendSignal{Lane: r1, Conn: conn1, N: 1, Sig: core.SigInt})) {
		t.Fatalf("signal: %v", out)
	}
}

// retrying is held whose run ended and whose first CreateSettled failed:
// T3 waits for its Retry timer.
func retrying(t *testing.T) *Daemon {
	t.Helper()
	d := held(t)
	d.Step(EOF{On: On{r1, conn1}})
	d.Step(Probed{Try: d.wait(), Inputs: Inputs{Lock: LockFree, FilesOK: true, Child: true, End: true}})
	d.Step(LogRead{r1})
	d.Step(ExitApplied{Lane: r1})
	d.Step(SettledCreated{Lane: r1})
	return d
}

// retryTimer is the Retry timer d lists for r1.
func retryTimer(t *testing.T, d *Daemon) Event {
	t.Helper()
	for _, ev := range d.Timers() {
		if r, ok := ev.(Retry); ok && r.Run == "r1" {
			return ev
		}
	}
	t.Fatalf("no Retry armed: %v", d.Timers())
	return nil
}

// TestLeftWaitsAreInert: a timer or result of a wait the run has left
// changes nothing, also when it arrives in a later wait of the same
// connection or spawn job (review r3, finding 1, and its siblings). Each
// case returns the daemon in its later wait and the stale event.
func TestLeftWaitsAreInert(t *testing.T) {
	answered := func(t *testing.T, stale func(*Daemon) Event) (*Daemon, Event) {
		d := launched(t)
		ev := stale(d)
		d.Step(StatusFrame{On: On{r1, conn1}, Status: status()})
		return d, ev
	}
	cases := []struct {
		name string
		run  func(t *testing.T) (*Daemon, Event)
	}{
		{"the greeting's deadline after the hello reply", func(t *testing.T) (*Daemon, Event) {
			return answered(t, func(d *Daemon) Event { return Deadline{d.wait()} })
		}},
		{"the start timeout after the hello reply", func(t *testing.T) (*Daemon, Event) {
			return answered(t, func(*Daemon) Event { return StartTimeout{r1} })
		}},
		{"the shim's exit after the hello reply", func(t *testing.T) (*Daemon, Event) {
			return answered(t, func(*Daemon) Event { return ChildExited{r1} })
		}},
		{"a backoff of the run's wait while it is held", func(t *testing.T) (*Daemon, Event) {
			return answered(t, func(d *Daemon) Event { return Backoff{d.wait()} })
		}},
		{"the first settlement retry in the second retry wait", func(t *testing.T) (*Daemon, Event) {
			d := retrying(t)
			ev := retryTimer(t, d)
			if out := d.Step(ev); !slices.Equal(out, []Effect{CreateSettled{r1}}) {
				t.Fatalf("retry: %v", out)
			}
			d.Step(SettledCreated{Lane: r1})
			if retryTimer(t, d) == ev {
				t.Fatalf("the second retry wait arms the first one's timer %v", ev)
			}
			return d, ev
		}},
		{"ack 1's deadline while signal 2 waits", func(t *testing.T) (*Daemon, Event) {
			d := held(t)
			signalled(t, d)
			ev := Deadline{d.wait()}
			d.Step(AckFrame{On: On{r1, conn1}, N: 1, Result: core.Delivered})
			d.Step(Signal{Lane: r1, Sig: core.SigKill})
			return d, ev
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, ev := c.run(t)
			before := *d.Run("r1")
			if out := d.Step(ev); len(out) != 0 || *d.Run("r1") != before {
				t.Fatalf("%T%+v: %v, run %+v", ev, ev, out, *d.Run("r1"))
			}
		})
	}
}

// TestDeadlineWithNothingOutstanding: a proven session with no signal out
// arms no deadline, and takes none.
func TestDeadlineWithNothingOutstanding(t *testing.T) {
	d := held(t)
	if tm := d.Timers(); len(tm) != 0 {
		t.Fatalf("timers: %v", tm)
	}
	if out := d.Step(Deadline{d.wait()}); len(out) != 0 || !d.Run("r1").Held() {
		t.Fatalf("deadline: %v", out)
	}
}

// TestSecondRedialDialsOnce: a Redial that is not armed (the dial is out)
// starts no second dial, so one connection is open at a time.
func TestSecondRedialDialsOnce(t *testing.T) {
	d := serving(t)
	d.Step(Spawn{Lane: r1, Server: "a", Port: 1})
	d.Step(Staged{Lane: r1, OK: true})
	d.Step(PublishDone{Lane: r1, Outcome: PublishedOK})
	d.Step(ShimForked{Lane: r1, OK: true})
	if out := d.Step(Redial{d.wait()}); len(out) != 0 {
		t.Fatalf("redial while dialing: %v", out)
	}
}

// TestStartSurvivesUnansweredHello: an end of file before the hello's
// reply does not end d4. The run redials while the start timeout stays
// armed, and only that timeout leads to SpawnUnresolved (review r4,
// finding 2).
func TestStartSurvivesUnansweredHello(t *testing.T) {
	d := launched(t)
	if out := d.Step(EOF{On: On{r1, conn1}}); !slices.Equal(out, []Effect{CloseConn{r1, conn1}}) {
		t.Fatalf("end of file: %v", out)
	}
	if !slices.Contains(d.Timers(), Event(StartTimeout{r1})) || !slices.Contains(d.Timers(), Event(Redial{d.wait()})) {
		t.Fatalf("timers after end of file: %v", d.Timers())
	}
	d.Step(Redial{d.wait()})
	if out := d.Step(Dialed{Try: d.wait()}); len(out) != 0 || d.Run("r1").Kind != Launched {
		t.Fatalf("a failed redial: %v, %+v", out, *d.Run("r1"))
	}
	d.Step(StartTimeout{r1})
	d.Step(Probed{Try: d.wait(), Inputs: Inputs{Lock: LockHeld, FilesOK: true, Child: true}})
	if out := d.Step(Dialed{Try: d.wait()}); !slices.Contains(out, Effect(SpawnUnresolved{r1})) {
		t.Fatalf("at the start timeout: %v", out)
	}
}

// TestHelloErrors: the error code version makes the run Recorded{version};
// any other error code, Recorded{silent}.
func TestHelloErrors(t *testing.T) {
	for _, c := range []struct {
		version bool
		why     Why
	}{{true, WhyVersion}, {false, WhySilent}} {
		d := serving(t, inventoried)
		d.Step(Probed{Try: d.wait(), Inputs: Inputs{Lock: LockHeld, FilesOK: true, Child: true}})
		d.Step(Dialed{Try: d.wait(), Conn: conn1})
		out := d.Step(ErrorFrame{On: On{r1, conn1}, Version: c.version})
		want := []Effect{CloseConn{r1, conn1}, Recorded{Lane: r1, Server: "a", Port: 1, Why: c.why}}
		if !slices.Equal(out, want) {
			t.Errorf("version %v: %v, want %v", c.version, out, want)
		}
	}
}

// TestAckKeepsStatusWhole: an executed ack leaves the proven status as
// received (review r3, finding 3), numbers the next signal after it, and
// counts as stop evidence of a lost run (design 4.4).
func TestAckKeepsStatusWhole(t *testing.T) {
	d := held(t)
	d.Step(ReadyMatched{r1})
	signalled(t, d)
	d.Step(AckFrame{On: On{r1, conn1}, N: 1, Result: core.Delivered})
	out := d.Step(ReadyCreated{Lane: r1, OK: true})
	if !slices.Contains(out, Effect(Held{Lane: r1, Ready: true, Status: status()})) {
		t.Fatalf("ready: %v", out)
	}
	out = d.Step(Signal{Lane: r1, Sig: core.SigKill})
	if !slices.Contains(out, Effect(SendSignal{Lane: r1, Conn: conn1, N: 2, Sig: core.SigKill})) {
		t.Fatalf("second signal: %v", out)
	}
	d.Step(EOF{On: On{r1, conn1}})
	out = d.Step(Probed{Try: d.wait(), Inputs: Inputs{Lock: LockFree, FilesOK: true, Child: true, BootSpec: "1", BootNow: "1", Members: MembersNone}})
	if r := d.Run("r1"); r.Kind != Ended || !r.Exit.Stopped || r.Exit.End != Lost {
		t.Fatalf("lost run: %+v, %v", r.Exit, out)
	}
}

// TestSpawnFailures: a failed stage answers the spawn and releases the
// run; a failed fork is resolved by classify (review r3, finding 5).
func TestSpawnFailures(t *testing.T) {
	d := serving(t)
	d.Step(Spawn{Lane: r1, Server: "a", Port: 1})
	if out := d.Step(Staged{Lane: r1}); !slices.Equal(out, []Effect{SpawnFailed{r1, SpawnFailedStage}, Released{r1}}) || d.Run("r1") != nil {
		t.Fatalf("stage failed: %v", out)
	}
	d.Step(Spawn{Lane: r1, Server: "a", Port: 1})
	d.Step(Staged{Lane: r1, OK: true})
	d.Step(PublishDone{Lane: r1, Outcome: PublishedOK})
	d.Step(ShimForked{Lane: r1})
	out := d.Step(Probed{Try: d.wait(), Inputs: Inputs{Lock: LockFree, FilesOK: true}})
	if !slices.Equal(out, []Effect{SpawnFailed{r1, SpawnNeverRan}, ReadLog{r1}}) {
		t.Fatalf("fork failed: %v", out)
	}
}

// A withdrawn request is never sent again, its ack is dropped, and the
// next request is numbered above it.
func TestWithdrawDropsTheRequest(t *testing.T) {
	d := held(t)
	signalled(t, d)
	d.Step(Withdraw{Lane: r1})
	if out := d.Step(AckFrame{On: On{r1, conn1}, N: 1, Result: core.Delivered}); len(out) != 0 {
		t.Fatalf("the ack of a withdrawn request: %v", out)
	}
	out := d.Step(Signal{Lane: r1, Sig: core.SigTerm})
	if !slices.Contains(out, Effect(SendSignal{Lane: r1, Conn: conn1, N: 2, Sig: core.SigTerm})) {
		t.Fatalf("the next request: %v", out)
	}
}

// A request withdrawn before the shim executed it is asked again with the
// same number when the same signal is wanted again: the shim executes the
// signal once.
func TestWithdrawnSignalIsAskedAgainWithItsNumber(t *testing.T) {
	d := held(t)
	signalled(t, d)
	d.Step(Withdraw{Lane: r1})
	out := d.Step(Signal{Lane: r1, Sig: core.SigInt})
	if !slices.Contains(out, Effect(SendSignal{Lane: r1, Conn: conn1, N: 1, Sig: core.SigInt})) {
		t.Fatalf("the withdrawn SIGINT asked again: %v", out)
	}
}

// The end's uptime is end.json's.
func TestEndCarriesUptime(t *testing.T) {
	d := held(t)
	d.Step(EOF{On: On{r1, conn1}})
	d.Step(Probed{Try: d.wait(), Inputs: Inputs{Lock: LockFree, FilesOK: true, Child: true, End: true, EndUptimeMs: 61_000}})
	out := d.Step(LogRead{r1})
	if !slices.Contains(out, Effect(RunEnded{r1, Evidence{End: ExitedRun, Known: true, UptimeMs: 61_000}})) {
		t.Fatalf("the end: %v", out)
	}
}

// Two portless servers run together: port 0 reserves nothing.
func TestPortlessSpawnsShareNoPort(t *testing.T) {
	d := serving(t, Found{ID: "r0", Server: "a", Port: 0, SpecOK: true})
	out := d.Step(Spawn{Lane: r1, Server: "b", Port: 0})
	if !slices.Contains(out, Effect(StageDir{Lane: r1, Server: "b", Port: 0})) {
		t.Fatalf("a portless spawn beside a portless run: %v", out)
	}
	out = d.Step(Spawn{Lane: Lane{Run: "r2"}, Server: "c", Port: 0})
	if !slices.Contains(out, Effect(StageDir{Lane: Lane{Run: "r2"}, Server: "c", Port: 0})) {
		t.Fatalf("a second portless spawn: %v", out)
	}
}

// TestUnreadableEntryStaysRecorded: an entry whose spec.json could not be
// read at the inventory is never held, even when a later probe reads the
// file and the run answers its hello. It stays Recorded with its reason.
func TestUnreadableEntryStaysRecorded(t *testing.T) {
	d := serving(t, Found{ID: "r1", SpecOK: false})
	d.Step(Probed{Try: d.wait(), Inputs: Inputs{Lock: LockHeld, FilesOK: true, Child: true}})
	d.Step(Dialed{Try: d.wait(), Conn: conn1})
	out := d.Step(StatusFrame{On: On{r1, conn1}, Status: status()})
	for _, e := range out {
		if _, ok := e.(Held); ok {
			t.Fatalf("an unreadable entry was held: %v", out)
		}
	}
	if !slices.Contains(out, Effect(Recorded{Lane: r1, Why: WhyUnreadable})) {
		t.Fatalf("an unreadable entry is not recorded with its reason: %v", out)
	}
}

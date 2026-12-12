package supervisor

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/padmk/portside/internal/supervisor/host"
	"github.com/padmk/portside/internal/supervisor/loop"
)

// This file holds the requests: each posts one loop event to the host
// and waits for its answer until an absolute deadline.

// StartOptions tune a start or a restart.
type StartOptions struct {
	// UntilReady answers for the run the request admitted once that run
	// is ready (a task's once it exited 0), or with a *NotReadyError: the
	// run ended (with its last lines of output), was stopped or replaced,
	// its start failed, or Timeout passed. Background restarts go on by
	// the server's policy whatever the answer.
	UntilReady bool
	// Timeout bounds the whole request from its call, admission included;
	// zero is the request's default wait. A start until ready the caller
	// stops waiting for goes on.
	Timeout time.Duration
	// Done, when it closes, ends the wait as Timeout does: the caller went
	// away. Nil never closes.
	Done <-chan struct{}
}

// deadline is the absolute end of a request made at now that waits def
// by default.
func (o StartOptions) deadline(now time.Time, def time.Duration) time.Time {
	if o.Timeout > 0 {
		return now.Add(o.Timeout)
	}
	return now.Add(def)
}

// NotReadyError is a start until ready whose admitted run did not become
// ready: it ended, was stopped or replaced, its start failed, or the
// caller's deadline passed. Its text is the server's name and Reason; an
// answer that already names the server (a bulk result) shows Reason.
type NotReadyError struct{ Server, Reason string }

func (e *NotReadyError) Error() string { return e.Server + ": " + e.Reason }

// ErrBusy is the answer to a request on a server, or a daemon, in a
// transition the request cannot join, or to one the daemon reached after
// it stopped: nothing changed, and the same request may be sent again in
// a moment.
var ErrBusy = host.ErrBusy

// ErrNotSaved is a Stop that ended its server but whose intent could not
// be saved (known limit L36): the server is stopped and may start again
// when the daemon restarts. The error's text is the loop's.
var ErrNotSaved = errors.New("not saved")

// StopNotSaved begins the text of a Stop whose intent could not be saved;
// the reason follows it.
const StopNotSaved = loop.ErrStopNotSaved

// ErrNotFound is a request for a server the daemon does not have, or one a
// reload removed before its start was ready. The error's text names it.
var ErrNotFound = errors.New("not found")

// ErrOverridden is a request a later one undid: a start a Stop withdrew,
// or a Stop a Start superseded. The error's text says which.
var ErrOverridden = errors.New("overridden")

// ErrReplacedSince is the reply to a start or restart whose server's name
// resolves to another record by the time the reply is built (ReplyView):
// the reply does not describe the successor.
var ErrReplacedSince error = kindError{msg: "the server was replaced after its start was answered", kind: ErrOverridden}

// ErrRunChanged is StopRun's answer when the run it was given is no longer
// the server's: nothing was stopped.
var ErrRunChanged = errors.New(loop.ErrRunChanged)

// kindError is an error with its own text that errors.Is matches to its
// sentinel, such as ErrPortBusy with the text naming the holder.
type kindError struct {
	msg  string
	kind error
}

func (e kindError) Error() string        { return e.msg }
func (e kindError) Is(target error) bool { return target == e.kind }

// submit steps the loop with the event mk builds for a new waiter and
// returns the channel of its answer, which may already hold it.
func (s *Supervisor) submit(mk func(*host.Host, loop.WaiterID) loop.Event) (<-chan host.Answer, error) {
	return host.Call(s.h, time.Now().Add(requestWait), func(h *host.Host) <-chan host.Answer {
		id, ch := h.Waiter()
		h.Step(mk(h, id))
		return ch
	})
}

// decidedRecords is the record each request for a name is decided for: the
// one the published views name for it when the request is made, "" for a
// name they lack. The names are read from one snapshot, so a batch is
// decided together. The host refuses a request if it has replaced that
// record by the time the request reaches it.
func (s *Supervisor) decidedRecords(names []string) []loop.RecordID {
	out := make([]loop.RecordID, len(names))
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.snap == nil {
		return out
	}
	for i, n := range names {
		v, _ := s.snap.View(n)
		out[i] = v.ID
	}
	return out
}

// decidedRecord is decidedRecords for one name.
func (s *Supervisor) decidedRecord(name string) loop.RecordID {
	return s.decidedRecords([]string{name})[0]
}

// await waits for an answer on ch until deadline.
func await(ch <-chan host.Answer, deadline time.Time) (loop.Outcome, error) {
	a, ok := awaitUntil(ch, deadline, nil)
	if !ok {
		return loop.Outcome{}, host.ErrNoAnswer
	}
	return a.Outcome, nil
}

// inform posts ev, a finding nobody waits for, to the host.
func (s *Supervisor) inform(ev loop.Event) {
	s.h.Post(func() { s.h.Step(ev) })
}

// outcomeErr is the error a caller gets for o: nil only for a start that
// ran or was accepted and a stop that ended its run. A start's failure
// gets its output from startErr or readyErr.
func (s *Supervisor) outcomeErr(o loop.Outcome) error {
	switch o.Kind {
	case loop.OK, loop.Accepted:
		return nil
	case loop.PortBusy:
		return kindError{msg: ErrPortBusy.Error() + ": " + o.Err, kind: ErrPortBusy}
	case loop.RunChanged:
		return ErrRunChanged
	case loop.Busy:
		return ErrBusy
	case loop.SaveFailed:
		return kindError{msg: o.Err, kind: ErrNotSaved}
	case loop.Unknown, loop.Removed:
		return kindError{msg: o.Err, kind: ErrNotFound}
	case loop.Withdrawn:
		return kindError{msg: o.Err, kind: ErrOverridden}
	case loop.Superseded:
		return kindError{msg: "started again before the stop ended", kind: ErrOverridden}
	case loop.Refused, loop.Failed, loop.NotStopped, loop.Replaced:
	}
	return errors.New(o.Err)
}

// Start launches a server and, first, every server it depends on. It
// returns once the loop answered the start: the run it spawned holds a
// proven session, or the start failed, which includes a run that ended
// before this daemon saw it running, or the start was withdrawn by a Stop
// or removed by a reload (an error saying so). A start of a server that
// depends on others returns nil once it was admitted (loop.Accepted): it
// waits for them, which may take minutes. A Start of a server that
// already runs returns nil at once, and one of a server that is starting
// joins that start. A server in another transition (stopping,
// restarting, renaming), or a daemon shutting down, answers ErrBusy. With
// opt.UntilReady it returns once the run it admitted (the one already
// running, or the one it starts) is ready, or why it is not.
func (s *Supervisor) Start(name string, opt StartOptions) error {
	return s.StartTogether([]string{name}, opt)[0].Err
}

// Result is the answer to one target of a start or restart. Err is nil
// for success, as Start returns it; the rest binds the answer to the
// record it was decided for and to the views of the step that gave it
// (for a target no step answered in time, the views when the wait
// ended), which ReplyView shows.
type Result struct {
	Err    error
	name   string
	record loop.RecordID
	snap   *host.Snapshot
}

// StartTogether admits every target in one step, at one request time, and
// returns the result of each start in the order requested, as Start
// returns it; with opt.UntilReady each waits for its own admitted run,
// all within one deadline. A name given twice is started once.
func (s *Supervisor) StartTogether(names []string, opt StartOptions) []Result {
	return s.together(names, opt, opt.deadline(time.Now(), requestWait), func(t []loop.Target) loop.Event { return loop.StartTogether{Targets: t} })
}

// admitted is the waiter of one target the host admitted, with the
// channel of its answer.
type admitted struct {
	id loop.WaiterID
	ch <-chan host.Answer
}

// together admits the targets of one Start or Restart, a name given twice
// once, in the one event ev builds, and collects each answer until
// deadline.
func (s *Supervisor) together(names []string, opt StartOptions, deadline time.Time, ev func([]loop.Target) loop.Event) []Result {
	idx := map[string]int{}
	var unique []string
	for _, n := range names {
		if _, ok := idx[n]; !ok {
			idx[n] = len(unique)
			unique = append(unique, n)
		}
	}
	out := make([]Result, len(names))
	if len(unique) == 0 {
		return out
	}
	s.mu.Lock()
	for _, n := range unique {
		if r := s.recs[n]; r != nil {
			r.starts++
		}
	}
	s.mu.Unlock()
	decided := s.decidedRecords(unique)
	res := make([]Result, len(unique))
	for i, n := range unique {
		res[i] = Result{name: n, record: decided[i]}
	}
	ws, err := s.admit(unique, decided, opt, deadline, ev)
	if err != nil {
		for i := range res {
			res[i].Err = err
		}
	} else {
		s.collect(res, ws, opt, deadline)
	}
	for i, n := range names {
		out[i] = res[idx[n]]
	}
	return out
}

// collect waits for the answer of each target until deadline, or until
// opt.Done closes. When each target answers is the loop's decision; a
// start of a server that depends on others answers in the step that
// admitted it (loop.Accepted). A waiter left without an answer is
// abandoned (loop.Abandon): its start goes on, and a start until ready
// says how far the server got, even when its answer arrives in that
// moment (known limit L29).
func (s *Supervisor) collect(res []Result, ws []admitted, opt StartOptions, deadline time.Time) {
	for i, w := range ws {
		a, ok := awaitUntil(w.ch, deadline, opt.Done)
		switch {
		case !ok:
			s.h.Abandon(w.id)
			// No step answered: the record shows how far it got by now.
			s.mu.Lock()
			res[i].snap = s.snap
			s.mu.Unlock()
			res[i].Err = host.ErrNoAnswer
			if opt.UntilReady {
				res[i].Err = s.notReadyYet(res[i].name, res[i].record, opt.Timeout)
			}
		case opt.UntilReady:
			res[i].snap, res[i].Err = a.Snap, s.readyErr(res[i].name, a)
		default:
			res[i].snap, res[i].Err = a.Snap, s.startErr(res[i].name, a)
		}
	}
}

// awaitUntil waits for an answer on ch until deadline or until done
// closes, whichever comes first; false when none came.
func awaitUntil(ch <-chan host.Answer, deadline time.Time, done <-chan struct{}) (host.Answer, bool) {
	// A previous target may have consumed the batch deadline while
	// this answer was already waiting in its buffered channel.
	select {
	case a := <-ch:
		return a, true
	default:
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case a := <-ch:
		return a, true
	case <-timer.C:
	case <-done:
	}
	return host.Answer{}, false
}

// readyErr is the error of a start until ready of name with answer a:
// nil once its run was ready, a *NotReadyError when the request was
// admitted and its run, or its start, said otherwise; a server a reload
// removed meanwhile is ErrNotFound, as for a start that does not wait.
// The text of the end of a run carries that run's last lines
// (host.withRunTail), a prerequisite's failure that server's as the
// answering step showed it.
func (s *Supervisor) readyErr(name string, a host.Answer) error {
	switch a.Kind {
	case loop.OK:
		return nil
	case loop.Failed, loop.Withdrawn:
		msg := a.Err
		if a.Dependency != "" {
			msg = s.withTail(a.Snap, a.Dependency, a.Err)
		}
		return &NotReadyError{Server: name, Reason: msg}
	default:
		return s.outcomeErr(a.Outcome)
	}
}

// notReadyYet is the error of a start until ready of name's record rec
// that got no answer by its deadline, with the last lines of its output
// while the name is still that record's; the start goes on.
func (s *Supervisor) notReadyYet(name string, rec loop.RecordID, timeout time.Duration) error {
	msg := fmt.Sprintf("not ready after %s", timeout)
	s.mu.Lock()
	r := s.recs[name]
	if r != nil && r.record == rec {
		msg = strings.Join(append([]string{msg}, r.logs.Tail(5, 240)...), "\n")
	}
	s.mu.Unlock()
	return &NotReadyError{Server: name, Reason: msg}
}

// startErr is the error of a start of name with answer a. A start that
// failed on the run it spawned (a.Run) already carries that run's last
// lines (host.withRunTail); one that failed without naming a run carries
// the server's.
func (s *Supervisor) startErr(name string, a host.Answer) error {
	if a.Kind == loop.Failed && a.Dependency == "" && a.Run == "" {
		return errors.New(s.withTail(a.Snap, name, a.Err))
	}
	if a.Kind == loop.Failed && a.Dependency != "" {
		return errors.New(s.withTail(a.Snap, a.Dependency, a.Err))
	}
	return s.outcomeErr(a.Outcome)
}

// withTail is msg with the last lines of name's output after it, when name
// had ended in snap.
func (s *Supervisor) withTail(snap *host.Snapshot, name, msg string) string {
	if snap == nil {
		return msg
	}
	v, ok := snap.View(name)
	s.mu.Lock()
	r := s.recs[name]
	s.mu.Unlock()
	if ok && r != nil && r.record == v.ID && (v.Status == loop.Crashed || v.Status == loop.Exited) {
		if tail := r.logs.Tail(5, 240); len(tail) > 0 {
			return strings.TrimSpace(msg + "\n" + strings.Join(tail, "\n"))
		}
	}
	return msg
}

// Stop ends a server gracefully: Ctrl-C to its process group, then SIGTERM,
// then SIGKILL. It returns once the run has ended and the state that keeps
// the server stopped is saved, or with an error saying what is left.
func (s *Supervisor) Stop(name string) error { return s.StopRun(name, "") }

// StopRun is Stop for name's live run run (from ManagedRun), or for
// whatever name runs with run "": once another run or none is the
// server's, it stops nothing and returns ErrRunChanged.
func (s *Supervisor) StopRun(name, run string) error {
	return s.stop(name, s.decidedRecord(name), run, false)
}

// Dismiss stops a server on request. A temporary server is removed as well,
// with its log files.
func (s *Supervisor) Dismiss(name string) error { return s.DismissRun(name, "") }

// DismissRun is Dismiss for name's run run, as StopRun stops it.
func (s *Supervisor) DismissRun(name, run string) error {
	return s.stop(name, s.decidedRecord(name), run, true)
}

// StopBatch is the record each name of a batch of Stops is decided for,
// captured from one snapshot before any of the batch is dispatched.
type StopBatch map[string]loop.RecordID

// DecideStops captures the batch's records: a name the snapshot lacks has
// none, and its Stop is refused.
func (s *Supervisor) DecideStops(names []string) StopBatch {
	decided := s.decidedRecords(names)
	batch := make(StopBatch, len(names))
	for i, n := range names {
		batch[n] = decided[i]
	}
	return batch
}

// DecideAllStops includes temporary copies as well as configured servers.
// Capture names and identities together so a replacement cannot join the
// batch between listing the servers and stopping them.
func (s *Supervisor) DecideAllStops() ([]string, StopBatch) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	batch := make(StopBatch)
	for _, v := range s.snap.Views {
		if !v.Dropped {
			names = append(names, v.Name)
			batch[v.Name] = v.ID
		}
	}
	return names, batch
}

// DismissDecided dismisses name as batch decided it: a record the name has
// been replaced by since is refused, and never stopped in its place.
func (s *Supervisor) DismissDecided(name string, batch StopBatch) error {
	return s.stop(name, batch[name], "", true)
}

// stop asks for the stop of name's record: record is the one the caller
// decided for, "" for none, which the host refuses.
func (s *Supervisor) stop(name string, record loop.RecordID, run string, dismiss bool) error {
	ch, err := s.submit(func(h *host.Host, w loop.WaiterID) loop.Event {
		return loop.Stop{Name: name, Record: record, Waiter: w, Run: run, Dismiss: dismiss}
	})
	if err != nil {
		return err
	}
	o, err := await(ch, time.Now().Add(s.stopWait()))
	if err != nil {
		return err
	}
	return s.outcomeErr(o)
}

// stopWait bounds a request that waits for stops: the longest ladder of
// any server and the shutdown's margin, which also covers a stop accepted
// during the shutdown, answered once the final state is written.
func (s *Supervisor) stopWait() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	grace := time.Duration(loop.DefaultGrace)
	for _, r := range s.recs {
		grace = max(grace, r.cfg.Stop)
	}
	for run := range s.snap.Runs {
		if m := s.metaLocked(run); m != nil {
			grace = max(grace, m.Def.Stop)
		}
	}
	return grace + time.Duration(loop.TermWait+loop.KillWait+loop.StopMargin+loop.ShutdownMargin) + 10*time.Second
}

// Restart stops a server (if running) and starts it again, as
// RestartTogether does for one.
func (s *Supervisor) Restart(name string, opt StartOptions) error {
	return s.RestartTogether([]string{name}, opt)[0].Err
}

// RestartTogether restarts names as one: it stops those that run, and once
// every stop has ended it starts them, so a dependent never comes up
// against a dependency about to go down. Each server stays wanted
// throughout and offers Stop; a Stop cancels its start, and a Start
// meanwhile joins the restart. It returns the result of each name as
// StartTogether does; with opt.UntilReady each answers for its fresh run.
// A name given twice is restarted once.
func (s *Supervisor) RestartTogether(names []string, opt StartOptions) []Result {
	return s.together(names, opt, opt.deadline(time.Now(), s.stopWait()+requestWait), func(t []loop.Target) loop.Event { return loop.Restart{Targets: t} })
}

// admit steps the event ev builds from one target per name, each decided
// for its record and with its own waiter, and returns the waiters. Once
// the shutdown was accepted (the host is fenced) it steps nothing and
// answers ErrBusy, even before the loop has seen the shutdown.
func (s *Supervisor) admit(names []string, decided []loop.RecordID, opt StartOptions, deadline time.Time, ev func([]loop.Target) loop.Event) ([]admitted, error) {
	type result struct {
		ws     []admitted
		fenced bool
	}
	res, err := host.Call(s.h, deadline, func(h *host.Host) result {
		if h.Fenced() {
			return result{fenced: true}
		}
		targets := make([]loop.Target, len(names))
		out := make([]admitted, len(names))
		for i, n := range names {
			id, ch := h.Waiter()
			targets[i] = loop.Target{Name: n, Record: decided[i], Waiter: id, UntilReady: opt.UntilReady}
			out[i] = admitted{id: id, ch: ch}
		}
		h.Step(ev(targets))
		return result{ws: out}
	})
	switch {
	case err != nil:
		return nil, err
	case res.fenced:
		return nil, ErrBusy
	}
	return res.ws, nil
}

// requestWait bounds a request that answers once the loop decided it
// without waiting for a run's stop: a start's launch, a reload.
const requestWait = 2 * time.Minute

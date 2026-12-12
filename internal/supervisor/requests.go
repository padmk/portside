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

var errShuttingDown = errors.New(loop.ErrShuttingDown)

// ErrBusy is the answer to a request on a server, or a daemon, in a
// transition the request cannot join: nothing changed, and the same
// request may be sent again in a moment.
var ErrBusy = errors.New(loop.ErrBusy)

// ErrRunChanged is StopRun's answer when the run it was given is no longer
// the server's: nothing was stopped.
var ErrRunChanged = errors.New(loop.ErrRunChanged)

// portBusyError is a start that found its port held by another process:
// errors.Is(err, ErrPortBusy) holds, and the text names the holder.
type portBusyError struct{ msg string }

func (e portBusyError) Error() string        { return e.msg }
func (e portBusyError) Is(target error) bool { return target == ErrPortBusy }

// submit steps the loop with the event mk builds for a new waiter and
// returns the channel of its answer, which may already hold it.
func (s *Supervisor) submit(mk func(*host.Host, loop.WaiterID) loop.Event) (<-chan loop.Outcome, error) {
	return host.Call(s.h, time.Now().Add(requestWait), func(h *host.Host) <-chan loop.Outcome {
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
func await(ch <-chan loop.Outcome, deadline time.Time) (loop.Outcome, error) {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case o := <-ch:
		return o, nil
	case <-timer.C:
		return loop.Outcome{}, host.ErrNoAnswer
	}
}

// answered returns the answer already in ch, if any.
func answered(ch <-chan loop.Outcome) (loop.Outcome, bool) {
	select {
	case o := <-ch:
		return o, true
	default:
		return loop.Outcome{}, false
	}
}

// inform posts ev, a finding nobody waits for, to the host.
func (s *Supervisor) inform(ev loop.Event) {
	s.h.Post(func() { s.h.Step(ev) })
}

// outcomeErr is the error a caller gets for o: nil for a start that ran,
// was withdrawn or was removed, and for a stop that ended its run or that
// a later start superseded. A start that failed because a prerequisite
// did carries that server's last lines of output.
func (s *Supervisor) outcomeErr(o loop.Outcome) error {
	switch o.Kind {
	case loop.OK, loop.Withdrawn, loop.Removed, loop.Superseded:
		return nil
	case loop.Failed:
		if o.Dependency != "" {
			return errors.New(s.withTail(o.Dependency, o.Err))
		}
		return errors.New(o.Err)
	case loop.PortBusy:
		return portBusyError{msg: ErrPortBusy.Error() + ": " + o.Err}
	case loop.RunChanged:
		return ErrRunChanged
	case loop.Refused:
		if o.Err == loop.ErrShuttingDown {
			return errShuttingDown
		}
	case loop.Busy:
		return ErrBusy
	case loop.SaveFailed:
		if why, ok := strings.CutPrefix(o.Err, loop.ErrStopNotSaved); ok {
			return fmt.Errorf("%s: %s; %s", StopNotSaved, why, stopNotSavedHint)
		}
	case loop.Unknown, loop.Unresolved, loop.NotStopped, loop.Replaced:
	}
	return errors.New(o.Err)
}

// StopNotSaved begins the error of a Stop that ended its server but whose
// intent could not be saved (known limit L10): the server is stopped, and
// clients show it as such, with the reason after it.
const StopNotSaved = "stopped, but the state could not be saved"

// stopNotSavedHint says what the unsaved intent means for the user.
const stopNotSavedHint = "it may start again when the daemon restarts"

// startsEarly says a start of v answers once it was asked for: it waits
// for the servers it depends on, which may take minutes.
func (s *Supervisor) startsEarly(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.recs[name]
	return r != nil && len(r.cfg.DependsOn) > 0
}

// Start launches a server and, first, every server it depends on. It
// returns once the launch has been settled: the process started, or the
// start failed, which includes a run that ended before this daemon saw it
// running. A launch whose helper had not answered yet counts as started
// (startErr): its run is watched, and the server's view says how it
// went. It returns
// nil at once when the server depends on others (the start waits for
// them), or when it already runs; a Start of a server that is starting
// joins that start. A server in another transition (stopping, restarting,
// renaming), or a daemon shutting down, answers ErrBusy. With
// opt.UntilReady it returns once the run it admitted (the one already
// running, or the one it starts) is ready, or why it is not.
func (s *Supervisor) Start(name string, opt StartOptions) error {
	return s.StartTogether([]string{name}, opt)[0]
}

// StartTogether admits every target in one step and returns the result of
// each start in the order requested; with opt.UntilReady each waits for
// its own admitted run, all within one deadline.
func (s *Supervisor) StartTogether(names []string, opt StartOptions) []error {
	errs := make([]error, len(names))
	if len(names) == 0 {
		return errs
	}
	deadline := opt.deadline(time.Now(), requestWait)
	s.mu.Lock()
	ending := s.ending
	for _, name := range names {
		if r := s.recs[name]; r != nil {
			r.starts++
		}
	}
	s.mu.Unlock()
	var ws []admitted
	err := ErrBusy
	if !ending {
		decided := s.decidedRecords(names)
		ws, err = s.admit(names, decided, opt, deadline, func(t []loop.Target) loop.Event { return loop.StartTogether{Targets: t} })
	}
	if err != nil {
		for i := range errs {
			errs[i] = err
		}
		return errs
	}
	if opt.UntilReady {
		s.collectReady(names, ws, errs, opt, deadline)
	} else {
		s.collectStartResults(names, ws, errs, deadline)
	}
	return errs
}

// admitted is the waiter of one target the host admitted, with the
// channel of its answer.
type admitted struct {
	id loop.WaiterID
	ch <-chan loop.Outcome
}

// collectReady waits for the answer of each start until ready until
// deadline, or until opt.Done closes. A waiter left without an answer is
// abandoned (loop.Abandon): its start goes on, and its error says how far
// the server got.
func (s *Supervisor) collectReady(names []string, ws []admitted, errs []error, opt StartOptions, deadline time.Time) {
	for i, w := range ws {
		o, ok := awaitUntil(w.ch, deadline, opt.Done)
		if !ok {
			s.h.Abandon(w.id)
			if late, ok := answered(w.ch); ok {
				errs[i] = s.readyErr(names[i], late)
				continue
			}
			errs[i] = s.notReadyYet(names[i], opt.Timeout)
			continue
		}
		errs[i] = s.readyErr(names[i], o)
	}
}

// awaitUntil waits for an answer on ch until deadline or until done
// closes, whichever comes first; false when none came.
func awaitUntil(ch <-chan loop.Outcome, deadline time.Time, done <-chan struct{}) (loop.Outcome, bool) {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case o := <-ch:
		return o, true
	case <-timer.C:
	case <-done:
	}
	return loop.Outcome{}, false
}

// readyErr is the error of a start until ready of name with outcome o:
// nil once its run was ready, a *NotReadyError when the request was
// admitted and its run, or its start, said otherwise. The text of the
// end of a run carries that run's last lines (host.withRunTail), a
// prerequisite's failure that server's.
func (s *Supervisor) readyErr(name string, o loop.Outcome) error {
	switch o.Kind {
	case loop.OK:
		return nil
	case loop.Failed, loop.Withdrawn, loop.Removed, loop.Unresolved:
		msg := o.Err
		if o.Dependency != "" {
			msg = s.withTail(o.Dependency, o.Err)
		}
		return &NotReadyError{Server: name, Reason: msg}
	default:
		return s.outcomeErr(o)
	}
}

// notReadyYet is the error of a start until ready of name that got no
// answer by its deadline, with the last lines of its output; the start
// goes on.
func (s *Supervisor) notReadyYet(name string, timeout time.Duration) error {
	msg := fmt.Sprintf("not ready after %s", timeout)
	s.mu.Lock()
	r := s.recs[name]
	s.mu.Unlock()
	if r != nil {
		msg = strings.Join(append([]string{msg}, r.logs.Tail(5, 240)...), "\n")
	}
	return &NotReadyError{Server: name, Reason: msg}
}

// collectStartResults decides early acknowledgments for every target
// before waiting for any launch to settle.
func (s *Supervisor) collectStartResults(names []string, ws []admitted, errs []error, deadline time.Time) {
	var pending []int
	for i, w := range ws {
		if o, ok := answered(w.ch); ok {
			errs[i] = s.startErr(names[i], o)
		} else if !s.startsEarly(names[i]) {
			pending = append(pending, i)
		}
	}
	for _, i := range pending {
		o, err := await(ws[i].ch, deadline)
		if err == nil {
			err = s.startErr(names[i], o)
		}
		errs[i] = err
	}
}

// startErr is the error of a start of name with outcome o: a launch whose
// helper had not answered yet counts as started. A start that failed on
// the run it spawned (o.Run) already carries that run's last lines
// (host.withRunTail); one that failed without naming a run carries the
// server's.
func (s *Supervisor) startErr(name string, o loop.Outcome) error {
	switch {
	case o.Kind == loop.Unresolved:
		return nil
	case o.Kind == loop.Failed && o.Dependency == "" && o.Run == "":
		return errors.New(s.withTail(name, o.Err))
	}
	return s.outcomeErr(o)
}

// withTail is msg with the last lines of name's output after it, when name
// has ended.
func (s *Supervisor) withTail(name, msg string) string {
	s.mu.Lock()
	v, ok := s.snap.View(name)
	r := s.recs[name]
	s.mu.Unlock()
	if ok && r != nil && (v.Status == loop.Crashed || v.Status == loop.Exited) {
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
		return s.stopUnanswered(ch)
	}
	return s.outcomeErr(o)
}

// stopUnanswered is the error of a Stop whose caller's deadline passed. An
// answer the host sent meanwhile wins, since it says what happened: it is
// waited for up to host.AnswerGrace before the timeout is reported.
func (s *Supervisor) stopUnanswered(ch <-chan loop.Outcome) error {
	if o, err := await(ch, time.Now().Add(host.AnswerGrace)); err == nil {
		return s.outcomeErr(o)
	}
	return errors.New("the daemon did not answer the stop in time")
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
	return s.RestartTogether([]string{name}, opt)[0]
}

// RestartTogether restarts names as one: it stops those that run, and once
// every stop has ended it starts them, so a dependent never comes up
// against a dependency about to go down. Each server stays wanted
// throughout and offers Stop; a Stop cancels its start, and a Start
// meanwhile joins the restart. It returns the error of each name, nil for
// none, as Start returns it; with opt.UntilReady each answers for its
// fresh run, as StartTogether does. A name given twice is restarted once.
func (s *Supervisor) RestartTogether(names []string, opt StartOptions) []error {
	deadline := opt.deadline(time.Now(), s.stopWait()+requestWait)
	idx := map[string]int{}
	var unique []string
	for _, n := range names {
		if _, ok := idx[n]; !ok {
			idx[n] = len(unique)
			unique = append(unique, n)
		}
	}
	errs := make([]error, len(unique))
	s.mu.Lock()
	ending := s.ending
	for _, n := range unique {
		if r := s.recs[n]; r != nil {
			r.starts++
		}
	}
	s.mu.Unlock()
	if ending {
		for i := range errs {
			errs[i] = ErrBusy
		}
	} else {
		s.restartAll(unique, errs, opt, deadline)
	}
	out := make([]error, len(names))
	for i, n := range names {
		out[i] = errs[idx[n]]
	}
	return out
}

// admit steps the event ev builds from one target per name, each decided
// for its record and with its own waiter, and returns the waiters.
func (s *Supervisor) admit(names []string, decided []loop.RecordID, opt StartOptions, deadline time.Time, ev func([]loop.Target) loop.Event) ([]admitted, error) {
	return host.Call(s.h, deadline, func(h *host.Host) []admitted {
		targets := make([]loop.Target, len(names))
		out := make([]admitted, len(names))
		for i, n := range names {
			id, ch := h.Waiter()
			targets[i] = loop.Target{Name: n, Record: decided[i], Waiter: id, UntilReady: opt.UntilReady}
			out[i] = admitted{id: id, ch: ch}
		}
		h.Step(ev(targets))
		return out
	})
}

// restartAll admits the Restart of names, whose start counts are taken,
// and collects each one's answer until deadline.
func (s *Supervisor) restartAll(names []string, errs []error, opt StartOptions, deadline time.Time) {
	decided := s.decidedRecords(names)
	ws, err := s.admit(names, decided, opt, deadline, func(t []loop.Target) loop.Event { return loop.Restart{Targets: t} })
	if err != nil {
		for i := range errs {
			errs[i] = err
		}
		return
	}
	if opt.UntilReady {
		s.collectReady(names, ws, errs, opt, deadline)
		return
	}
	for i, n := range names {
		o, ok := answered(ws[i].ch)
		if !ok && s.startsEarly(n) {
			continue
		}
		if !ok {
			var werr error
			if o, werr = await(ws[i].ch, deadline); werr != nil {
				errs[i] = werr
				continue
			}
		}
		errs[i] = s.startErr(n, o)
	}
}

// requestWait bounds a request that answers once the loop decided it
// without waiting for a run's stop: a start's launch, a reload.
const requestWait = 2 * time.Minute

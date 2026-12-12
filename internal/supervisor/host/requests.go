package host

import (
	"errors"
	"time"

	"github.com/padmk/portside/internal/supervisor/loop"
)

// AnswerGrace bounds the wait for an answer the host is sending: it sends
// the answers of a step right after it publishes that step's snapshot.
const AnswerGrace = time.Second

// Errors of a request to the host. A host that has ended answers ErrBusy,
// as the loop answers a request while the daemon stops: the caller may
// send it again, and it reaches the next daemon.
var (
	ErrBusy     = errors.New(loop.ErrBusy)
	ErrNoAnswer = errors.New("the daemon did not answer in time")
)

// post hands f to the host goroutine; false when the host has ended.
func (h *Host) Post(f func()) bool {
	select {
	case h.in <- f:
		return true
	case <-h.done:
		return false
	}
}

// Fence refuses every Start and Restart admitted from now on (Fenced),
// before the loop has seen the shutdown that follows.
func (h *Host) Fence() { h.fenced.Store(true) }

// Fenced reports whether Fence was called: an admission on the host
// goroutine that sees false ran before the shutdown was accepted.
func (h *Host) Fenced() bool { return h.fenced.Load() }

// Answer is a waiter's answer with the snapshot the host published in the
// step that gave it: the views and runs as they were when the loop
// answered, so a reply built from it describes the record and run that
// answered, not whatever holds the name later.
type Answer struct {
	loop.Outcome
	Snap *Snapshot
}

// waiter registers a new waiter on the host goroutine.
func (h *Host) Waiter() (loop.WaiterID, <-chan Answer) {
	h.nextWaiter++
	ch := make(chan Answer, 1)
	h.waiters[h.nextWaiter] = ch
	return h.nextWaiter, ch
}

// Abandon tells the host that nobody waits for w any more.
func (h *Host) Abandon(w loop.WaiterID) {
	h.Post(func() {
		delete(h.waiters, w)
		h.Step(loop.Abandon{Waiter: w})
	})
}

// Waiters counts the waiters neither answered nor abandoned. Host
// goroutine only.
func (h *Host) Waiters() int { return len(h.waiters) }

// Call runs f on the host goroutine and returns its result, waiting
// until deadline; the snapshot is published before, so the caller reads
// views that show what f did. A result that comes later is dropped with
// its channel. A request the host reaches after deadline is not run: its
// caller has already given up. One that started before deadline may still
// finish after it.
func Call[T any](h *Host, deadline time.Time, f func(*Host) T) (T, error) {
	var zero T
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	ch := make(chan T, 1)
	select {
	case h.in <- func() {
		if time.Now().After(deadline) {
			return
		}
		v := f(h)
		h.after()
		ch <- v
	}:
	case <-h.done:
		return zero, ErrBusy
	case <-timer.C:
		return zero, ErrNoAnswer
	}
	select {
	case v := <-ch:
		return v, nil
	case <-h.done:
		select {
		case v := <-ch: // f ran before the host ended
			return v, nil
		default:
			return zero, ErrBusy
		}
	case <-timer.C:
		return zero, ErrNoAnswer
	}
}

// ask steps the loop with the event mk builds for a new waiter and waits
// for the loop's answer until deadline.
func (h *Host) Ask(deadline time.Time, mk func(loop.WaiterID) loop.Event) (loop.Outcome, error) {
	ch, err := Call(h, deadline, func(h *Host) <-chan Answer {
		id, ch := h.Waiter()
		h.Step(mk(id))
		return ch
	})
	if err != nil {
		return loop.Outcome{}, err
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case a := <-ch:
		return a.Outcome, nil
	case <-h.done:
		select {
		case a := <-ch: // the loop answers every waiter before it closes
			return a.Outcome, nil
		default:
			return loop.Outcome{}, ErrBusy
		}
	case <-timer.C:
		return loop.Outcome{}, ErrNoAnswer
	}
}

// close asks the loop to close and waits until the host has ended or
// deadline passed.
func (h *Host) Close(deadline time.Time) error {
	o, err := h.Ask(deadline, func(w loop.WaiterID) loop.Event { return loop.Close{Waiter: w} })
	if errors.Is(err, ErrBusy) { // the host has ended: it is closed
		return nil
	}
	if err != nil {
		return err
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-h.done:
	case <-timer.C:
		return ErrNoAnswer
	}
	if o.Kind != loop.OK {
		return errors.New(o.Err)
	}
	return nil
}

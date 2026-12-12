package supervisor

import (
	"log"
	"time"

	"github.com/padmk/portside/internal/supervisor/host"
	"github.com/padmk/portside/internal/supervisor/loop"
)

// outboxDeadline bounds one queued event's wait for the host.
const outboxDeadline = 30 * time.Second

// tellLocked queues an event for the loop, which takes the queued events
// in order. The caller holds s.mu. The queue is delivered after s.mu is
// released, because the host calls the shell while it publishes a snapshot.
// Before the host exists, events wait in the queue.
func (s *Supervisor) tellLocked(ev loop.Event) {
	s.outbox = append(s.outbox, ev)
	if s.h != nil && !s.flushing {
		s.flushing = true
		go s.flush()
	}
}

// waitOutbox returns once the queued events are delivered, so the snapshot
// shows them: a check made right after Recover must not see a missed run as
// still due. It waits at most outboxDeadline.
func (s *Supervisor) waitOutbox() {
	deadline := time.Now().Add(outboxDeadline)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		idle := len(s.outbox) == 0 && !s.flushing
		s.mu.Unlock()
		if idle {
			return
		}
		time.Sleep(time.Millisecond)
	}
	log.Printf("state: queued hook and schedule results are still not recorded")
}

// flush delivers the queued events one at a time until none is left.
func (s *Supervisor) flush() {
	for {
		s.mu.Lock()
		if len(s.outbox) == 0 {
			s.flushing = false
			s.mu.Unlock()
			return
		}
		ev := s.outbox[0]
		s.outbox = s.outbox[1:]
		s.mu.Unlock()
		_, err := host.Call(s.h, time.Now().Add(outboxDeadline), func(h *host.Host) struct{} {
			h.Step(ev)
			return struct{}{}
		})
		if err != nil {
			// The host has ended, so the final save holds what it had, or it
			// did not answer in time; either way the result is not recorded.
			log.Printf("state: a hook or schedule result was not recorded: %v", err)
		}
	}
}

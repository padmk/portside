package supervisor

import (
	"log"
	"time"

	"github.com/padmk/portside/internal/supervisor/loop"
)

// BeginShutdown begins the daemon's shutdown once: from now on every
// start is refused, whichever route asked for it, and the shutdown route
// calls it before it answers, so no process starts after a shutdown was
// accepted. The servers keep running for the next daemon to adopt
// (detach), and no signal is sent; a stop of everything stops them once
// this daemon released daemon.lock (StopAll). A later call changes
// nothing. Shutdown waits for its end.
func (s *Supervisor) BeginShutdown() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.beginShutdownLocked(false)
}

// beginShutdownLocked asks the loop for the shutdown once. It posts
// without waiting for the host: s.shutdown closes once it is answered.
func (s *Supervisor) beginShutdownLocked(all bool) {
	if s.ending {
		return
	}
	s.ending = true
	h := s.h
	h.Fence()
	done := make(chan struct{})
	s.shutdown = done
	go func() {
		defer close(done)
		o, err := h.Ask(time.Now().Add(s.shutdownWait()), func(w loop.WaiterID) loop.Event {
			return loop.Shutdown{Waiter: w, All: all}
		})
		switch {
		case err != nil:
			log.Printf("shutdown: %v", err)
		case o.Kind != loop.OK:
			log.Printf("shutdown: %s", o.Err)
		}
	}()
}

// shutdownWait bounds the shutdown: the longest stop, the shutdown's
// margin and the final save.
func (s *Supervisor) shutdownWait() time.Duration { return s.stopWait() + 10*time.Second }

// Shutdown ends the shutdown BeginShutdown began, or begins a stop-all
// when none began, and records which servers the next daemon start
// restores: the servers the user wanted running when the shutdown was
// accepted, less those a Stop was accepted for since. Once the runs it
// stops have ended (or were given up on at the deadline) and the final
// state is written, it calls drained (the daemon refuses API commands
// there) and closes the loop. Stops accepted meanwhile answer once the
// final state is written.
func (s *Supervisor) Shutdown(drained func()) {
	s.mu.Lock()
	s.beginShutdownLocked(true)
	done := s.shutdown
	s.mu.Unlock()
	<-done
	if drained != nil {
		drained()
	}
	if err := s.h.Close(time.Now().Add(time.Duration(loop.CloseWait) + 5*time.Second)); err != nil {
		log.Printf("shutdown: %v", err)
	}
	s.mu.Lock()
	for id, w := range s.watches {
		w.stop()
		delete(s.watches, id)
	}
	s.mu.Unlock()
}

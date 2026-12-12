package supervisor

import (
	"fmt"
	"time"

	"github.com/padmk/portside/internal/logbuf"
	"github.com/padmk/portside/internal/supervisor/host"
	"github.com/padmk/portside/internal/supervisor/loop"
	"github.com/padmk/portside/internal/supervisor/shimclient"
)

// logFor is the log buffer of name, created when missing.
func (s *Supervisor) logFor(name string) *logbuf.LogBuffer {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.logBufLocked(name)
}

// logBufLocked is the log buffer of name, created with no file read when
// missing.
func (s *Supervisor) logBufLocked(name string) *logbuf.LogBuffer {
	lb := s.logBufs[name]
	if lb == nil {
		lb = logbuf.New(s.logDir, name, false)
		s.logBufs[name] = lb
	}
	return lb
}

// output is the host's display sink: a run's output goes to its server's
// log buffer.
func (s *Supervisor) output(run loop.RunID, server string, p []byte, history bool) {
	lb := s.logFor(server)
	if history {
		lb.AppendHistory(p)
		return
	}
	_, _ = lb.Write(p)
}

// Logs returns the server's log buffer.
func (s *Supervisor) Logs(name string) (*logbuf.LogBuffer, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.recs[name]
	if r == nil {
		return nil, false
	}
	return r.logs, true
}

// ClearLogs empties a server's scrollback and the own output of every run
// the host holds for its record, so a terminal opened later replays none
// of it. The error says the scrollback was cleared but a run's own output
// may not be.
func (s *Supervisor) ClearLogs(name string) error {
	s.mu.Lock()
	r := s.recs[name]
	v, _ := s.snap.View(name)
	s.mu.Unlock()
	if r == nil {
		return nil
	}
	r.logs.Clear()
	defer s.changes.Notify()
	if v.ID == "" {
		return nil
	}
	if _, err := host.Call(s.h, time.Now().Add(shimclient.IODeadline), func(h *host.Host) bool { h.ClearOutput(v.ID); return true }); err != nil {
		return fmt.Errorf("the log was cleared, but the running process's terminal output may not be: %w", err)
	}
	return nil
}

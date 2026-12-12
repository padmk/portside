package supervisor

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/padmk/portside/internal/config"
)

// A start until ready that its deadline ends gives up its wait only: the
// host forgets the waiter, and the start goes on with the server wanted.
func TestStartUntilReadyDeadlineLeavesTheStart(t *testing.T) {
	s := hookServer(t, "exec sleep 60", config.RestartNo, func(sv *config.Server) { sv.ReadyLog = `never printed` })
	err := s.Start("web", untilReady(time.Second))
	if _, ok := errors.AsType[*NotReadyError](err); !ok || !strings.HasPrefix(err.Error(), "web: not ready after 1s") {
		t.Fatalf("Start = %v, want a give-up at its deadline", err)
	}
	waitFor(t, "the waiter forgotten", func() bool {
		n, err := call(s.h, soon(), func(h *host) int { return len(h.waiters) })
		return err == nil && n == 0
	})
	if v := viewOf(s, "web"); !v.Wanted || v.PID == 0 || v.Status != Starting {
		t.Fatalf("after the give-up web = %+v, want its start going on", v)
	}
}

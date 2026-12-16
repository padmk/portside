package supervisor

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/supervisor/host"
)

// A start until ready that its deadline ends gives up its wait only: the
// host forgets the waiter, and the start goes on with the server wanted.
func TestStartUntilReadyDeadlineLeavesTheStart(t *testing.T) {
	t.Parallel()
	s := hookServer(t, "exec sleep 60", config.RestartNo, func(sv *config.Server) { sv.ReadyLog = `never printed` })
	err := s.Start("web", untilReady(time.Second))
	if _, ok := errors.AsType[*NotReadyError](err); !ok || !strings.HasPrefix(err.Error(), "web: not ready after 1s") {
		t.Fatalf("Start = %v, want a give-up at its deadline", err)
	}
	waitFor(t, "the waiter forgotten", func() bool {
		n, err := host.Call(s.h, soon(), (*host.Host).Waiters)
		return err == nil && n == 0
	})
	if v := viewOf(s, "web"); !v.Wanted || v.PID == 0 || v.Status != api.Starting {
		t.Fatalf("after the give-up web = %+v, want its start going on", v)
	}
}

package supervisor

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/supervisor/loop"
)

// A failed start of a server that ended carries the exit and the last
// lines of the server's output, the text a caller sees.
func TestFailedStartCarriesExitAndOutput(t *testing.T) {
	s := hookServer(t, `echo boom; exit 3`, config.RestartNo, nil)
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Log("start:", err)
	}
	waitFor(t, "the crash", func() bool { return viewOf(s, "web").Status == api.Crashed })
	err := s.startErr("web", loop.Outcome{Kind: loop.Failed, Err: "exited with code 3"})
	if err == nil || !strings.Contains(err.Error(), "exited with code 3") || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("the start's error %v, want the exit and the output", err)
	}
	if err := s.startErr("web", loop.Outcome{Kind: loop.Unresolved}); err != nil {
		t.Fatalf("an unresolved launch counts as started, got %v", err)
	}
}

// A plain Start or Restart that failed on the run it spawned (its outcome
// names that run, and the host has added that run's last lines) shows
// that run's output only: a retry of a failing server never mixes in the
// lines of the attempt before it, which the server's scrollback holds.
func TestFailedStartShowsOnlyItsOwnRun(t *testing.T) {
	s := hookServer(t, `n=$(cat count 2>/dev/null || echo 0); n=$((n+1)); echo $n > count; echo "attempt $n"; exit 3`, config.RestartNo, nil)
	for range 2 {
		_ = s.Start("web", StartOptions{})
		waitFor(t, "the crash", func() bool { return viewOf(s, "web").Status == api.Crashed })
	}
	waitFor(t, "both attempts in the scrollback", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return slices.Contains(s.recs["web"].logs.Tail(10, 240), "attempt 1")
	})
	// The answer of the second attempt as the host delivers it.
	own := loop.Outcome{Kind: loop.Failed, Err: "exited with code 3\nattempt 2", Run: "the second run"}
	err := s.startErr("web", own)
	if err == nil || !strings.Contains(err.Error(), "attempt 2") {
		t.Fatalf("the start's error %v, want its own run's output", err)
	}
	if lines := strings.Split(err.Error(), "\n"); slices.Contains(lines, "attempt 1") {
		t.Errorf("the start's error shows the earlier attempt's output: %q", err)
	}
}

// The very first run of a server in a new state directory: a Start or
// Restart that waits and fails on that run carries the run's own last
// lines, as later runs' answers do.
func TestFirstRunsFailureCarriesItsOutput(t *testing.T) {
	for _, restart := range []bool{false, true} {
		s := hookServer(t, `echo first-boom; exit 3`, config.RestartNo, nil)
		opts := StartOptions{UntilReady: true, Timeout: 10 * time.Second}
		var err error
		if restart {
			err = s.Restart("web", opts)
		} else {
			err = s.Start("web", opts)
		}
		if err == nil || !strings.Contains(err.Error(), "first-boom") {
			t.Fatalf("restart %v: the first run's failure answered %v, want its output", restart, err)
		}
	}
}

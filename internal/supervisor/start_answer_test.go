package supervisor

import (
	"strings"
	"testing"
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/logbuf"
	"github.com/padmk/portside/internal/supervisor/host"
	"github.com/padmk/portside/internal/supervisor/loop"
)

func TestBatchKeepsBufferedAnswerAtDeadline(t *testing.T) {
	t.Parallel()
	ch := make(chan host.Answer, 1)
	expired := time.Now().Add(-time.Second)
	for range 32 {
		ch <- host.Answer{Outcome: loop.Outcome{Kind: loop.OK}}
		if a, ok := awaitUntil(ch, expired, nil); !ok || a.Kind != loop.OK {
			t.Fatal("lost the ready target's buffered answer")
		}
	}
}

// Only an answer without its own run can use the record's scrollback.
// An answer naming a run already includes that run's output.
func TestFailedStartShowsOnlyItsOwnRun(t *testing.T) {
	t.Parallel()
	logs := logbuf.NewMemoryLog()
	logs.AppendHistory([]byte("attempt 1\r\n"))
	s := &Supervisor{recs: map[string]*rec{"web": {record: "web-id", logs: logs}}}
	const exit = "exited with code 3"
	const second = exit + "\nattempt 2"
	for _, tc := range []struct {
		record    loop.RecordID
		run       loop.RunID
		msg, want string
	}{
		{"web-id", "", exit, exit + "\nattempt 1"},
		{"web-id", "r2", second, second},
		{"replaced-id", "", exit, exit},
	} {
		snap := &host.Snapshot{Views: []loop.View{{Name: "web", ID: tc.record, Status: loop.Crashed}}}
		ans := host.Answer{Outcome: loop.Outcome{Kind: loop.Failed, Err: tc.msg, Run: tc.run}, Snap: snap}
		if err := s.startErr("web", ans); err == nil || err.Error() != tc.want {
			t.Errorf("record %q run %q: got %v, want %q", tc.record, tc.run, err, tc.want)
		}
	}
}

// The very first run of a server in a new state directory: a Start or
// Restart that waits and fails on that run carries the run's own last
// lines, as later runs' answers do.
func TestFirstRunsFailureCarriesItsOutput(t *testing.T) {
	t.Parallel()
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

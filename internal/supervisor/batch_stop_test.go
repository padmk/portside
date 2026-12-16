package supervisor

import (
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/supervisor/loop"
)

// A batch of Stops is decided from one snapshot before any of it is sent: a
// record a name was given after the decision is refused as replaced, and its
// run keeps running.
func TestBatchStopRefusesARecordReplacedAfterTheDecision(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{Shell: "sh", Port: 19000, Servers: []config.Server{{Name: "web", Cmd: "sleep 60", Dir: t.TempDir(), Enabled: true, Restart: "no", Stop: time.Second}}}
	s := testSupervisor(t, cfg, stateDir(t))
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, s, "web", api.Running)
	old := viewOf(s, "web").PID
	batch := s.DecideStops([]string{"web"})

	// The worker that stops web is late: meanwhile web is removed, added
	// again and started, so its name resolves to a new record.
	s.apply(&config.Config{Shell: "sh", Port: 19000})
	s.apply(cfg)
	startOnceNotBusy(t, s, "web")
	waitFor(t, "the replacement of web to run", func() bool {
		v := viewOf(s, "web")
		return v.Status == api.Running && v.PID != 0 && v.PID != old
	})

	err := s.DismissDecided("web", batch)
	if err == nil || err.Error() != loop.ErrServerReplaced {
		t.Fatalf("a Stop decided for the replaced record answered %v, want %q", err, loop.ErrServerReplaced)
	}
	if v := viewOf(s, "web"); v.PID == 0 || !v.Wanted {
		t.Fatalf("the replacement was stopped: %+v", v)
	}
}

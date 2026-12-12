package supervisor

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/supervisor/loop"
)

func TestBulkStartEarlyAcknowledgmentInEitherOrder(t *testing.T) {
	for _, names := range [][]string{{"slow", "app"}, {"app", "slow"}} {
		t.Run(names[0]+" first", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &Supervisor{recs: map[string]*rec{
					"app": {cfg: config.Server{DependsOn: []string{"task"}}},
				}}
				slow, app := make(chan loop.Outcome, 1), make(chan loop.Outcome, 1)
				ws := make([]admitted, len(names))
				ws[slices.Index(names, "slow")] = admitted{ch: slow}
				ws[slices.Index(names, "app")] = admitted{ch: app}
				result := make(chan []error, 1)
				go func() {
					errs := make([]error, len(names))
					s.collectStartResults(names, ws, errs, time.Now().Add(time.Second))
					result <- errs
				}()
				synctest.Wait() // the collector is waiting for slow
				app <- loop.Outcome{Kind: loop.Failed, Err: "prerequisite failed"}
				slow <- loop.Outcome{Kind: loop.OK}
				for i, err := range receiveWithin(t, result) {
					if err != nil {
						t.Errorf("%s: got %v, want acknowledgment", names[i], err)
					}
				}
			})
		})
	}
}

package supervisor

import (
	"testing"
	"time"

	"github.com/padmk/portside/internal/supervisor/loop"
	"github.com/padmk/portside/internal/supervisor/runview"
)

// A resource a result hands over is registered only when the loop accepts
// the result. A result for an effect the loop does not hold is not
// accepted, so its resource is released and nothing registers it.
func TestAnswerRegistersOnlyAcceptedResources(t *testing.T) {
	h := newHost(hostConfig{}, loop.Config{Servers: webDefs, Epoch: "e"}, nil, nil)
	defer func() { _ = h.close(soon()) }()
	var registered, released bool
	done := make(chan struct{})
	const unheld loop.EffectID = 1 << 40
	if !h.post(func() {
		h.answer(unheld, loop.RunResult{ID: unheld, Ev: runview.Dialed{}},
			func() { registered = true },
			func() { released = true })
		close(done)
	}) {
		t.Fatal("the host ended before the answer")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the host did not handle the answer")
	}
	if registered || !released {
		t.Fatalf("registered %v, released %v: a result the loop does not hold must be released, not registered", registered, released)
	}
}

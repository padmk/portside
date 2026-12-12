package host

import (
	"errors"
	"testing"
	"time"

	"github.com/padmk/portside/internal/supervisor/loop"
)

// A request the host reaches after its caller's deadline is not run.
func TestCallSkipsARequestPastItsDeadline(t *testing.T) {
	h := New(Config{}, loop.Config{Epoch: "e"}, nil, nil)
	defer func() { _ = h.Close(soon()) }()
	if !h.Post(func() { time.Sleep(300 * time.Millisecond) }) {
		t.Fatal("the host ended before the first request")
	}
	ran := false
	_, err := Call(h, time.Now().Add(50*time.Millisecond), func(*Host) bool {
		ran = true
		return true
	})
	if !errors.Is(err, ErrNoAnswer) {
		t.Fatalf("the caller got %v, want no answer", err)
	}
	// Requests run in order: once this one answers, the skipped one is done.
	if _, err := Call(h, soon(), func(*Host) bool { return true }); err != nil {
		t.Fatal(err)
	}
	if ran {
		t.Fatal("a request the host reached after its deadline ran")
	}
}

// A request the host reaches before its deadline runs, and one that
// finishes after the deadline still finishes: the caller only stops waiting.
func TestCallRunsARequestReachedBeforeItsDeadline(t *testing.T) {
	h := New(Config{}, loop.Config{Epoch: "e"}, nil, nil)
	defer func() { _ = h.Close(soon()) }()
	finished := false
	_, err := Call(h, time.Now().Add(100*time.Millisecond), func(*Host) bool {
		time.Sleep(200 * time.Millisecond)
		finished = true
		return true
	})
	if !errors.Is(err, ErrNoAnswer) {
		t.Fatalf("the caller got %v, want no answer", err)
	}
	if _, err := Call(h, soon(), func(*Host) bool { return true }); err != nil {
		t.Fatal(err)
	}
	if !finished {
		t.Fatal("a request the host reached before its deadline did not run")
	}
}

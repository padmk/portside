package shimclient

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/shim/seglog"
)

// TestReadyScrolledOut: when the segment of child.json's logStart is
// gone, the ready line cannot be proven and the scan says so.
func TestReadyScrolledOut(t *testing.T) {
	dir := t.TempDir()
	writeJSON(t, filepath.Join(dir, shim.ChildFile), shim.Child{LogStart: seglog.Pos{Gen: 1}})
	spec := shim.Spec{Server: "web", LogDir: t.TempDir()}
	f, err := WatchReady(dir, spec, func(string) bool { return true }, func() {})
	if !errors.Is(err, ErrScrolledOut) {
		f.Halt()
		t.Fatalf("watch: %v, want ErrScrolledOut", err)
	}
}

func TestSeedKeepsOutputUndatedUntilCursorRecovers(t *testing.T) {
	dir := t.TempDir()
	write := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(seglog.SegmentPath(dir, "web", 1), "older\n")
	target := filepath.Join(dir, "newest")
	if err := os.Symlink(target, seglog.SegmentPath(dir, "web", 2)); err != nil {
		t.Fatal(err)
	}
	var history, live strings.Builder
	f := Seed(shim.Spec{Server: "web", LogDir: dir}, t.TempDir(),
		func(p []byte) { history.Write(p) },
		func([]byte) {},
		func(p []byte) { live.Write(p) })
	t.Cleanup(f.Halt)
	f.readAll() // the older segment is readable, but the newest is not
	write(target, "recovered\n")
	f.readAll() // the follower reaches the first trustworthy end
	write(target, "recovered\nnew output\n")
	f.readAll()
	if got := history.String(); got != "older\nrecovered\n" {
		t.Errorf("history = %q, want older and recovered output", got)
	}
	if got := live.String(); got != "new output\n" {
		t.Errorf("live = %q, want only new output", got)
	}
}

// TestSeedOwnOutputFromLogStart: of the seeded history, the run's own
// part starts at child.json's logStart, also when that is in the segment
// before the newest; output of the run before it stays out.
func TestSeedOwnOutputFromLogStart(t *testing.T) {
	logs := t.TempDir()
	if err := os.WriteFile(seglog.SegmentPath(logs, "web", 1), []byte("earlier run\nmine 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(seglog.SegmentPath(logs, "web", 2), []byte("mine 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		start seglog.Pos
		own   string
	}{
		{seglog.Pos{Gen: 1, Off: int64(len("earlier run\n"))}, "mine 1\nmine 2\n"},
		{seglog.Pos{Gen: 2, Off: 0}, "mine 2\n"},
		{seglog.Pos{Gen: 3, Off: 0}, ""},
	} {
		dir := t.TempDir()
		writeJSON(t, filepath.Join(dir, shim.ChildFile), shim.Child{LogStart: c.start})
		var history, own strings.Builder
		f := Seed(shim.Spec{Server: "web", LogDir: logs}, dir,
			func(p []byte) { history.Write(p) }, func(p []byte) { own.Write(p) }, func([]byte) {})
		f.Halt()
		if history.String() != "earlier run\nmine 1\nmine 2\n" || own.String() != c.own {
			t.Errorf("logStart %+v: history %q, own %q, want own %q", c.start, history.String(), own.String(), c.own)
		}
	}
}

// matcherFor is a line matcher for the line "Worker ready" and a flag
// set once it matched.
func matcherFor() (*lineMatcher, *bool) {
	ready := new(bool)
	return &lineMatcher{match: func(line string) bool { return strings.TrimSuffix(line, "\r") == "Worker ready" }}, ready
}

func feed(m *lineMatcher, ready *bool, chunk string) {
	if m.feed([]byte(chunk)) {
		*ready = true
	}
}

func TestReadyLineInAFlood(t *testing.T) {
	m, ready := matcherFor()
	for i := range 20000 {
		feed(m, ready, fmt.Sprintf("\x1b[2mline %d\x1b[0m\r\n", i))
		if i == 12345 {
			feed(m, ready, "Worker re")
			feed(m, ready, "ady\r\n")
		}
	}
	if !*ready {
		t.Fatal("the ready line was missed")
	}
}

func TestReadyLineMustBeWhole(t *testing.T) {
	m, ready := matcherFor()
	feed(m, ready, "Worker ready")
	feed(m, ready, " not yet\r\n")
	if *ready {
		t.Fatal("a line that only began like the pattern matched")
	}
	feed(m, ready, "Worker ready\r\n")
	if !*ready {
		t.Fatal("the whole line did not match")
	}
}

// Text from both sides of lost output is never joined into one line.
func TestReadyLineNotAcrossALoss(t *testing.T) {
	m := &lineMatcher{match: func(line string) bool { return line == "Worker ready" || line == "after" }}
	for _, chunk := range []string{"Worker re", seglog.Gap, "ady\n"} {
		if m.feed([]byte(chunk)) {
			t.Fatalf("matched after %q", chunk)
		}
	}
	if !m.feed([]byte("after\n")) {
		t.Fatal("a whole line after the gap did not match")
	}
}

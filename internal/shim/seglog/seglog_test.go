package seglog

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// readAll reads r until it is caught up.
func readAll(t *testing.T, r *Reader) string {
	t.Helper()
	var out bytes.Buffer
	buf := make([]byte, 7) // small, so reads end inside segments
	for range 10000 {
		n, err := r.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			return out.String()
		}
		out.Write(buf[:n])
	}
	t.Fatal("reader never caught up")
	return ""
}

func chunk(i int) []byte { return []byte(strings.Repeat(string(rune('a'+i%26)), 10)) }

func TestRotationWithReaderBehind(t *testing.T) {
	dir := t.TempDir()
	w, err := Open(dir, "web", 30)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	var all bytes.Buffer
	write := func(i int) { w.Write(chunk(i)); all.Write(chunk(i)) }

	for i := range 3 { // fills generation 1
		write(i)
	}
	behind := NewReader(dir, "web", Pos{Gen: 1})
	if got := readAll(t, behind); got != all.String() {
		t.Fatalf("reader read %q, want %q", got, all.String())
	}
	afterOne := NewReader(dir, "web", Pos{Gen: 1})
	for i := 3; i < 6; i++ { // generation 2: exactly one rotation
		write(i)
	}
	if w.Pos().Gen != 2 {
		t.Fatalf("writer at %+v, want generation 2", w.Pos())
	}
	if got := readAll(t, afterOne); got != all.String() {
		t.Fatalf("reader started after one rotation read %q, want %q", got, all.String())
	}
	// The reader holds generation 1 open; generation 3 removes its file.
	for i := 6; i < 7; i++ {
		write(i)
	}
	if _, err := os.Stat(SegmentPath(dir, "web", 1)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("generation 1 is still there after the second rotation: %v", err)
	}
	if got, want := readAll(t, behind), all.String()[30:]; got != want {
		t.Fatalf("reader a generation behind read %q, want %q", got, want)
	}
	if behind.Pos() != w.Pos() {
		t.Fatalf("reader at %+v, writer at %+v", behind.Pos(), w.Pos())
	}
	if target, err := os.Readlink(filepath.Join(dir, "web.log")); err != nil || target != "web.3.log" {
		t.Fatalf("web.log points at %q (%v), want web.3.log", target, err)
	}

	// A reader two generations behind finds a gap, then the oldest segment.
	stale := NewReader(dir, "web", Pos{Gen: 1})
	if got, want := readAll(t, stale), Gap+all.String()[30:]; got != want {
		t.Fatalf("stale reader read %q, want %q", got, want)
	}
}

func TestOpenContinuesHighestGeneration(t *testing.T) {
	dir := t.TempDir()
	for g, text := range map[int64]string{1: "old", 2: "previous", 3: "newest"} {
		if err := os.WriteFile(SegmentPath(dir, "web", g), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	w, err := Open(dir, "web", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	if w.Pos() != (Pos{Gen: 3, Off: 6}) {
		t.Fatalf("writer at %+v, want generation 3 offset 6", w.Pos())
	}
	if _, err := os.Stat(SegmentPath(dir, "web", 1)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the generation before the previous one was kept")
	}
	if _, err := os.Stat(SegmentPath(dir, "web", 2)); err != nil {
		t.Fatal("the previous generation was removed")
	}
}

// scripted is a segment file whose writes follow a script: each entry is
// how many bytes the write takes, -1 for all, and whether it then fails.
type scripted struct {
	bytes.Buffer
	script []step
}

type step struct {
	n    int
	fail bool
}

func (s *scripted) Write(p []byte) (int, error) {
	st := step{n: -1}
	if len(s.script) > 0 {
		st, s.script = s.script[0], s.script[1:]
	}
	n := len(p)
	if st.n >= 0 {
		n = min(st.n, len(p))
	}
	s.Buffer.Write(p[:n])
	if st.fail {
		return n, io.ErrShortWrite
	}
	return n, nil
}

func (s *scripted) Close() error { return nil }

func TestShortAndFailedWrites(t *testing.T) {
	dir := t.TempDir()
	f := &scripted{script: []step{{n: -1}, {n: 3, fail: true}, {n: 0, fail: true}}}
	w, err := open(dir, "web", 1<<20, func(string, int) (segFile, error) { return f, nil })
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte("hello\n"))
	w.Write([]byte("partial")) // short: "par" is written, 4 bytes lost
	w.Write([]byte("gone"))    // fails: 4 bytes lost
	if w.Lost() != 8 {
		t.Fatalf("lost %d bytes, want 8", w.Lost())
	}
	w.Write([]byte("back\n"))
	want := "hello\nparback\n"
	if f.String() != want {
		t.Fatalf("segment holds %q, want %q", f.String(), want)
	}
	if w.Pos().Off != int64(len(want)) {
		t.Fatalf("position %d, want %d: the written prefix of a short write counts", w.Pos().Off, len(want))
	}
}

func TestSeedTail(t *testing.T) {
	dir := t.TempDir()
	if data, pos, err := SeedTail(dir, "web", 100); err != nil || data != nil || pos != (Pos{Gen: 1}) {
		t.Fatalf("no output: %q at %+v, err %v", data, pos, err)
	}
	w, err := Open(dir, "web", 30)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	var all bytes.Buffer
	for i := range 8 { // generations 1 to 3; the writer removed 1
		line := []byte(strings.Repeat(string(rune('a'+i)), 9) + "\n")
		w.Write(line)
		all.Write(line)
	}
	kept := all.String()[30:] // generations 2 and 3

	data, pos, err := SeedTail(dir, "web", 1000)
	if err != nil || string(data) != kept || pos != w.Pos() {
		t.Fatalf("whole tail: %q at %+v, err %v; want %q at %+v", data, pos, err, kept, w.Pos())
	}
	// 25 bytes reach into generation 2 and cut a line there: the tail
	// starts at the next whole line.
	data, _, err = SeedTail(dir, "web", 25)
	if want := kept[len(kept)-20:]; err != nil || string(data) != want {
		t.Fatalf("short tail: %q, err %v; want %q", data, err, want)
	}

	// A reader from the returned position gets exactly what follows.
	r := NewReader(dir, "web", pos)
	w.Write([]byte("after\n"))
	if got := readAll(t, r); got != "after\n" {
		t.Fatalf("reader from the seed read %q, want only the new output", got)
	}
}

func TestRemoveAll(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"web", "web.api", "webx"} {
		w, err := Open(dir, name, 10)
		if err != nil {
			t.Fatal(err)
		}
		for range 3 {
			w.Write([]byte("0123456789"))
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := RemoveAll(dir, "web"); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	want := "web.api.2.log,web.api.3.log,web.api.log,webx.2.log,webx.3.log,webx.log"
	if strings.Join(left, ",") != want {
		t.Fatalf("left %v, want %s", left, want)
	}
	if err := RemoveAll(dir, "web"); err != nil {
		t.Fatalf("removing again: %v", err)
	}
}

package shimclient

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/shim/seglog"
)

// SeedBytes is how much of a server's earlier output the display gets
// when the daemon finds its run at the inventory (design section 7).
const SeedBytes = 256 << 10

// readyLine bounds the unfinished line the ready scan keeps while it
// waits for a newline.
const readyLine = 64 << 10

// ErrScrolledOut is the answer of WatchReady when the segment holding the
// run's first output is gone: the ready line cannot be proven.
var ErrScrolledOut = errors.New("its ready line may have scrolled out while the daemon was not running")

// Follower reads a server's output from a position on, whenever it is
// poked (a status push carries a new output cursor), and hands each chunk
// to its sink until the sink returns true or it is halted. The display
// tail and the ready scan are two followers with readers of their own.
type Follower struct {
	mu   sync.Mutex // one read at a time; the final read holds it too
	r    *seglog.Reader
	sink func([]byte) bool
	done bool
	// history receives reads until a fallback reader reaches a known cursor.
	history func([]byte)

	kick chan struct{}
	stop chan struct{}
	once sync.Once
}

func newFollower(dir, name string, from seglog.Pos, history func([]byte), sink func([]byte) bool) *Follower {
	f := &Follower{
		r:       seglog.NewReader(dir, name, from),
		sink:    sink,
		history: history,
		kick:    make(chan struct{}, 1),
		stop:    make(chan struct{}),
	}
	go f.loop()
	return f
}

// Seed hands history the last SeedBytes of spec's server's output, and
// own the part of it that the run in dir wrote: from child.json's
// logStart on, none when the child has not started or its file cannot be
// read. It returns a follower that starts reading from there on the
// first Poke.
func Seed(spec shim.Spec, dir string, history, own, sink func([]byte)) *Follower {
	data, pos, err := seglog.SeedTail(spec.LogDir, spec.Server, SeedBytes)
	if err != nil {
		return followFromEnd(spec, history, sink)
	}
	if len(data) > 0 {
		history(data)
	}
	var child shim.Child
	if readJSON(filepath.Join(dir, shim.ChildFile), &child) == nil {
		if n := ownBytes(spec, child.LogStart, pos, len(data)); n > 0 {
			own(data[len(data)-n:])
		}
	}
	return follow(spec, pos, nil, sink)
}

// ownBytes is how many bytes at the end of a tail of n bytes that ends at
// end were written from start on. The tail spans at most the segment of
// end and the one before it, which is final, so its size is its end.
func ownBytes(spec shim.Spec, start, end seglog.Pos, n int) int {
	var own int64
	switch {
	case start.Gen > end.Gen:
		return 0
	case start.Gen == end.Gen:
		own = end.Off - start.Off
	case start.Gen == end.Gen-1:
		st, err := os.Stat(seglog.SegmentPath(spec.LogDir, spec.Server, start.Gen))
		if err != nil {
			// Gone or unreadable: the run started before what is left.
			return n
		}
		own = end.Off + st.Size() - start.Off
	default:
		return n
	}
	return int(max(min(own, int64(n)), 0))
}

// Display follows spec's server's output from its current end: the
// display of a run this daemon stages.
func Display(spec shim.Spec, history, sink func([]byte)) *Follower {
	f := followFromEnd(spec, history, sink)
	f.Poke()
	return f
}

// followFromEnd starts at a known cursor if available. If even the end
// is unreadable, replay from generation 1 as history until caught up.
func followFromEnd(spec shim.Spec, history, sink func([]byte)) *Follower {
	_, pos, err := seglog.SeedTail(spec.LogDir, spec.Server, 0)
	if err != nil {
		return follow(spec, seglog.Pos{Gen: 1}, history, sink)
	}
	return follow(spec, pos, nil, sink)
}

func follow(spec shim.Spec, from seglog.Pos, history, sink func([]byte)) *Follower {
	return newFollower(spec.LogDir, spec.Server, from, history, func(p []byte) bool {
		sink(p)
		return false
	})
}

// WatchReady scans the output of the run in dir (of spec) for its
// ready_log line from child.json's logStart, across segments, and calls
// matched once, on the follower's goroutine, for the first line match
// accepts. ErrScrolledOut means the segment of logStart is gone.
func WatchReady(dir string, spec shim.Spec, match func(line string) bool, matched func()) (*Follower, error) {
	var child shim.Child
	if err := readJSON(filepath.Join(dir, shim.ChildFile), &child); err != nil {
		return nil, err
	}
	if segmentGone(spec.LogDir, spec.Server, child.LogStart) {
		return nil, ErrScrolledOut
	}
	m := &lineMatcher{match: match}
	f := newFollower(spec.LogDir, spec.Server, child.LogStart, nil, func(p []byte) bool {
		if !m.feed(p) {
			return false
		}
		matched()
		return true
	})
	f.Poke()
	return f, nil
}

// Poke asks for a read; one pending request covers any number. A nil
// follower ignores it.
func (f *Follower) Poke() {
	if f == nil {
		return
	}
	select {
	case f.kick <- struct{}{}:
	default:
	}
}

func (f *Follower) loop() {
	for {
		select {
		case <-f.stop:
			return
		case <-f.kick:
			f.readAll()
		}
	}
}

// readAll reads until the reader is caught up, the sink is satisfied or a
// read fails; a failed read is retried at the next kick.
func (f *Follower) readAll() {
	f.mu.Lock()
	defer f.mu.Unlock()
	buf := make([]byte, 32<<10)
	for !f.done {
		n, err := f.r.Read(buf)
		if n > 0 {
			if f.history != nil {
				f.history(buf[:n])
			} else {
				f.done = f.sink(buf[:n])
			}
		}
		if n == 0 || err != nil {
			if err == nil && f.history != nil && f.r.AtEnd() {
				f.history = nil
			}
			return
		}
	}
}

// Halt stops the follower; a read under way finishes first. A nil
// follower ignores it.
func (f *Follower) Halt() {
	if f != nil {
		f.once.Do(func() { close(f.stop) })
	}
}

// Finish stops the follower and reads what is left: settlement's final
// read (T1), once the shim is gone and its output is final. A nil
// follower ignores it.
func (f *Follower) Finish() {
	if f != nil {
		f.Halt()
		f.readAll()
	}
}

// segmentGone reports whether the segment that holds pos was removed; a
// segment that cannot be checked counts as present, and its read reports
// the gap.
func segmentGone(dir, name string, pos seglog.Pos) bool {
	_, err := os.Stat(seglog.SegmentPath(dir, name, pos.Gen))
	return errors.Is(err, fs.ErrNotExist)
}

// lineMatcher finds the first whole line of output (ended by a newline)
// that match accepts. A gap the reader reports drops the unfinished line,
// so text from both sides of lost output is never joined.
type lineMatcher struct {
	match func(line string) bool
	line  []byte
}

func (m *lineMatcher) feed(chunk []byte) bool {
	if string(chunk) == seglog.Gap {
		m.line = m.line[:0]
		return false
	}
	m.line = append(m.line, chunk...)
	for {
		i := bytes.IndexByte(m.line, '\n')
		if i < 0 {
			break
		}
		line := m.line[:i]
		m.line = m.line[i+1:]
		if m.match(string(line)) {
			return true
		}
	}
	if len(m.line) > readyLine {
		m.line = m.line[len(m.line)-readyLine:]
	}
	return false
}

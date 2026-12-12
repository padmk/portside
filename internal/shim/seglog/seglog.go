// Package seglog keeps a server's output in generation-named segments
// (design section 7): <name>.<gen>.log, never renamed, with <name>.log a
// symlink to the newest. A position is (gen, off). The shim's drain is the
// only writer while a run lives; a Reader follows the segments by name and
// SeedTail gives the display its starting history.
package seglog

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Pos is a position in a server's output, totally ordered by Gen, then Off.
type Pos struct {
	Gen int64 `json:"gen"`
	Off int64 `json:"off"`
}

// Gap is the line a Reader returns where a segment it needed is gone.
const Gap = "[output skipped]\n"

const fileMode = 0o600

// SegmentPath is the path of generation gen of name's output.
func SegmentPath(dir, name string, gen int64) string {
	return filepath.Join(dir, name+"."+strconv.FormatInt(gen, 10)+".log")
}

// generations lists the generations of name present in dir, unsorted.
func generations(dir, name string) ([]int64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var gens []int64
	for _, e := range entries {
		mid, ok := strings.CutPrefix(e.Name(), name+".")
		if !ok {
			continue
		}
		if mid, ok = strings.CutSuffix(mid, ".log"); !ok {
			continue
		}
		if g, err := strconv.ParseInt(mid, 10, 64); err == nil && g > 0 && strconv.FormatInt(g, 10) == mid {
			gens = append(gens, g)
		}
	}
	return gens, nil
}

// segFile is the part of *os.File a Writer uses.
type segFile interface {
	io.Writer
	Close() error
}

// Writer appends to the newest segment and starts the next one at the
// limit. Its writes never fail: lost bytes are counted.
type Writer struct {
	dir, name string
	limit     int64
	f         segFile
	pos       Pos
	lost      int64 // bytes lost in all
	open      func(path string, flag int) (segFile, error)
}

func openFile(path string, flag int) (segFile, error) {
	return os.OpenFile(path, flag|os.O_WRONLY|os.O_APPEND, fileMode)
}

// Open continues the highest generation of name in dir, or starts
// generation 1. It removes generations older than the one before it, left
// by a writer that died between starting a segment and removing the oldest.
func Open(dir, name string, limit int64) (*Writer, error) {
	return open(dir, name, limit, openFile)
}

func open(dir, name string, limit int64, opener func(string, int) (segFile, error)) (*Writer, error) {
	gens, err := generations(dir, name)
	if err != nil {
		return nil, err
	}
	w := &Writer{dir: dir, name: name, limit: limit, open: opener, pos: Pos{Gen: 1}}
	for _, g := range gens {
		w.pos.Gen = max(w.pos.Gen, g)
	}
	path := SegmentPath(dir, name, w.pos.Gen)
	if w.f, err = opener(path, os.O_CREATE); err != nil {
		return nil, err
	}
	if st, err := os.Stat(path); err == nil {
		w.pos.Off = st.Size()
	}
	for _, g := range gens {
		if g < w.pos.Gen-1 {
			_ = os.Remove(SegmentPath(dir, name, g)) // a leftover; the next writer retries
		}
	}
	w.link()
	return w, nil
}

// link points <name>.log at the current segment by a rename, so the path
// always names a segment.
func (w *Writer) link() {
	tmp := filepath.Join(w.dir, "."+w.name+".log.tmp")
	_ = os.Remove(tmp) // a leftover of an earlier try
	if os.Symlink(filepath.Base(SegmentPath(w.dir, w.name, w.pos.Gen)), tmp) == nil {
		_ = os.Rename(tmp, filepath.Join(w.dir, w.name+".log")) // only for people who tail the path
	}
}

// Pos is the position after the last byte written.
func (w *Writer) Pos() Pos { return w.pos }

// Lost is the number of bytes that could not be written.
func (w *Writer) Lost() int64 { return w.lost }

// Write appends p, starting the next segment first when the current one
// has reached the limit. The written prefix of a short write counts as
// written and the rest as lost.
func (w *Writer) Write(p []byte) {
	if w.pos.Off >= w.limit {
		w.rotate()
	}
	n, err := w.f.Write(p)
	w.pos.Off += int64(n)
	if err != nil {
		w.lost += int64(len(p) - n)
	}
}

// rotate starts the next generation, points the symlink at it and removes
// the one before the current. When the next segment cannot be created the
// current one stays and the next write tries again.
func (w *Writer) rotate() {
	next := w.pos.Gen + 1
	f, err := w.open(SegmentPath(w.dir, w.name, next), os.O_CREATE|os.O_EXCL)
	if err != nil {
		return
	}
	_ = w.f.Close() // a segment done with
	w.f, w.pos = f, Pos{Gen: next}
	w.link()
	if next > 2 {
		_ = os.Remove(SegmentPath(w.dir, w.name, next-2)) // a leftover; the next writer retries
	}
}

// Close closes the current segment.
func (w *Writer) Close() error { return w.f.Close() }

// Reader reads a server's output from a position on, across segments. It
// moves to the next generation only once that segment exists, so the one
// it reads is final.
type Reader struct {
	dir, name string
	pos       Pos
	f         *os.File
	pending   string
}

// NewReader reads name's output in dir from pos.
func NewReader(dir, name string, pos Pos) *Reader {
	return &Reader{dir: dir, name: name, pos: pos}
}

// Pos is the position after the last byte read.
func (r *Reader) Pos() Pos { return r.pos }

// AtEnd reports whether the reader is at the newest segment's readable
// end, as observed now. A read that stopped before an unreadable segment
// may have returned no bytes without reaching this position.
func (r *Reader) AtEnd() bool {
	_, end, err := SeedTail(r.dir, r.name, 0)
	return err == nil && r.pos == end
}

// Read reads what is there; 0 bytes and a nil error mean it is caught up.
// A segment that is gone yields Gap once, and reading continues at the
// oldest segment present.
func (r *Reader) Read(p []byte) (int, error) {
	for {
		if r.pending != "" {
			n := copy(p, r.pending)
			r.pending = r.pending[n:]
			return n, nil
		}
		if r.f == nil {
			if ok, err := r.openCurrent(); !ok || err != nil {
				return 0, err
			}
			continue
		}
		n, err := r.f.Read(p)
		r.pos.Off += int64(n)
		if n > 0 {
			return n, nil
		}
		if !errors.Is(err, io.EOF) {
			return 0, err
		}
		if _, err := os.Stat(SegmentPath(r.dir, r.name, r.pos.Gen+1)); err != nil {
			return 0, nil //nolint:nilerr // no next segment yet: caught up
		}
		// The next segment exists, so this one is final: read its rest.
		if n, err = r.f.Read(p); n > 0 {
			r.pos.Off += int64(n)
			return n, nil
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		_ = r.f.Close() // read to its end
		r.f, r.pos = nil, Pos{Gen: r.pos.Gen + 1}
	}
}

// openCurrent opens the segment of r.pos at its offset. It reports false
// when there is nothing to read yet; a missing segment with newer ones
// present becomes a gap.
func (r *Reader) openCurrent() (bool, error) {
	f, err := os.Open(SegmentPath(r.dir, r.name, r.pos.Gen))
	if err == nil {
		if _, err = f.Seek(r.pos.Off, io.SeekStart); err != nil {
			_ = f.Close()
			return false, err
		}
		r.f = f
		return true, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	gens, err := generations(r.dir, r.name)
	if err != nil {
		return false, err
	}
	oldest := int64(0)
	for _, g := range gens {
		if g > r.pos.Gen && (oldest == 0 || g < oldest) {
			oldest = g
		}
	}
	if oldest == 0 {
		return false, nil
	}
	r.pending, r.pos = Gap, Pos{Gen: oldest}
	return true, nil
}

// SeedTail returns the last maxBytes of name's output in dir, from the
// newest segment and the one before it, and the position after them, from
// which a Reader continues. A tail that does not reach back to the oldest
// byte kept starts after its first newline, so it holds whole lines. With
// no segment it returns nothing and the start of generation 1.
func SeedTail(dir, name string, maxBytes int) ([]byte, Pos, error) {
	gens, err := generations(dir, name)
	if err != nil || len(gens) == 0 {
		return nil, Pos{Gen: 1}, err
	}
	newest := slices.Max(gens)
	data, end, err := readTail(SegmentPath(dir, name, newest), int64(maxBytes))
	if err != nil {
		return nil, Pos{}, err
	}
	pos := Pos{Gen: newest, Off: end}
	cut := end > int64(len(data))
	if rest := int64(maxBytes - len(data)); !cut && rest > 0 && slices.Contains(gens, newest-1) {
		// The newer segment exists, so this one is final: read to its end.
		older, olderEnd, err := readTail(SegmentPath(dir, name, newest-1), rest)
		switch {
		case errors.Is(err, os.ErrNotExist): // removed by a writer starting the next segment
		case err != nil:
			return nil, Pos{}, err
		default:
			data, cut = append(older, data...), olderEnd > int64(len(older))
		}
	}
	if cut {
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			data = data[i+1:]
		}
	}
	return data, pos, nil
}

// readTail reads at most n bytes of path ending at its size at the time it
// is opened, and returns them and that size.
func readTail(path string, n int64) ([]byte, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	if !st.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("segment %s is not a regular file", path)
	}
	size := st.Size()
	start := max(size-n, 0)
	data := make([]byte, size-start)
	if _, err := f.ReadAt(data, start); err != nil {
		return nil, 0, err
	}
	return data, size, nil
}

// RemoveAll removes every segment of name in dir and the <name>.log link.
// The caller makes sure no writer of name runs.
func RemoveAll(dir, name string) error {
	gens, err := generations(dir, name)
	if err != nil {
		return err
	}
	var errs []error
	for _, g := range gens {
		errs = append(errs, removeIfPresent(SegmentPath(dir, name, g)))
	}
	errs = append(errs,
		removeIfPresent(filepath.Join(dir, name+".log")),
		removeIfPresent(filepath.Join(dir, "."+name+".log.tmp")))
	return errors.Join(errs...)
}

func removeIfPresent(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

package ui

import (
	"fmt"
	"strings"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"

	"github.com/padmk/portside/internal/viewfmt"
)

const (
	// listMargin is how many rows stay visible above and below a list's
	// cursor.
	listMargin = 2
	// WheelRows is how far one wheel step scrolls.
	WheelRows = 3
	// doubleClick is the longest gap between the clicks of a double click.
	doubleClick = 400 * time.Millisecond
)

// List is the scrolling of a list pane in the left column (servers,
// containers, ports): the first row on screen, the rows on screen in the
// last frame and the last click. Rows are indexes; the pane keeps its
// rows and its cursor.
type List struct {
	Offset int // first row on screen
	Height int // rows on screen in the last frame

	lastClick time.Time
	lastRow   int
}

// NewList is a list before its first frame.
func NewList() List { return List{Height: 10, lastRow: -1} }

// Step is the row a cursor key moves the cursor to from row cur of n;
// false for other actions. The pane clamps it.
func (l *List) Step(id string, cur, n int) (int, bool) {
	switch id {
	case "down":
		return cur + 1, true
	case "up":
		return cur - 1, true
	case "next-page":
		return cur + max(1, l.Height-listMargin), true
	case "prev-page":
		return cur - max(1, l.Height-listMargin), true
	case "top":
		return 0, true
	case "bottom":
		return n - 1, true
	}
	return 0, false
}

// At is the row of n under pane row y (the top border is row 0); false
// outside the rows.
func (l *List) At(y, n int) (int, bool) {
	i := l.Offset + y - 1
	return i, y >= 1 && y <= l.Height && i < n
}

// Click records a left click on row i at now and reports whether it ends
// a double click, which the next click does not continue.
func (l *List) Click(now time.Time, i int) bool {
	double := i == l.lastRow && now.Sub(l.lastClick) <= doubleClick
	l.lastClick, l.lastRow = now, i
	if double {
		l.lastRow = -1
	}
	return double
}

// ForgetClick keeps the last click from starting a double click (a click
// that folded a group).
func (l *List) ForgetClick() { l.lastRow = -1 }

// Scroll moves the rows on screen by delta (the wheel) and returns the row
// the cursor, on row cur of n, moves to so it stays the margin from the
// edges; false when it can stay.
func (l *List) Scroll(delta, cur, n int) (int, bool) {
	l.Offset = max(0, min(l.Offset+delta, n-l.Height))
	m := l.margin()
	lo, hi := l.Offset+m, l.Offset+l.Height-1-m
	if l.Offset == 0 {
		lo = 0
	}
	if l.Offset+l.Height >= n {
		hi = n - 1
	}
	switch {
	case cur < lo:
		return lo, true
	case cur > hi:
		return hi, true
	}
	return cur, false
}

// Follow scrolls so that the cursor, on row cur of n, stays the margin
// from the edges.
func (l *List) Follow(cur, n int) {
	m := l.margin()
	if cur < l.Offset+m {
		l.Offset = cur - m
	}
	if cur > l.Offset+l.Height-1-m {
		l.Offset = cur - l.Height + 1 + m
	}
	l.Offset = max(0, min(l.Offset, n-l.Height))
}

// margin is how many rows stay visible above and below the cursor: the
// list's margin, less in a list too short for it.
func (l *List) margin() int { return min(listMargin, max(0, (l.Height-1)/2)) }

// Position is the cursor's place for the bottom border, "4/25", while the
// n rows do not fit; "" else.
func (l *List) Position(cur, n int) string {
	if n <= l.Height {
		return ""
	}
	return fmt.Sprintf("%d/%d", cur+1, n)
}

// EditQuery applies a key typed into a list's filter to q: backspace,
// ctrl+u (clear), ctrl+w (the last word) and text, made terminal-safe;
// false for a key that types nothing.
func EditQuery(q string, k tea.KeyPressMsg) (string, bool) {
	switch k.String() {
	case "backspace":
		if r := []rune(q); len(r) > 0 {
			return string(r[:len(r)-1]), true
		}
		return q, true
	case "ctrl+u":
		return "", true
	case "ctrl+w":
		t := strings.TrimRightFunc(q, unicode.IsSpace)
		return t[:strings.LastIndexFunc(t, unicode.IsSpace)+1], true
	}
	if k.Text == "" {
		return q, false
	}
	return q + viewfmt.PlainText(k.Text), true
}

package detail

import (
	"fmt"

	"github.com/padmk/portside/internal/tui/ui"
)

// Facts is a tab of labeled values (Details, Env): the field under
// the cursor, the first row shown and whether the next frame scrolls to
// the cursor (after the cursor moved; after a scroll the cursor follows
// the rows instead); from the last frame, the fields, the field each row
// shows and the height, for keys, clicks and copying.
type Facts struct {
	scroll, cursor int
	reveal         bool
	rows           int
	fields         []Fact
	owners         []int
}

// Click puts the cursor on the field shown on content row y.
func (l *Facts) Click(y int) {
	i := l.scroll + y
	if y < 0 || i >= len(l.owners) || l.owners[i] < 0 || l.fields[l.owners[i]].Note {
		return
	}
	l.cursor = l.owners[i]
}

// ScrollBy scrolls by delta rows and lets the cursor follow the page.
func (l *Facts) ScrollBy(delta int) {
	l.scroll = max(0, min(l.scroll+delta, len(l.owners)-l.rows))
	l.reveal = false
}

// move moves the cursor delta fields, skipping notes, and scrolls to it
// in the next frame.
func (l *Facts) move(delta int) {
	i := l.cursor
	step := 1
	if delta < 0 {
		step, delta = -1, -delta
	}
	for ; delta > 0; delta-- {
		next := i + step
		for next >= 0 && next < len(l.fields) && l.fields[next].Note {
			next += step
		}
		if next < 0 || next >= len(l.fields) {
			break
		}
		i = next
	}
	l.cursor = i
	l.reveal = true
}

// Do runs the cursor and scroll keys; false for other actions. page is a
// full frame's rows, as the log tabs page.
func (l *Facts) Do(id string) bool {
	page := max(1, l.rows)
	switch id {
	case "down":
		l.move(1)
	case "up":
		l.move(-1)
	case "next-page":
		l.move(page)
	case "prev-page":
		l.move(-page)
	case "top":
		l.move(-len(l.fields))
	case "bottom":
		l.move(len(l.fields))
	case "scroll-down":
		l.ScrollBy(ui.WheelRows)
	case "scroll-up":
		l.ScrollBy(-ui.WheelRows)
	case "half-down":
		l.ScrollBy(max(1, page/2))
	case "half-up":
		l.ScrollBy(-max(1, page/2))
	case "page-down":
		l.ScrollBy(page)
	case "page-up":
		l.ScrollBy(-page)
	default:
		return false
	}
	return true
}

// Current is the field under the cursor.
func (l *Facts) Current() (Fact, bool) {
	if l.cursor < 0 || l.cursor >= len(l.fields) || l.fields[l.cursor].Note {
		return Fact{}, false
	}
	return l.fields[l.cursor], true
}

// view lays fields out in cw x ch, keeps the cursor on a field and in
// view, and returns the rows from the scroll position on with the
// position for the bottom border when they overflow. The cursor is drawn
// only while the pane is focused.
func (l *Facts) view(env *ui.Env, fields []Fact, lay layout, cw, ch int, focused bool) ([]string, string) {
	l.fields, l.rows = fields, ch
	var selectable []int
	for i, f := range fields {
		if !f.Note {
			selectable = append(selectable, i)
		}
	}
	cur := -1
	if len(selectable) > 0 {
		cur = max(selectable[0], min(l.cursor, selectable[len(selectable)-1]))
		for fields[cur].Note {
			cur++
		}
	}
	lines, labelW := lay.lines(env, fields, cw)
	l.owners = make([]int, len(lines))
	first, last := -1, -1
	for i, ln := range lines {
		l.owners[i] = ln.field
		if ln.field == cur {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	scroll := max(0, min(l.scroll, len(lines)-ch))
	if cur >= 0 {
		if l.reveal {
			if first < scroll {
				scroll = first
			} else if last >= scroll+ch {
				scroll = max(0, min(first, last-ch+1))
			}
		} else if last < scroll || first >= scroll+ch {
			// A scroll moved the field out of view: the cursor follows.
			for i := scroll; i < min(len(lines), scroll+ch); i++ {
				if o := lines[i].field; o >= 0 && !fields[o].Note {
					cur = o
					break
				}
			}
		}
	}
	l.scroll, l.reveal = scroll, false
	if cur >= 0 {
		l.cursor = cur
	}
	sel := -1
	if focused {
		sel = cur
	}
	out := make([]string, 0, ch)
	for i := scroll; i < len(lines) && len(out) < ch; i++ {
		out = append(out, lay.draw(env, lines[i], fields, sel, labelW, cw))
	}
	status := ""
	if len(lines) > ch && cur >= 0 {
		pos := 0
		for i, f := range selectable {
			if f == cur {
				pos = i + 1
			}
		}
		status = fmt.Sprintf("%d/%d", pos, len(selectable))
	}
	return out, status
}

// View renders the Details tab and returns the position for its bottom border.
func (l *Facts) View(env *ui.Env, fields []Fact, w, h int, focused bool) ([]string, string) {
	return l.view(env, fields, detailsLayout, w, h, focused)
}

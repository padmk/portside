package config

import (
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// entry is a table header or a complete key = value assignment, which may
// span lines [start, end); path is the full key path.
type entry struct {
	start, end int
	path       []string
	table      bool
}

// scanEntries uses the TOML parser to find complete values, including
// arrays, multiline strings, quoted keys and dotted keys.
func scanEntries(lines []string) []entry {
	var out []entry
	var table []string
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		for end := i + 1; end <= len(lines); end++ {
			var v map[string]any
			meta, err := toml.Decode(strings.Join(lines[i:end], "\n"), &v)
			if err != nil {
				continue
			}
			keys := meta.Keys()
			if len(keys) == 0 {
				break
			}
			if strings.HasPrefix(line, "[") {
				table = append([]string{}, keys[0]...)
				out = append(out, entry{i, end, table, true})
			} else {
				out = append(out, entry{i, end, slices.Concat(table, keys[0]), false})
			}
			i = end - 1
			break
		}
	}
	return out
}

// nextTable returns the line of the first table header at or after line
// from, or the number of lines when there is none.
func (d *doc) nextTable(from int) int {
	for _, e := range d.entries {
		if e.table && e.start >= from {
			return e.start
		}
	}
	return len(d.lines)
}

// hasPrefix reports whether path starts with prefix.
func hasPrefix(path, prefix []string) bool {
	return len(path) >= len(prefix) && slices.Equal(path[:len(prefix)], prefix)
}

// hasEntries reports whether the table at path (such as a server's env) is
// written as separate entries, dotted keys or a [table], rather than as one
// inline table.
func hasEntries(lines []string, table []string) bool {
	for _, e := range newDoc(lines).entries {
		if hasPrefix(e.path, table) && (e.table && len(e.path) == len(table) || !e.table && len(e.path) == len(table)+1) {
			return true
		}
	}
	return false
}

// samePath reports whether an assignment's key path is the edited one.
// Top-level keys and a server's own keys match in any case, as the decoder
// reads them (Cmd sets cmd), so the edit changes the key that is there;
// keys below them, such as env entries, keep their case.
func samePath(have, want []string) bool {
	if len(have) == 1 && len(want) == 1 {
		return strings.EqualFold(have[0], want[0])
	}
	if len(have) == 3 && len(want) == 3 && have[0] == "servers" && want[0] == "servers" && have[1] == want[1] {
		return strings.EqualFold(have[2], want[2])
	}
	return slices.Equal(have, want)
}

// assignment returns the assignment of the key at path.
func (d *doc) assignment(path []string) (entry, bool) {
	for _, e := range d.entries {
		if !e.table && samePath(e.path, path) {
			return e, true
		}
	}
	return entry{}, false
}

// patchValue sets the key at path to literal, or removes it for "". An
// existing key keeps its spelling and comments; a new one goes into the
// most specific table that holds it.
func patchValue(lines []string, path []string, literal string) []string {
	d := newDoc(lines)
	if a, ok := d.assignment(path); ok {
		var repl []string
		if literal != "" {
			// The key spelling and spacing before the value are unchanged.
			line := lines[a.start]
			eq := 0
			for eq < len(line) {
				if line[eq] == '"' {
					eq = skipBasic(line, eq+1)
					continue
				}
				if line[eq] == '\'' {
					for eq++; eq < len(line) && line[eq] != '\''; eq++ {
					}
				}
				if eq < len(line) && line[eq] == '=' {
					break
				}
				eq++
			}
			at := eq + 1
			for at < len(line) && (line[at] == ' ' || line[at] == '\t') {
				at++
			}
			repl = append(repl, line[:at]+literal)
		}
		for i := a.start; i < a.end; i++ {
			if at := d.comments[i]; at >= 0 {
				if i == a.start && len(repl) > 0 {
					repl[0] += " " + lines[i][at:]
				} else {
					repl = append(repl, lines[i][at:])
				}
			}
		}
		return slices.Concat(lines[:a.start], repl, lines[a.end:])
	}
	if literal == "" {
		return lines
	}
	// Insert into the most specific existing table, before its next subtable.
	best, at := 0, len(lines)
	for _, e := range d.entries {
		if e.table && len(e.path) < len(path) && len(e.path) > best && hasPrefix(path, e.path) {
			best, at = len(e.path), d.nextTable(e.end)
			for at > e.end && (d.trimmed(at-1) == "" || d.isComment(at-1)) {
				at--
			}
		}
	}
	if best == 0 {
		// No table holds the path (it is written with dotted keys at the top
		// level), so the key goes at the top level: before the first table
		// and the comments that introduce it.
		at = d.nextTable(0)
		for at > 0 && d.isComment(at-1) {
			at--
		}
		for at > 0 && d.trimmed(at-1) == "" {
			at--
		}
	}
	parts := make([]string, len(path)-best)
	for i, k := range path[best:] {
		parts[i] = key(k)
	}
	return slices.Concat(lines[:at], []string{strings.Join(parts, ".") + " = " + literal}, lines[at:])
}

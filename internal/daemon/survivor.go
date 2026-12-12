package daemon

import (
	"fmt"
	"strings"

	"github.com/padmk/portside/internal/supervisor"
)

// SurvivorText is one line about a run a stop-all could not end: its
// server, run ID, reason, processes and command, as far as they are known.
func SurvivorText(l supervisor.Survivor) string {
	var b strings.Builder
	name := l.Server
	if name == "" {
		name = "a run with no readable spec"
	}
	fmt.Fprintf(&b, "%s (run %s", name, l.ID)
	if l.Port > 0 {
		fmt.Fprintf(&b, ", port %d", l.Port)
	}
	b.WriteString(")")
	if l.Why != "" {
		b.WriteString(": " + l.Why)
	}
	if len(l.Pids) > 0 {
		fmt.Fprintf(&b, "; pids %s", strings.Trim(fmt.Sprint(l.Pids), "[]"))
	} else {
		b.WriteString("; no live process found")
	}
	if l.Cmd != "" {
		b.WriteString("; command: " + l.Cmd)
	}
	return b.String()
}

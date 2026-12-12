package shim

import (
	"os"
	"strconv"
	"strings"
	"testing"
)

// dispositions are pid's ignored and blocked signals, bit n-1 for signal
// n, from /proc/<pid>/status.
func dispositions(t *testing.T, pid int) (ignored, blocked uint64) {
	t.Helper()
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(data)) {
		name, value, _ := strings.Cut(strings.TrimSpace(line), ":")
		v, err := strconv.ParseUint(strings.TrimSpace(value), 16, 64)
		switch {
		case name == "SigIgn" && err == nil:
			ignored = v
		case name == "SigBlk" && err == nil:
			blocked = v
		}
	}
	return ignored, blocked
}

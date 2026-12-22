package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTrimLogKeepsTheNewestWholeLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.log")
	var all strings.Builder
	for i := range 1000 {
		fmt.Fprintf(&all, "line %d\n", i)
	}
	if err := os.WriteFile(path, []byte(all.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	size := int64(all.Len())
	open := func(flag int) *os.File {
		f, err := os.OpenFile(path, os.O_WRONLY|flag, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		return f
	}
	read := func() string {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	other, err := os.Create(filepath.Join(t.TempDir(), "other"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	out := open(os.O_APPEND)
	for name, c := range map[string]struct {
		out   *os.File
		limit int64
	}{
		"within the limit":             {out, size},
		"the output goes elsewhere":    {other, 100},
		"a writer without append mode": {open(0), 100},
	} {
		if err := trimLog(c.out, path, c.limit, 50); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if read() != all.String() {
			t.Fatalf("%s: the log changed", name)
		}
	}

	if err := trimLog(out, path, 100, 50); err != nil {
		t.Fatal(err)
	}
	if _, err := out.WriteString("after\n"); err != nil {
		t.Fatal(err)
	}
	want := "line 995\nline 996\nline 997\nline 998\nline 999\nafter\n"
	if got := read(); got != want {
		t.Errorf("log %q, want %q", got, want)
	}
}

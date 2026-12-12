package supervisor

import (
	"os"
	"path/filepath"
	"testing"
)

// A test binary posts no desktop notification: tests and the daemons they
// run as processes of their own would show fixture servers to the user.
func TestNotifyShowsNothingFromATestBinary(t *testing.T) {
	bin := t.TempDir()
	marker := filepath.Join(t.TempDir(), "posted")
	script := "#!/bin/sh\necho \"$@\" > '" + marker + "'\n"
	for _, name := range []string{"osascript", "notify-send"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	Notify("x crashed", "Exited with code 3 after 0s")
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a test binary posted a desktop notification")
	}
}

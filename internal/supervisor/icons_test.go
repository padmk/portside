package supervisor

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestProjectIcon(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	put := func(name string, size int) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	const limit = 2 << 20
	large := put("public/favicon.svg", limit+1)
	leaf := put("favicon.ico", 12)
	if got := findIcon(dir, ""); got != leaf {
		t.Fatalf("root favicon after oversized candidate: got %q", got)
	}
	preferred := put("public/favicon.png", limit)
	if got := findIcon(dir, ""); got != preferred {
		t.Fatalf("expected the public icon at the size limit, got %q", got)
	}
	for _, invalid := range []string{large, put("icon.txt", 5), put("empty.png", 0), dir} {
		if got := findIcon(dir, invalid); got != "" {
			t.Errorf("offered unusable explicit icon %q", got)
		}
	}
	data, mime, err := ReadIcon(dir, leaf)
	if err != nil || len(data) != 12 || mime != "image/x-icon" {
		t.Fatalf("explicit icon: %d bytes, %q, %v", len(data), mime, err)
	}
	// Icon discovery is cached. The path may now hold a different file.
	put("favicon.ico", limit+1)
	if _, _, err := ReadIcon(dir, leaf); err == nil {
		t.Error("served an oversized replacement")
	}
	if err := os.Remove(leaf); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(leaf, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadIcon(dir, leaf); err == nil {
		t.Error("served a pipe")
	}
}

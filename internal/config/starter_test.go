package config

import (
	"os"
	"path/filepath"
	"testing"
)

// A projects folder in the home directory that is a symbolic link, and
// project folders that are links, count as the real ones do.
func TestStarterRootFollowsLinks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	disk := filepath.Join(t.TempDir(), "disk")
	for _, p := range []string{"one", "two", "client/three"} {
		if err := os.MkdirAll(filepath.Join(disk, "projects", p, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(disk, "shared", "four", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(disk, "projects"), filepath.Join(home, "dev")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(disk, "shared", "four"), filepath.Join(disk, "projects", "four")); err != nil {
		t.Fatal(err)
	}
	if got := StarterRoot(); got != "~/dev" {
		t.Errorf("StarterRoot() = %q, want ~/dev", got)
	}
	if n := countProjects(filepath.Join(home, "dev")); n != 4 {
		t.Errorf("countProjects = %d, want 4", n)
	}
}

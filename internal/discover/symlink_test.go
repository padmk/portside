package discover

import (
	"os"
	"path/filepath"
	"testing"
)

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

const viteProject = `{"scripts": {"dev": "vite"}, "devDependencies": {"vite": "^7"}}`

// Scan follows a symbolic link to a project folder, lists a folder reached
// by two links once, and passes over a link cycle and a broken link.
func TestScanFollowsDirectoryLinks(t *testing.T) {
	base := t.TempDir()
	elsewhere := filepath.Join(base, "elsewhere")
	writeFile(t, filepath.Join(elsewhere, "shop", "package.json"), viteProject)
	root := filepath.Join(base, "root")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	symlink(t, filepath.Join(elsewhere, "shop"), filepath.Join(root, "shop"))
	symlink(t, filepath.Join(elsewhere, "shop"), filepath.Join(root, "store"))
	symlink(t, root, filepath.Join(root, "loop"))
	symlink(t, filepath.Join(base, "missing"), filepath.Join(root, "broken"))
	got := Scan(root, 3, nil, func(string) bool { return false })
	if len(got) != 1 || got[0].Kind != "vite" || got[0].Dir != filepath.Join(root, "shop") {
		t.Fatalf("suggestions = %+v, want the vite project once", got)
	}
}

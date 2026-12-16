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

// A full-stack repository with a Compose file at its root lists the apps in
// its backend, api, client and server folders too, but not other folders.
func TestScanListsFullStackFolders(t *testing.T) {
	root := filepath.Join(t.TempDir(), "shop")
	writeFile(t, filepath.Join(root, "compose.yaml"), "services:\n  db:\n    image: postgres\n")
	for _, d := range []string{"backend", "api", "client", "server", "frontend", "scripts"} {
		writeFile(t, filepath.Join(root, d, "package.json"), viteProject)
	}
	got := Scan(root, 3, nil, func(string) bool { return false })
	names := map[string]bool{}
	for _, s := range got {
		names[s.Name] = true
	}
	for _, want := range []string{"shop", "shop-backend", "shop-api", "shop-client", "shop-server", "shop-frontend"} {
		if !names[want] {
			t.Errorf("no %s among %+v", want, got)
		}
	}
	if len(got) != 6 {
		t.Errorf("got %d suggestions, want 6: %+v", len(got), got)
	}
}

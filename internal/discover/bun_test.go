package discover

import (
	"path/filepath"
	"testing"
)

// Dev scripts that run a framework through bun get the framework's kind
// and port flags, as through pnpm or npx; bun running a source file stays
// a Node-style runtime, and a workspace filter is not taken for a
// framework.
func TestBunScripts(t *testing.T) {
	cases := []struct {
		script, kind string
		port         bool
	}{
		{"bun run vite", "vite", true},
		{"bun vite", "vite", true},
		{"bun --bun vite", "vite", true},
		{"bun --bun next dev", "next", true},
		{"bun run --bun astro dev", "astro", true},
		{"bun --bun run serve", "vite", true},
		{"bun run serve", "vite", true},
		{"bun --filter '*' dev", kindMonorepo, false},
		{"bun --filter=web dev", kindMonorepo, false},
		{"bun --hot server.ts", "node", true},
	}
	for _, c := range cases {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "package.json"), `{"scripts": {"dev": "`+c.script+`", "serve": "vite"}, "devDependencies": {"vite": "^7"}}`)
		writeFile(t, filepath.Join(dir, "bun.lock"), "")
		writeFile(t, filepath.Join(dir, "server.ts"), "Bun.serve({ port: process.env.PORT })\n")
		s, ok := detectNode(dir)
		if !ok {
			t.Errorf("%q: not detected", c.script)
			continue
		}
		if s.Kind != c.kind || s.NoPort == c.port {
			t.Errorf("%q: kind %q, cmd %q, noPort %v; want kind %q, port %v", c.script, s.Kind, s.Cmd, s.NoPort, c.kind, c.port)
		}
		if got := CommandKind(dir, "bun run dev"); c.kind != kindMonorepo && c.kind != "node" && got != c.kind {
			t.Errorf("%q: CommandKind %q, want %q", c.script, got, c.kind)
		}
	}
}

package supervisor

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/shim/seglog"
)

func TestAdoptedScrollbackKeepsUnknownTimes(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	logDir := paths.LogDir(state)
	runDir := filepath.Join(paths.ShimsDir(state), "run")
	for _, dir := range []string{logDir, runDir} {
		if err := os.MkdirAll(dir, paths.DirMode); err != nil {
			t.Fatal(err)
		}
	}
	spec, err := json.Marshal(shim.Spec{ID: "run", Server: "web", LogDir: logDir})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, shim.SpecFile), spec, paths.FileMode); err != nil {
		t.Fatal(err)
	}
	writer, err := seglog.Open(logDir, "web", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	writer.Write([]byte("earlier line\nearlier fragment"))
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	cutoff := time.Now()
	s := openAt(&config.Config{Servers: []config.Server{{Name: "web"}}}, state)
	t.Cleanup(func() { _ = s.h.Close(soon()) })
	logs, ok := s.Logs("web")
	if !ok {
		t.Fatal("web has no log buffer")
	}
	_, _ = logs.Write([]byte(" finished\nlive line\n"))
	got := logs.TimedLines()
	if len(got) != 3 || got[0].Text != "earlier line" ||
		got[1].Text != "earlier fragment finished" || got[2].Text != "live line" {
		t.Fatalf("unexpected scrollback: %+v", got)
	}
	if !got[0].At.IsZero() || !got[1].At.IsZero() || got[2].At.Before(cutoff) {
		t.Fatalf("want undated history followed by dated live output, got %+v", got)
	}
}

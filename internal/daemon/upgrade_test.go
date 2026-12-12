package daemon

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/client"
)

func TestBinaryMustReadTheHandoffFormat(t *testing.T) {
	line := app.ID + " 9.9.9 (linux/arm64)\n"
	for _, c := range []struct {
		name, out string
		ok        bool
	}{
		{"a release before handoff formats", line, false},
		{"a development build before them", app.ID + " dev (linux/arm64)\n", false},
		{"formats without this one", line + "handoff 1\n", false},
		{"this format", line + "handoff 1 2\n", true},
		{"another program", "other 1.0.0\nhandoff 2\n", false},
	} {
		version, err := parseBinaryVersion("/bin/x", c.out)
		if (err == nil) != c.ok {
			t.Errorf("%s: %v, want accepted %v", c.name, err, c.ok)
		}
		if c.ok && version != "9.9.9" {
			t.Errorf("%s: version %q", c.name, version)
		}
	}
	if got := HandoffFormats(); got != fmt.Sprintf("handoff 1 %d", handoffFormat) {
		t.Errorf("HandoffFormats() = %q", got)
	}
}

// inheritable lists this process's descriptors above stderr that an exec
// would keep open.
func inheritable() []int {
	var out []int
	for fd := 3; fd < 4096; fd++ {
		flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
		if err == nil && flags&unix.FD_CLOEXEC == 0 {
			out = append(out, fd)
		}
	}
	return out
}

// A daemon asked to run a binary that cannot take over its servers refuses
// before it hands anything over: no descriptor becomes inheritable, no
// handoff file is written and the server keeps running.
func TestUpgradeRefusesATargetWithoutTheHandoffFormat(t *testing.T) {
	work := t.TempDir()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	cfgPath := filepath.Join(work, "config.toml")
	state := filepath.Join(work, "state")
	cfg := fmt.Sprintf("port = %d\nroot = %q\nlogin_env = false\n\n[servers.web]\ncmd = \"sleep 60\"\nport = 0\n", port, work)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(app.Env("CONFIG"), cfgPath)
	t.Setenv(app.Env("STATE_DIR"), state)
	// Runs anything but `version` as a failure, so an exec of it would end
	// this test.
	for name, version := range map[string]string{"release": "9.9.9", "dev": "dev"} {
		script := fmt.Sprintf("#!/bin/sh\n[ \"$1\" = version ] || exit 97\necho '%s %s (os/arch)'\n", app.ID, version)
		if err := os.WriteFile(filepath.Join(work, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	baseline := inheritable()
	done := make(chan error, 1)
	go func() { done <- Run(cfgPath) }()
	c := client.New(port)
	ctx := context.Background()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := c.Ping(ctx); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the daemon did not come up")
		}
		time.Sleep(50 * time.Millisecond)
	}
	defer func() {
		_ = c.Do(ctx, http.MethodPost, "/api/shutdown", map[string]bool{"restart": false}, nil)
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("the daemon: %v", err)
			}
		case <-time.After(20 * time.Second):
			t.Error("the daemon did not stop")
		}
	}()
	if err := c.Do(ctx, http.MethodPost, "/api/servers/web/start", nil, nil); err != nil {
		t.Fatal(err)
	}
	pid := 0
	for pid == 0 {
		var st struct {
			Servers []struct {
				PID int `json:"pid"`
			} `json:"servers"`
		}
		if err := c.Do(ctx, http.MethodGet, "/api/state", nil, &st); err != nil {
			t.Fatal(err)
		}
		if len(st.Servers) == 1 {
			pid = st.Servers[0].PID
		}
		if time.Now().After(deadline) {
			t.Fatal("the server did not start")
		}
		time.Sleep(50 * time.Millisecond)
	}

	for _, name := range []string{"release", "dev"} {
		err := c.Do(ctx, http.MethodPost, "/api/upgrade", map[string]string{"exe": filepath.Join(work, name)}, nil)
		if err == nil || !strings.Contains(err.Error(), "cannot take over this daemon's servers") {
			t.Fatalf("upgrade to the %s binary: %v, want a refusal", name, err)
		}
		if extra := slices.DeleteFunc(inheritable(), func(fd int) bool { return slices.Contains(baseline, fd) }); len(extra) > 0 {
			t.Fatalf("after the refusal of the %s binary, descriptors %v would stay open across exec", name, extra)
		}
		if _, err := os.Stat(handoffPath(state)); !os.IsNotExist(err) {
			t.Fatalf("handoff file after the refusal: %v", err)
		}
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("the server is gone after the refusals: %v", err)
	}
}

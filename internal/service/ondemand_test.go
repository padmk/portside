package service

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/paths"
)

func TestJobEnded(t *testing.T) {
	for _, c := range []struct {
		name, out     string
		ended, failed bool
	}{
		{"running", "\tstate = running\n\tpid = 12\n\tlast exit code = (never exited)\n", false, false},
		{"running again after a failure", "\tstate = running\n\tlast exit code = 1\n", false, false},
		{"yet to start", "\tstate = not running\n\tlast exit code = (never exited)\n", false, false},
		{"spawning", "\tstate = spawn scheduled\n", false, false},
		{"clean exit", "\tstate = not running\n\tlast exit code = 0\n", true, false},
		{"failure", "\tstate = not running\n\tlast exit code = 1\n", true, true},
		{"killed", "\tstate = not running\n\tlast terminating signal = Killed: 9\n", true, true},
		{"nested state", "\tstate = running\n\tendpoints = {\n\t\tstate = not running\n\t}\n", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ended, failed := jobEnded("gui/501/x = {\n" + c.out + "}\n")
			if ended != c.ended || (failed != nil) != c.failed {
				t.Errorf("jobEnded: %v, %v, want ended %v, failed %v", ended, failed, c.ended, c.failed)
			}
		})
	}
}

// The job runs the daemon of this process's locations, whatever the
// environment handed over says, and launchd does not start it again.
func TestDemandPlist(t *testing.T) {
	state := isolate(t)
	t.Setenv(app.Env("CONFIG"), "/cfg & <x>.toml")
	env := []string{"LANG=a=b & <c>", app.Env("STATE_DIR") + "=$UNEXPANDED/state"}
	plist := demandPlist("/bin/exe", env)
	dec := xml.NewDecoder(strings.NewReader(plist))
	var strs []string
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("plist is not well-formed XML: %v\n%s", err, plist)
		}
		if cd, ok := tok.(xml.CharData); ok && strings.TrimSpace(string(cd)) != "" {
			strs = append(strs, string(cd))
		}
	}
	text := strings.Join(strs, "\n")
	for _, want := range []string{
		"Label\n" + app.ServiceLabel + ".daemon.",
		"ProgramArguments\n/bin/exe\ndaemon",
		"LANG\na=b & <c>",
		app.Env("CONFIG") + "\n/cfg & <x>.toml",
		app.Env("STATE_DIR") + "\n" + state,
		"StandardErrorPath\n" + paths.DaemonLog(),
	} {
		if !strings.Contains(text, want) {
			t.Errorf("plist values lack %q:\n%s", want, text)
		}
	}
	for _, not := range []string{"KeepAlive", "UNEXPANDED"} {
		if strings.Contains(plist, not) {
			t.Errorf("plist has %s:\n%s", not, plist)
		}
	}
	first := demandLabel()
	t.Setenv(app.Env("STATE_DIR"), "/another/state")
	if demandLabel() == first {
		t.Error("two state directories share one launchd job")
	}
}

// A request that ends while another command starts the daemon does not wait
// for that command.
func TestAnEndedRequestStopsWaitingForItsTurn(t *testing.T) {
	state := isolate(t)
	if err := os.MkdirAll(state, paths.DirMode); err != nil {
		t.Fatal(err)
	}
	other, err := os.Create(filepath.Join(state, paths.LaunchLockName))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := syscall.Flock(int(other.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	begun := time.Now()
	if _, err := demandTurn(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("waiting for a turn ended with %v, want the request's deadline", err)
	}
	if took := time.Since(begun); took > demandWatch/2 {
		t.Errorf("the ended request waited %v", took)
	}
}

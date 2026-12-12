package daemon_test

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/padmk/portside/internal/client"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/stopmark"
)

// A shims directory that cannot be listed is not an empty inventory: the
// daemon says why and starts nothing, and takes no port.
func TestUnlistableShimsStartNothing(t *testing.T) {
	in := isolate(t)
	in.write(in.server("a", 0, false, ""))
	shims := paths.ShimsDir(in.state)
	if err := os.MkdirAll(filepath.Join(shims, "r1"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shims, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(shims, 0o700) })
	var err error
	select {
	case err = <-in.run():
	case <-time.After(bound):
		t.Fatal("the daemon serves with an unlistable shims directory")
	}
	if err == nil || !strings.Contains(err.Error(), "cannot list the run directories") || !strings.Contains(err.Error(), "doctor") {
		t.Fatalf("the daemon returned %v, want the unreadable inventory with what to do", err)
	}
	if conn, derr := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(in.port)), 200*time.Millisecond); derr == nil {
		conn.Close()
		t.Error("the daemon took its port with an unlistable shims directory")
	}
	if _, serr := os.Stat(filepath.Join(in.state, "state.json")); serr == nil {
		t.Error("the daemon wrote the state with an unlistable shims directory")
	}
}

// A command that starts the daemon it needs while a stop of everything
// holds daemon.lock leaves the marker `all` and says a stop-all is under
// way, instead of undoing it.
func TestImplicitStartKeepsAStopAllUnderWay(t *testing.T) {
	in := isolate(t)
	in.write()
	for _, k := range []string{"CODEX_SANDBOX", "CODEX_SANDBOX_NETWORK_DISABLED", "SANDBOX_RUNTIME"} {
		t.Setenv(k, "")
	}
	if err := stopmark.MarkAll(); err != nil {
		t.Fatal(err)
	}
	// The stop-all's lock on daemon.lock.
	lock, err := os.OpenFile(filepath.Join(in.state, paths.LockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	_, err = client.New(in.port).Ensure(context.Background())
	if !errors.Is(err, stopmark.ErrStopAllUnderWay) {
		t.Errorf("an implicit start during a stop-all returned %v, want that a stop-all is under way", err)
	}
	if m := stopmark.Read(); m != stopmark.All {
		t.Errorf("the marker is %s after an implicit start during a stop-all, want all", m)
	}
}

package shimclient

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/shim/core"
)

// The test binary is also the shim and its gate, as the installed
// executable is: Launcher.Start runs it as "shim <dir>".
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "shim-gate":
			os.Exit(shim.GateMain(os.Args[2:]))
		case "shim":
			os.Exit(shim.Main(os.Args[2:]))
		}
	}
	os.Exit(m.Run())
}

// bound is how long any one wait in these tests may take.
const bound = 10 * time.Second

// newShims returns a fresh shims directory under $TMPDIR, not t.TempDir(),
// so a run's socket path stays under macOS's limit. Its parent is the
// servers' working directory and holds their logs.
func newShims(t *testing.T) (root, shims string) {
	t.Helper()
	root, err := os.MkdirTemp("", "sc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	if err := os.Mkdir(filepath.Join(root, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	return root, filepath.Join(root, "shims")
}

// newSpec is a plain launch's spec of argv in root.
func newSpec(root, boot string, argv ...string) shim.Spec {
	return shim.Spec{
		Proto: core.Proto, ID: fmt.Sprintf("%016x", rand.Uint64()), Server: "web", Port: 3000, Boot: boot, Launcher: shim.LaunchPlain,
		Argv: argv, Env: []string{"PATH=/usr/bin:/bin", "HOME=" + root}, Dir: root,
		Cols: 80, Rows: 24, LogDir: filepath.Join(root, "logs"), LogLimit: 1 << 20, Banner: "banner\n",
	}
}

// requirePlain skips where a plain launch is refused: inside a systemd
// service on Linux (design section 8.2).
func requirePlain(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		return
	}
	if cg, err := os.ReadFile("/proc/self/cgroup"); err != nil || shim.InService(string(cg)) {
		t.Skip("plain launches are refused here")
	}
}

// launched is a run whose shim this test started through d1 to d3.
type launched struct {
	dir  string
	done chan struct{}
	code int
}

// launch stages, publishes and starts spec's run, and on cleanup kills
// its leader (if it ran) and waits for the shim.
func launch(t *testing.T, shims string, spec shim.Spec) *launched {
	t.Helper()
	requirePlain(t)
	st, err := Stage(shims, spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Publish(); err != nil {
		t.Fatal(err)
	}
	p, err := Launcher{Mode: shim.LaunchPlain}.Start(os.Args[0], st)
	if err != nil {
		t.Fatal(err)
	}
	r := &launched{dir: st.Dir, done: make(chan struct{})}
	go func() {
		ps, err := p.Wait()
		if err == nil {
			r.code = ps.ExitCode()
		}
		close(r.done)
	}()
	t.Cleanup(func() {
		// child.json comes after the socket: wait for it or for the shim's
		// end before the leader can be named.
		var child shim.Child
		deadline := time.Now().Add(bound)
		for readJSON(filepath.Join(r.dir, shim.ChildFile), &child) != nil && time.Now().Before(deadline) {
			select {
			case <-r.done:
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
		if child.PID > 0 {
			_ = unix.Kill(child.PID, unix.SIGKILL) // the leader this test's shim started; it may have ended
		}
		select {
		case <-r.done:
		case <-time.After(bound):
			_ = p.Kill() // the shim this test started
			<-r.done
		}
	})
	return r
}

// exit waits for the shim to end and returns its exit code.
func (r *launched) exit(t *testing.T) int {
	t.Helper()
	select {
	case <-r.done:
		return r.code
	case <-time.After(bound):
		t.Fatal("the shim did not end")
		return 0
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(bound)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// dialHello connects to r's shim, retrying until its socket accepts, and
// sends hello at level.
func dialHello(t *testing.T, r *launched, level int) *Conn {
	t.Helper()
	var c *Conn
	eventually(t, "the shim's socket", func() bool {
		var err error
		c, err = Dial(t.Context(), r.dir)
		return err == nil
	})
	t.Cleanup(func() { _ = c.Close() })
	if err := c.hello(level); err != nil {
		t.Fatal(err)
	}
	return c
}

// next reads frames until one of type T, within the bound.
func next[T Frame](t *testing.T, c *Conn) T {
	t.Helper()
	if err := c.SetReadDeadline(time.Now().Add(bound)); err != nil {
		t.Fatal(err)
	}
	for {
		f, err := c.Read()
		if err != nil {
			t.Fatal(err)
		}
		if v, ok := f.(T); ok {
			return v
		}
	}
}

// untilEOF reads frames until the connection ends, within the bound.
func untilEOF(t *testing.T, c *Conn) error {
	t.Helper()
	if err := c.SetReadDeadline(time.Now().Add(bound)); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := c.Read(); err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatal("the connection did not end")
			}
			return err
		}
	}
}

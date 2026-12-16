package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/client"
	"github.com/padmk/portside/internal/daemon"
	"github.com/padmk/portside/internal/paths"
)

// unprovenStubEnv makes the test binary run unprovenStub instead of the
// tests: "<lock file>|<port>".
const unprovenStubEnv = "CLI_TEST_UNPROVEN_STUB"

func TestMain(m *testing.M) {
	if spec := os.Getenv(unprovenStubEnv); spec != "" {
		unprovenStub(spec)
		return
	}
	os.Exit(m.Run())
}

// unprovenStub is a daemon that lost its token: it holds a daemon.lock and
// answers /api/health on loopback without a proof, until a signal ends it.
func unprovenStub(spec string) {
	lockPath, port, _ := strings.Cut(spec, "|")
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		fmt.Println(err)
		os.Exit(2)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		fmt.Println(err)
		os.Exit(2)
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		fmt.Println(err)
		os.Exit(2)
	}
	fmt.Println("ready")
	_ = http.Serve(ln, &fakeHealth{pid: os.Getpid()})
	os.Exit(2)
}

// stubProcess is a running unprovenStub.
type stubProcess struct {
	cmd  *exec.Cmd
	done chan error
}

// startUnprovenStub runs unprovenStub as a process named name that locks
// lockPath and listens on port. It is killed when the test ends.
func startUnprovenStub(t *testing.T, name, lockPath string, port int) *stubProcess {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), name)
	src, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := os.OpenFile(bin, os.O_CREATE|os.O_WRONLY, 0o755)
	if err == nil {
		_, err = io.Copy(dst, src)
		err = errors.Join(err, dst.Close())
	}
	src.Close()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-test.run=^$")
	cmd.Env = append(os.Environ(), unprovenStubEnv+"="+lockPath+"|"+strconv.Itoa(port))
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &stubProcess{cmd: cmd, done: make(chan error, 1)}
	first := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(out).ReadString('\n')
		first <- strings.TrimSpace(line)
		_, _ = io.Copy(io.Discard, out)
		p.done <- cmd.Wait()
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-first
	})
	select {
	case line := <-first:
		if line != "ready" {
			t.Fatalf("stub: %s", line)
		}
		first <- line
	case <-time.After(20 * time.Second):
		t.Fatal("the stub did not start")
	}
	return p
}

// terminated reports whether the stub ended by SIGTERM within d.
func (p *stubProcess) terminated(d time.Duration) bool {
	select {
	case err := <-p.done:
		p.done <- err
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok {
				return ws.Signaled() && ws.Signal() == syscall.SIGTERM
			}
		}
		return false
	case <-time.After(d):
		return false
	}
}

func (p *stubProcess) running() bool {
	select {
	case err := <-p.done:
		p.done <- err
		return false
	default:
		return true
	}
}

// `daemon stop` ends this state directory's own daemon that cannot prove
// itself (its token file changed) with SIGTERM, and says so.
func TestStopEndsOwnUnprovenDaemon(t *testing.T) {
	cfg, state, port := isolateDaemon(t)
	stub := startUnprovenStub(t, app.ID, filepath.Join(state, paths.LockName), port)
	if pid, own := client.OwnUnproven(t.Context(), port); !own || pid != stub.cmd.Process.Pid {
		t.Fatalf("OwnUnproven = %d, %v; want the stub's pid %d", pid, own, stub.cmd.Process.Pid)
	}
	e, _, stderr := testEnv(cfg)
	if err := cmdDaemon(e, []string{"stop"}); err != nil {
		t.Fatalf("stop: %v\n%s", err, stderr)
	}
	if !stub.terminated(10 * time.Second) {
		t.Fatal("the daemon was not ended by SIGTERM")
	}
	if !strings.Contains(stderr.String(), "was sent SIGTERM") {
		t.Errorf("stderr %q does not say what happened", stderr)
	}
}

// `daemon restart`, which the app's Restart banner runs, replaces this
// state directory's own daemon that cannot prove itself.
func TestRestartReplacesOwnUnprovenDaemon(t *testing.T) {
	cfg, state, port := isolateDaemon(t)
	if err := os.WriteFile(cfg, fmt.Appendf(nil, "port = %d\n", port), 0o600); err != nil {
		t.Fatal(err)
	}
	stub := startUnprovenStub(t, app.ID, filepath.Join(state, paths.LockName), port)
	errc := make(chan error, 1)
	oldOwns, oldRunning, oldRestart := serviceOwns, serviceRunning, restartService
	serviceOwns = func(string) bool { return true }
	serviceRunning = func() bool { return false }
	restartService = func() error {
		go func() { errc <- daemon.Run(cfg) }()
		return nil
	}
	t.Cleanup(func() { serviceOwns, serviceRunning, restartService = oldOwns, oldRunning, oldRestart })
	e, out, stderr := testEnv(cfg)
	if err := cmdDaemon(e, []string{"restart"}); err != nil {
		t.Fatalf("restart: %v\n%s", err, stderr)
	}
	if !stub.terminated(10 * time.Second) {
		t.Fatal("the old daemon was not ended by SIGTERM")
	}
	if !strings.Contains(out.String(), "restarted by the login service") {
		t.Errorf("output %q", out)
	}
	if err := cmdDaemon(e, []string{"stop"}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-errc:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the daemon did not stop")
	}
}

// What cannot prove itself on the daemon's port is never signalled unless
// the system shows it to be this state directory's daemon: not a program
// with another name that holds the lock, and not this product's binary
// that holds another state directory's lock.
func TestUnprovenHolderThatIsNotThisDaemonIsNotSignalled(t *testing.T) {
	t.Run("another program", func(t *testing.T) {
		cfg, state, port := isolateDaemon(t)
		stub := startUnprovenStub(t, app.ID+"-other", filepath.Join(state, paths.LockName), port)
		e, _, _ := testEnv(cfg)
		if err := cmdDaemon(e, []string{"stop"}); err == nil || !strings.Contains(err.Error(), "nothing was signalled") {
			t.Errorf("stop: %v, want a refusal that signals nothing", err)
		}
		if !stub.running() {
			t.Error("another program was signalled")
		}
	})
	for _, lockName := range []string{paths.LockName, "other.lock"} {
		t.Run("another lock/"+lockName, func(t *testing.T) {
			cfg, state, port := isolateDaemon(t)
			lock, err := os.Create(filepath.Join(state, paths.LockName))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { lock.Close() })
			if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				t.Fatal(err)
			}
			// A missing lock path must not resolve to the working directory.
			t.Chdir(state)
			stub := startUnprovenStub(t, app.ID, filepath.Join(t.TempDir(), lockName), port)
			e, _, _ := testEnv(cfg)
			if err := cmdDaemon(e, []string{"stop"}); err == nil || !strings.Contains(err.Error(), "nothing was signalled") {
				t.Errorf("stop: %v, want a refusal that signals nothing", err)
			}
			if !stub.running() {
				t.Error("the daemon of another state directory was signalled")
			}
		})
	}
}

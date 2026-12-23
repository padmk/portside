package daemon_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/padmk/portside/internal/cli"
	"github.com/padmk/portside/internal/client"
	"github.com/padmk/portside/internal/paths"
)

// sessionMark is a variable of the session a client runs in, as coding
// agents set one to find what the session started.
const sessionMark = "E2E_AGENT_SESSION"

// onLaunchd skips a test that needs launchd to start daemons.
func (in *instance) onLaunchd() {
	in.t.Helper()
	if runtime.GOOS != "darwin" {
		in.t.Skip("only macOS starts the daemon through launchd")
	}
	if err := exec.Command("launchctl", "print", "gui/"+strconv.Itoa(os.Getuid())).Run(); err != nil {
		in.t.Skip("no GUI login, so launchd starts no agents")
	}
	in.endDaemons()
}

// client runs a command of this product in a session of its own with
// sessionMark set, as a coding agent's tool does.
func (in *instance) client(args ...string) *exec.Cmd {
	in.t.Helper()
	exe, err := os.Executable()
	if err != nil {
		in.t.Fatal(err)
	}
	cmd := exec.Command(exe, append([]string{"client"}, args...)...)
	cmd.Env = append(os.Environ(), sessionMark+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd
}

// clientMain is a command run by client: it does what args say and then
// stays, like `mcp`, until it is killed.
func clientMain(args []string) int {
	if code := cli.Main(args); code != 0 {
		return code
	}
	time.Sleep(time.Minute)
	return 0
}

// A client in an agent's session that needs the daemon has launchd start
// it: the daemon is no child of the client, does not carry the session's
// marker, and the servers it starts do not either. Those servers may open
// more files than the 256 that launchd allows the daemon.
func TestAClientsDaemonDoesNotBelongToItsSession(t *testing.T) {
	in := isolate(t)
	in.onLaunchd()
	limit := filepath.Join(in.work, "limit")
	in.write(fmt.Sprintf("[servers.a]\ndir = %q\ncmd = \"ulimit -n > limit; exec sleep 600\"\nport = 0\n", in.work))
	cmd := in.client("daemon", "start")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	c, h := in.health(nil)

	out, err := exec.Command("ps", "-o", "ppid=", "-p", strconv.Itoa(h.PID)).Output()
	if ppid := strings.TrimSpace(string(out)); err != nil || ppid != "1" {
		t.Errorf("the daemon's parent is %q (%v) while its client lives, want launchd", ppid, err)
	}
	action(t, c, "a", "start")
	a := await(t, c, "a", "started", started)
	for name, pid := range map[string]int{"daemon": h.PID, "server": a.PID} {
		env, err := exec.Command("ps", "-Eww", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(env), sessionMark) {
			t.Errorf("the %s carries the variable of the session its client ran in", name)
		}
	}
	var files string
	for deadline := time.Now().Add(5 * time.Second); files == "" && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		b, _ := os.ReadFile(limit)
		files = strings.TrimSpace(string(b))
	}
	if n, err := strconv.Atoi(files); files != "unlimited" && (err != nil || n < 10240) {
		t.Errorf("the server may open %q files, want at least 10240", files)
	}
	in.command("daemon", "stop", "--all")
}

// Clients that need the daemon at the same time get the same one, also
// right after a stop, when launchd still knows the last job.
func TestClientsAtOnceShareOneDaemon(t *testing.T) {
	in := isolate(t)
	in.onLaunchd()
	in.write()
	for round := range 3 {
		var wg sync.WaitGroup
		pids := make([]int, 6)
		for i := range pids {
			wg.Go(func() {
				h, err := client.New(in.port).Ensure(context.Background())
				if err != nil {
					t.Errorf("round %d: %v", round, err)
				}
				pids[i] = h.PID
			})
		}
		wg.Wait()
		for _, pid := range pids {
			if pid == 0 || pid != pids[0] {
				t.Fatalf("round %d: clients found the daemons %v, want one", round, pids)
			}
		}
		in.command("daemon", "stop")
	}
}

// A daemon that cannot start is reported when it exits, not after the
// whole wait for it.
func TestAFailedStartIsReportedAtOnce(t *testing.T) {
	in := isolate(t)
	in.onLaunchd()
	in.write()
	if err := os.Mkdir(paths.ShimsDir(in.state), 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(paths.ShimsDir(in.state), 0o700) })
	begun := time.Now()
	_, err := client.New(in.port).Ensure(context.Background())
	if err == nil {
		t.Fatal("a daemon that cannot list its run directories came up")
	}
	if took := time.Since(begun); took > 6*time.Second {
		t.Errorf("the failed start was reported after %v: %v", took, err)
	}
	if log, _ := os.ReadFile(paths.DaemonLog()); !strings.Contains(string(log), "run directories") {
		t.Errorf("daemon.log does not say why: %q", log)
	}
}

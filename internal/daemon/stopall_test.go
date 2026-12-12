package daemon_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/padmk/portside/internal/cli"
	"github.com/padmk/portside/internal/client"
	"github.com/padmk/portside/internal/daemon"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/stopmark"
	"github.com/padmk/portside/internal/supervisor"
	"github.com/padmk/portside/internal/supervisor/shimclient"
)

// commandOutput runs the command line as a user does and returns its exit
// code and what it printed on stdout and stderr.
func (in *instance) commandOutput(args ...string) (code int, stdout, stderr string) {
	in.t.Helper()
	read := func(f *os.File) string {
		_, _ = f.Seek(0, io.SeekStart)
		data, _ := io.ReadAll(f)
		return string(data)
	}
	out, err := os.CreateTemp(in.work, "stdout")
	if err != nil {
		in.t.Fatal(err)
	}
	errOut, err := os.CreateTemp(in.work, "stderr")
	if err != nil {
		in.t.Fatal(err)
	}
	defer out.Close()
	defer errOut.Close()
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = out, errOut
	code = cli.Main(args)
	os.Stdout, os.Stderr = oldOut, oldErr
	return code, read(out), read(errOut)
}

// startStubborn configures a and b, which ignore SIGINT, SIGTERM and
// SIGHUP, so only the ladder's SIGKILL ends them, with b's grace past the
// shutdown's own margin, starts a daemon and both, and returns the daemon
// and their pids.
func (in *instance) startStubborn() (*client.Client, <-chan error, []int) {
	in.t.Helper()
	in.write(in.server("a", freePort(in.t), true, ""), in.server("b", freePort(in.t), true, "stop_timeout = \"13s\"\n"))
	c, errc := in.serve()
	var pids []int
	for _, name := range []string{"a", "b"} {
		if err := c.Do(context.Background(), http.MethodPost, "/api/servers/"+name+"/start", nil, nil); err != nil {
			in.t.Fatal(err)
		}
	}
	for _, name := range []string{"a", "b"} {
		// Ready: it listens, which it does once its signal handlers are set.
		pids = append(pids, await(in.t, c, name, "ready", func(v supervisor.View) bool { return running(v) }).PID)
	}
	return c, errc, pids
}

// stopAll runs `daemon stop --all` online (the daemon that started the
// runs still runs) or offline (it detached first) and returns its exit
// code, output and how long it took.
func (in *instance) stopAll(online bool, errc <-chan error) (code int, stdout, stderr string, took time.Duration) {
	in.t.Helper()
	if !online {
		in.command("daemon", "stop")
		in.ended(errc)
	}
	began := time.Now()
	code, stdout, stderr = in.commandOutput("daemon", "stop", "--all")
	took = time.Since(began)
	if online {
		in.ended(errc)
	}
	return code, stdout, stderr, took
}

// leftServers are the servers a stop-all's output lists as left, sorted.
func leftServers(stderr string) []string {
	var out []string
	for line := range strings.SplitSeq(stderr, "\n") {
		if i := strings.Index(line, " (run "); i > 0 && strings.HasPrefix(line, "✗ ") {
			out = append(out, line[len("✗ "):i])
		}
	}
	slices.Sort(out)
	return out
}

// `daemon stop --all`, online and offline, escalates to SIGKILL for the
// servers that ignore every softer signal, also one whose grace outlasts
// the shutdown's own margin, and succeeds only once every shim and server
// is gone. Both paths reach the same verdict, through the lock holder's
// one stop-all.
func TestStopAllEndsEveryRunOnlineAndOffline(t *testing.T) {
	verdicts := map[bool]string{}
	for _, online := range []bool{true, false} {
		t.Run(fmt.Sprintf("online=%v", online), func(t *testing.T) {
			in := isolate(t)
			_, errc, pids := in.startStubborn()
			code, stdout, stderr, _ := in.stopAll(online, errc)
			if code != 0 || !strings.Contains(stdout, "Stopped the daemon and every server it started.") {
				t.Fatalf("stop --all exited %d: %s%s", code, stdout, stderr)
			}
			for _, pid := range pids {
				if alive(pid) {
					t.Errorf("pid %d still runs after a stop-all that succeeded", pid)
				}
			}
			for id := range in.runDirs() {
				if live := shimclient.LivePids(paths.ShimsDir(in.state) + "/" + id); len(live) > 0 {
					t.Errorf("run %s has processes %v after a stop-all that succeeded", id, live)
				}
			}
			for _, name := range []string{"a", "b"} {
				if got := in.signals(name); !strings.Contains(got, "interrupt") || !strings.Contains(got, "terminated") {
					t.Errorf("%s got %q, want SIGINT and SIGTERM before the SIGKILL that ended it", name, got)
				}
			}
			if stopmark.Read() != stopmark.All {
				t.Errorf("the marker is %s after stop --all, want all", stopmark.Read())
			}
			verdicts[online] = fmt.Sprintf("%d %s", code, stdout)
		})
	}
	if verdicts[true] != verdicts[false] {
		t.Fatalf("online and offline verdicts differ:\nonline:  %q\noffline: %q", verdicts[true], verdicts[false])
	}
}

// A stop-all that cannot end a run inside its deadline (here a deadline
// shorter than the ladder to SIGKILL, so the runs are unkillable for it)
// fails at that deadline, not before, with a non-zero exit, names each
// run left with its processes and keeps its directory; online and
// offline (after `daemon stop`) list the same servers.
func TestStopAllFailsAtItsDeadlineNamingWhatRemains(t *testing.T) {
	const wait = 4 * time.Second
	restore := daemon.SetStopAllWait(wait)
	t.Cleanup(restore)
	left := map[bool][]string{}
	for _, online := range []bool{true, false} {
		t.Run(fmt.Sprintf("online=%v", online), func(t *testing.T) {
			in := isolate(t)
			_, errc, pids := in.startStubborn()
			code, stdout, stderr, took := in.stopAll(online, errc)
			if code == 0 {
				t.Fatalf("stop --all succeeded with servers that ignore every signal but SIGKILL: %s", stdout)
			}
			if took < wait-time.Second {
				t.Errorf("the failure came after %v, before the %v deadline", took, wait)
			}
			if took > wait+15*time.Second {
				t.Errorf("the failure came after %v, long past the %v deadline", took, wait)
			}
			left[online] = leftServers(stderr)
			if !slices.Equal(left[online], []string{"a", "b"}) {
				t.Errorf("listed %v as left, want a and b:\n%s", left[online], stderr)
			}
			for _, pid := range pids {
				if !alive(pid) {
					t.Errorf("pid %d ended, though the deadline came before its SIGKILL", pid)
				} else if !strings.Contains(stderr, fmt.Sprint(pid)) {
					t.Errorf("the verdict does not name pid %d:\n%s", pid, stderr)
				}
			}
			// The directories of the runs left stay, so the next stop-all
			// and the next daemon find them.
			var dirs []string
			for _, srv := range in.runDirs() {
				dirs = append(dirs, srv)
			}
			slices.Sort(dirs)
			if !slices.Equal(dirs, []string{"a", "b"}) {
				t.Errorf("run directories of %v kept, want a's and b's", dirs)
			}
		})
	}
	if !slices.Equal(left[true], left[false]) {
		t.Fatalf("online listed %v, offline %v", left[true], left[false])
	}
}

package shim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/padmk/portside/internal/shim/core"
	"github.com/padmk/portside/internal/shim/seglog"
)

// The test binary is also the shim and its gate: TestMain runs shim-gate
// when started as one, and the shim, or a server that prints the
// descriptors it holds above 2, when testRole says so. A shim started with
// testTrace writes its gate's pid there before child.json, and holds
// forever before the gate byte when testHold is set.
const (
	testRole  = "SHIM_TEST_ROLE"
	testDir   = "SHIM_TEST_DIR"
	testTrace = "SHIM_TEST_TRACE"
	testHold  = "SHIM_TEST_HOLD"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "shim-gate" {
		os.Exit(GateMain(os.Args[2:]))
	}
	switch os.Getenv(testRole) {
	case "shim":
		os.Exit(runMain([]string{os.Getenv(testDir)}, traceFromEnv()))
	case "fds":
		var open []string
		for fd := 3; fd < 1024; fd++ {
			if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err == nil && !runtimeOwned(fd) {
				open = append(open, strconv.Itoa(fd))
			}
		}
		fmt.Printf("descriptors [%s]\n", strings.Join(open, " "))
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// runtimeOwned reports whether fd is one this test binary's own Go
// runtime opened, not one it inherited: on Linux the runtime keeps the
// cgroup's cpu.max open to follow CPU limits (seen as fd 3 in a
// golang:1.27 container), and its poller holds an epoll and an eventfd. A
// pidfd or pipe the shim leaked still counts. Elsewhere /proc does not
// exist and nothing is skipped.
func runtimeOwned(fd int) bool {
	target, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
	return err == nil && (strings.HasPrefix(target, "/sys/fs/cgroup/") || target == "anon_inode:[eventpoll]" || target == "anon_inode:[eventfd]")
}

func traceFromEnv() func(core.Effect) {
	dir, hold := os.Getenv(testTrace), os.Getenv(testHold) != ""
	if dir == "" {
		return nil
	}
	return func(e core.Effect) {
		switch e := e.(type) {
		case core.WriteChild:
			_ = os.WriteFile(filepath.Join(dir, "gate.pid"), []byte(strconv.Itoa(e.PGID)), 0o600)
		case core.ReleaseGate:
			if hold {
				_ = os.WriteFile(filepath.Join(dir, "held"), nil, 0o600)
				time.Sleep(time.Hour) // until the test kills this shim
			}
		}
	}
}

// bound is how long any one wait in these tests may take.
const bound = 10 * time.Second

// run is a run directory with its spec, in a fresh temporary root that
// is also the command's working directory.
type run struct {
	root, dir string
	spec      Spec
	extra     []*os.File // descriptors from 3 up that start passes the shim
}

func newRun(t *testing.T, argv ...string) *run {
	t.Helper()
	if _, err := placement(Spec{Launcher: LaunchPlain}); err != nil {
		t.Skip("plain launches are refused here:", err)
	}
	// $TMPDIR, not t.TempDir(): the socket path must stay under 104 bytes.
	root, err := os.MkdirTemp("", "shim")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	r := &run{root: root, dir: filepath.Join(root, "0123456789abcdef")}
	r.spec = Spec{
		Proto: core.Proto, ID: filepath.Base(r.dir), Server: "web", Launcher: LaunchPlain,
		Argv: argv, Env: []string{"PATH=/usr/bin:/bin", "HOME=" + root}, Dir: root,
		Cols: 80, Rows: 24, LogDir: filepath.Join(root, "logs"), LogLimit: 1 << 20, Banner: "banner\n",
	}
	for _, d := range []string{r.dir, r.spec.LogDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func (r *run) path(name string) string { return filepath.Join(r.root, name) }

// lock writes spec.json and creates the run's lock, held through the file
// returned.
func (r *run) lock(t *testing.T) *os.File {
	t.Helper()
	data, err := json.Marshal(r.spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.dir, SpecFile), data, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(r.dir, LockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	return f
}

// shimProc is a shim started as its own process, as the daemon starts one:
// a new session, the lock as standard input, shim.log as output.
type shimProc struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func (r *run) start(t *testing.T, hold bool, wrap ...string) *shimProc {
	t.Helper()
	lock := r.lock(t)
	defer lock.Close() // the shim holds its own copy
	out, err := os.Create(filepath.Join(r.dir, "shim.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	argv := append(wrap, os.Args[0])
	cmd := exec.CommandContext(context.Background(), argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), testRole+"=shim", testDir+"="+r.dir, testTrace+"="+r.root)
	if hold {
		cmd.Env = append(cmd.Env, testHold+"=1")
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = lock, out, out
	cmd.ExtraFiles = r.extra
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &shimProc{cmd: cmd, done: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(p.done) }()
	t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			_ = cmd.Process.Kill()
			<-p.done
		}
	})
	return p
}

// exit waits for the shim to end and returns its exit code.
func (p *shimProc) exit(t *testing.T) int {
	t.Helper()
	select {
	case <-p.done:
		return p.cmd.ProcessState.ExitCode()
	case <-time.After(bound):
		t.Fatal("the shim did not end")
		return 0
	}
}

func (p *shimProc) kill(t *testing.T) {
	t.Helper()
	if err := p.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	p.exit(t)
}

// eventually polls cond until it holds or the bound passes.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(bound)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func alive(pid int) bool { return unix.Kill(pid, 0) == nil }

// readPid waits until path holds a pid and returns it.
func readPid(t *testing.T, path string) int {
	t.Helper()
	var pid int
	eventually(t, path, func() bool {
		data, err := os.ReadFile(path)
		if err == nil {
			pid, err = strconv.Atoi(strings.TrimSpace(string(data)))
		}
		return err == nil
	})
	return pid
}

func readJSON[T any](t *testing.T, path string) T {
	t.Helper()
	var v T
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// groupEmpty waits until group pgid has no live member.
func groupEmpty(t *testing.T, pgid int) {
	t.Helper()
	eventually(t, "group "+strconv.Itoa(pgid)+" to empty", func() bool {
		n, err := members(pgid, "")
		return err == nil && n == 0
	})
}

func killPid(t *testing.T, pid int) {
	t.Helper()
	if err := unix.Kill(pid, unix.SIGKILL); err != nil && !errors.Is(err, unix.ESRCH) {
		t.Fatal(err)
	}
}

func logText(t *testing.T, r *run) string {
	t.Helper()
	rd := seglog.NewReader(r.spec.LogDir, r.spec.Server, seglog.Pos{Gen: 1})
	var b strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := rd.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			return b.String()
		}
		b.Write(buf[:n])
	}
}

func TestShimKilledBeforeReleaseRunsNothing(t *testing.T) {
	r := newRun(t, "sh", "-c", "touch ran")
	p := r.start(t, true)
	eventually(t, "the shim to hold before the gate byte", func() bool { return exists(r.path("held")) })
	child := readJSON[Child](t, filepath.Join(r.dir, ChildFile))
	if !alive(child.PID) {
		t.Fatal("the gate is not waiting")
	}
	p.kill(t)
	groupEmpty(t, child.PGID)
	if exists(r.path("ran")) {
		t.Fatal("the command ran without the gate byte")
	}
}

func TestFailedChildWriteRunsNothing(t *testing.T) {
	r := newRun(t, "sh", "-c", "touch ran")
	if err := os.WriteFile(filepath.Join(r.dir, ChildFile), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := r.start(t, false)
	if code := p.exit(t); code != 2 {
		t.Fatalf("shim exit %d, want 2", code)
	}
	groupEmpty(t, readPid(t, r.path("gate.pid")))
	if exists(r.path("ran")) {
		t.Fatal("the command ran although child.json failed")
	}
}

func TestFailedExecReports127(t *testing.T) {
	r := newRun(t, "./not-a-program")
	if err := os.WriteFile(r.path("not-a-program"), []byte("plain text\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := r.start(t, false)
	if code := p.exit(t); code != 0 {
		t.Fatalf("shim exit %d, want 0", code)
	}
	end := readJSON[End](t, filepath.Join(r.dir, EndFile))
	if end.Code == nil || *end.Code != gateNoStart {
		t.Fatalf("end.json %+v, want code 127", end)
	}
	child := readJSON[Child](t, filepath.Join(r.dir, ChildFile))
	if child.LogStart != (seglog.Pos{Gen: 1, Off: int64(len(r.spec.Banner))}) {
		t.Fatalf("logStart %+v, want right after the banner", child.LogStart)
	}
	text := logText(t, r)
	if !strings.HasPrefix(text, r.spec.Banner) || !strings.Contains(text, "exec format error") {
		t.Fatalf("log %q lacks the banner or the exec error", text)
	}
	if end.LogEnd != (seglog.Pos{Gen: 1, Off: int64(len(text))}) {
		t.Fatalf("logEnd %+v, log is %d bytes", end.LogEnd, len(text))
	}
}

func TestEndWaitsForMembers(t *testing.T) {
	// The member ignores the hangup the leader's end sends its group.
	r := newRun(t, "sh", "-c", `trap "" HUP; sleep 30 & echo $! > member.tmp && mv member.tmp member; echo leader done`)
	p := r.start(t, false)
	member := readPid(t, r.path("member"))
	child := readJSON[Child](t, filepath.Join(r.dir, ChildFile))
	eventually(t, "the leader to end", func() bool {
		n, err := members(child.PGID, "")
		return err == nil && n == 1
	})
	time.Sleep(200 * time.Millisecond) // several 50 ms censuses
	if exists(filepath.Join(r.dir, EndFile)) {
		t.Fatal("end.json was written while a member lives")
	}
	killPid(t, member)
	if code := p.exit(t); code != 0 {
		t.Fatalf("shim exit %d, want 0", code)
	}
	end := readJSON[End](t, filepath.Join(r.dir, EndFile))
	if end.Code == nil || *end.Code != 0 || end.Stopped {
		t.Fatalf("end.json %+v, want code 0 and no stop", end)
	}
	if !strings.Contains(logText(t, r), "leader done") {
		t.Fatal("the leader's output is not in the log")
	}
}

func TestLeaderDeadWhenShimDies(t *testing.T) {
	r := newRun(t, "sh", "-c", `trap "" HUP; sleep 30 & echo $! > member.tmp && mv member.tmp member`)
	p := r.start(t, false)
	member := readPid(t, r.path("member"))
	t.Cleanup(func() { killPid(t, member) })
	child := readJSON[Child](t, filepath.Join(r.dir, ChildFile))
	eventually(t, "the leader to end", func() bool {
		n, err := members(child.PGID, "")
		return err == nil && n == 1
	})
	p.kill(t)
	time.Sleep(200 * time.Millisecond) // the hangup
	if !alive(member) {
		t.Fatal("the member that ignores SIGHUP did not survive the shim")
	}
	if n, err := members(child.PGID, ""); err != nil || n != 1 {
		t.Fatalf("the group census says %d (%v), want the one member", n, err)
	}
	if exists(filepath.Join(r.dir, EndFile)) {
		t.Fatal("end.json was written while a member lives")
	}
	killPid(t, member)
	groupEmpty(t, child.PGID)
}

func TestMembersThatIgnoreOrHandleHangup(t *testing.T) {
	r := newRun(t, "sh", "-c", `(trap "" HUP; exec sleep 30) & echo $! > member.tmp && mv member.tmp member
trap "echo hup > hangup" HUP
while :; do sleep 0.05; done`)
	p := r.start(t, false)
	member := readPid(t, r.path("member"))
	t.Cleanup(func() { killPid(t, member) })
	child := readJSON[Child](t, filepath.Join(r.dir, ChildFile))
	t.Cleanup(func() { killPid(t, child.PID) })
	time.Sleep(100 * time.Millisecond) // the leader's trap is set
	p.kill(t)
	eventually(t, "the leader to handle the hangup", func() bool { return exists(r.path("hangup")) })
	time.Sleep(100 * time.Millisecond)
	if !alive(child.PID) || !alive(member) {
		t.Fatalf("leader alive %v, member alive %v: both should survive the hangup", alive(child.PID), alive(member))
	}
	killPid(t, child.PID)
	killPid(t, member)
	groupEmpty(t, child.PGID)
}

func TestChildHasDefaultSignalDispositions(t *testing.T) {
	r := newRun(t, "sleep", "30")
	// The shim starts with SIGHUP, SIGINT and SIGTERM ignored, as under nohup.
	p := r.start(t, false, "/bin/sh", "-c", `trap "" HUP INT TERM; exec "$0"`)
	child := readJSON[Child](t, waitPath(t, filepath.Join(r.dir, ChildFile)))
	t.Cleanup(func() { killPid(t, child.PID) })
	eventually(t, "the gate to exec sleep", func() bool { return ps(t, child.PID, "comm") == "sleep" })
	ignored, blocked := dispositions(t, child.PID)
	for _, sig := range []unix.Signal{unix.SIGHUP, unix.SIGINT, unix.SIGTERM} {
		if bit := uint64(1) << (sig - 1); ignored&bit != 0 || blocked&bit != 0 {
			t.Errorf("%s is ignored (%v) or blocked (%v) in the command", unix.SignalName(sig), ignored&bit != 0, blocked&bit != 0)
		}
	}
	killPid(t, child.PID)
	if code := p.exit(t); code != 0 {
		t.Fatalf("shim exit %d, want 0", code)
	}
	if end := readJSON[End](t, filepath.Join(r.dir, EndFile)); end.Signal != "SIGKILL" {
		t.Fatalf("end.json %+v, want SIGKILL", end)
	}
}

func waitPath(t *testing.T, path string) string {
	t.Helper()
	eventually(t, path, func() bool { return exists(path) })
	return path
}

// ps reads one field of pid with ps, in the C locale.
func ps(t *testing.T, pid int, field string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), bound)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ps", "-o", field+"=", "-p", strconv.Itoa(pid))
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, _ := cmd.Output() // an ended process prints nothing
	return filepath.Base(strings.TrimSpace(string(out)))
}

// TestServerGetsOnlyTheTerminal: the server holds no descriptor above 2,
// neither the gate pipe nor one the shim inherited.
func TestServerGetsOnlyTheTerminal(t *testing.T) {
	r := newRun(t, os.Args[0])
	r.spec.Env = append(r.spec.Env, testRole+"=fds")
	extra, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer extra.Close()
	r.extra = []*os.File{extra, extra, extra} // 3 is the gate pipe's place
	if code := r.start(t, false).exit(t); code != 0 {
		t.Fatalf("shim exit %d, want 0", code)
	}
	if text := logText(t, r); !strings.Contains(text, "descriptors []") {
		t.Fatalf("log %q, want no descriptor above 2", text)
	}
}

func TestExitBySignalWithoutName(t *testing.T) {
	if code, signal := exitRecord(core.Exit{Code: 128 + 40, Signal: 40}); code != nil || signal != "SIG40" {
		t.Fatalf("exitRecord = %v, %q, want SIG40", code, signal)
	}
}

// eioTerminal reads what is sent on out, and fails with EIO, as a
// terminal no process holds open, while nothing is.
type eioTerminal struct{ out chan string }

func (r eioTerminal) Read(p []byte) (int, error) {
	select {
	case s := <-r.out:
		return copy(p, s), nil
	default:
		return 0, &os.PathError{Op: "read", Path: "ptmx", Err: syscall.EIO}
	}
}

// TestDrainOutlastsEIOUntilEnd: before s11 an EIO does not end the drain,
// so output written after the terminal was reopened is logged; at s11 it
// ends.
func TestDrainOutlastsEIOUntilEnd(t *testing.T) {
	dir := t.TempDir()
	w, err := seglog.Open(dir, "web", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	term := eioTerminal{out: make(chan string, 2)}
	term.out <- "before "
	sess := newSession()
	final, done := make(chan struct{}), make(chan struct{})
	go drain(term, w, sess, final, done)
	time.Sleep(50 * time.Millisecond) // EIO after EIO
	term.out <- "after"
	eventually(t, "the output after EIO", func() bool {
		sess.mu.Lock()
		defer sess.mu.Unlock()
		return sess.mark.Off == int64(len("before after"))
	})
	close(final)
	select {
	case <-done:
	case <-time.After(bound):
		t.Fatal("the drain did not end at s11")
	}
	data, err := os.ReadFile(seglog.SegmentPath(dir, "web", 1))
	if err != nil || string(data) != "before after" {
		t.Fatalf("log %q (%v)", data, err)
	}
}

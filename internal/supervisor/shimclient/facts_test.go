package shimclient

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/supervisor/runview"
)

func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestStage(t *testing.T) {
	root, shims := newShims(t)
	spec := newSpec(root, "boot", "true")
	spec.Env = []string{"A=1", "B=2", "A=3"}
	st, err := Stage(shims, spec)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(st.Dir) != ".new-"+spec.ID {
		t.Fatalf("staged at %s", st.Dir)
	}
	if TestLock(filepath.Join(st.Dir, shim.LockFile)) != runview.LockHeld {
		t.Fatal("the staged lock is not held")
	}
	fi, err := os.Stat(filepath.Join(st.Dir, shim.SpecFile))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("spec.json %v (%v), want mode 0600", fi, err)
	}
	if err := st.Publish(); err != nil {
		t.Fatal(err)
	}
	got, err := ReadSpec(filepath.Join(shims, spec.ID))
	if err != nil || !slices.Equal(got.Env, []string{"B=2", "A=3"}) {
		t.Fatalf("published spec env %q (%v), want each name once with its last value", got.Env, err)
	}
	st.Discard()
	if TestLock(filepath.Join(shims, spec.ID, shim.LockFile)) != runview.LockFree {
		t.Fatal("the lock is held after its file was closed")
	}

	cut, err := Stage(shims, newSpec(root, "boot", "true"))
	if err != nil {
		t.Fatal(err)
	}
	cut.Discard()
	if exists(cut.Dir) {
		t.Fatal("a discarded staging directory is left")
	}
}

func TestStageRefusesLongSocketPath(t *testing.T) {
	root, _ := newShims(t)
	shims := filepath.Join(root, strings.Repeat("s", 120))
	if _, err := Stage(shims, newSpec(root, "boot", "true")); err == nil || !strings.Contains(err.Error(), "socket path") {
		t.Fatalf("err %v, want the socket path's limit", err)
	}
	if exists(shims) {
		t.Fatal("a start refused for its socket path made its directory")
	}
}

// run makes a visible run directory with spec.json, a free lock and the
// files named, written as given.
func run(t *testing.T, shims string, spec shim.Spec, files map[string]any) string {
	t.Helper()
	dir := filepath.Join(shims, spec.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeJSON(t, filepath.Join(dir, shim.SpecFile), spec)
	if err := os.WriteFile(filepath.Join(dir, shim.LockFile), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, v := range files {
		if raw, ok := v.(string); ok {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			continue
		}
		writeJSON(t, filepath.Join(dir, name), v)
	}
	return dir
}

func TestSweepAndInventory(t *testing.T) {
	root, shims := newShims(t)
	keep := run(t, shims, newSpec(root, "boot", "true"), nil)
	settled := run(t, shims, newSpec(root, "boot", "true"), map[string]any{SettledFile: ""})
	unread := run(t, shims, newSpec(root, "boot", "true"), map[string]any{shim.SpecFile: "{"})
	for _, name := range []string{".new-0123456789abcdef", ".trash-0123456789abcdef"} {
		if err := os.Mkdir(filepath.Join(shims, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := Sweep(shims); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(shims)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	want := []string{filepath.Base(keep), filepath.Base(unread)}
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Fatalf("after the sweep %q, want %q (settled %s removed)", names, want, filepath.Base(settled))
	}
	found, err := Inventory(shims)
	if err != nil || len(found) != 2 {
		t.Fatalf("inventory %+v (%v)", found, err)
	}
	for _, e := range found {
		f := e.Found()
		if wantOK := e.ID == filepath.Base(keep); f.SpecOK != wantOK || wantOK && (f.Server != "web" || f.Port != 3000) {
			t.Errorf("inventory entry %+v", f)
		}
	}
	if found, err := Inventory(filepath.Join(root, "none")); err != nil || found != nil {
		t.Fatalf("inventory of no shims directory %+v (%v)", found, err)
	}
}

func TestCreateOnce(t *testing.T) {
	_, shims := newShims(t)
	dir := filepath.Join(shims, "run")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i, want := range []bool{true, false} {
		if created, err := CreateSettled(dir); err != nil || created != want {
			t.Fatalf("settled #%d: created %v (%v), want %v", i, created, err, want)
		}
	}
	Remove(shims, "run")
	if exists(dir) || exists(filepath.Join(shims, ".trash-run")) {
		t.Fatal("a removed run directory is left")
	}
}

// startGroup starts sleep as the leader of a new group; on cleanup it is
// killed and reaped.
func startGroup(t *testing.T) (pid int, start string, stop func()) {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	stop = func() {
		if !stopped {
			stopped = true
			_ = cmd.Process.Kill() // the process this test started
			_ = cmd.Wait()         // reaped: the group is gone
		}
	}
	t.Cleanup(stop)
	start, _, err := shim.ProcState(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid, start, stop
}

// TestProbeRows reads each row of classify (design section 6.2) from real
// files, locks and processes.
func TestProbeRows(t *testing.T) {
	root, shims := newShims(t)
	code := 3
	end := shim.End{Code: &code, UptimeMs: 61_000}
	pid, start, stop := startGroup(t)
	live := shim.Child{PID: pid, Start: start, PGID: pid}
	reused := shim.Child{PID: pid, Start: start + "0", PGID: pid}
	spec := func() shim.Spec { return newSpec(root, "boot", "true") }
	cases := []struct {
		name  string
		files map[string]any
		boot  string
		want  runview.Result
	}{
		{"C1 never ran", nil, "boot", runview.Result{Verdict: runview.VEnded, End: runview.NeverRan}},
		{"C2 exited", map[string]any{shim.ChildFile: live, shim.EndFile: end}, "boot", runview.Result{Verdict: runview.VEnded, End: runview.ExitedRun, Code: 3, Known: true}},
		{"C3 rebooted", map[string]any{shim.ChildFile: live}, "other", runview.Result{Verdict: runview.VEnded, End: runview.Rebooted}},
		{"C3 boot unread", map[string]any{shim.ChildFile: live}, "", runview.Result{Verdict: runview.VRecorded, Why: runview.WhyUnreadable}},
		{"C4 survivors", map[string]any{shim.ChildFile: live}, "boot", runview.Result{Verdict: runview.VRecorded, Why: runview.WhySurvivors}},
		{"C4 id reused", map[string]any{shim.ChildFile: reused}, "boot", runview.Result{Verdict: runview.VEnded, End: runview.Lost}},
		{"C6 child unreadable", map[string]any{shim.ChildFile: "{"}, "boot", runview.Result{Verdict: runview.VRecorded, Why: runview.WhyUnreadable}},
		{"C6 end unreadable", map[string]any{shim.ChildFile: live, shim.EndFile: `{"at":"2026-12-02T00:00:00Z"}`}, "boot", runview.Result{Verdict: runview.VRecorded, Why: runview.WhyUnreadable}},
		{"C6 spec unreadable", map[string]any{shim.SpecFile: "{"}, "boot", runview.Result{Verdict: runview.VRecorded, Why: runview.WhyUnreadable}},
		{"settled", map[string]any{SettledFile: ""}, "boot", runview.Result{Verdict: runview.VSettled}},
	}
	for _, tc := range cases {
		dir := run(t, shims, spec(), tc.files)
		in, _ := Probe(dir, tc.boot)
		if got := runview.Classify(in); got != tc.want {
			t.Errorf("%s: %+v from %+v, want %+v", tc.name, got, in, tc.want)
		}
	}
	// T2 reads the leader's run time from end.json: it decides a new
	// round of restarts.
	exited := run(t, shims, spec(), map[string]any{shim.ChildFile: live, shim.EndFile: end})
	if in := probeIn(exited, "boot"); in.EndUptimeMs != 61_000 {
		t.Errorf("uptime %d ms from end.json, want 61000", in.EndUptimeMs)
	}
	survivors, err := Survivors(live)
	if err != nil || !slices.Equal(survivors, []int{pid}) {
		t.Fatalf("survivors %v (%v), want [%d]", survivors, err, pid)
	}

	// C4 with the group gone, and C5 and C6 by the lock.
	stop()
	dir := run(t, shims, spec(), map[string]any{shim.ChildFile: live})
	if got := runview.Classify(probeIn(dir, "boot")); got != (runview.Result{Verdict: runview.VEnded, End: runview.Lost}) {
		t.Errorf("C4 empty: %+v", got)
	}
	lock, err := os.OpenFile(filepath.Join(dir, shim.LockFile), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if in := probeIn(dir, "boot"); in.Lock != runview.LockHeld || !in.FilesOK || in.Child {
		t.Errorf("C5: %+v, want the lock held and no shim fact read", in)
	}
	if err := os.Remove(filepath.Join(dir, shim.LockFile)); err != nil {
		t.Fatal(err)
	}
	if got := runview.Classify(probeIn(dir, "boot")); got != (runview.Result{Verdict: runview.VRecorded, Why: runview.WhyUnreadable}) {
		t.Errorf("C6 no lock: %+v", got)
	}
}

func probeIn(dir, boot string) runview.Inputs {
	in, _ := Probe(dir, boot)
	return in
}

func TestExitCode(t *testing.T) {
	code := 0
	for _, tc := range []struct {
		code   *int
		signal string
		want   int
		ok     bool
	}{
		{&code, "", 0, true},
		{nil, "SIGTERM", 143, true},
		{nil, "SIG40", 168, true},
		{nil, "", 0, false},
		{nil, "SIGNOPE", 0, false},
	} {
		got, err := exitCode(tc.code, tc.signal)
		if got != tc.want || (err == nil) != tc.ok {
			t.Errorf("exitCode(%v, %q) = %d, %v", tc.code, tc.signal, got, err)
		}
	}
}

package explore

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// mutant is a planted defect the explorer must find: From, found once in
// File (relative to the module root), becomes To, and a search with
// Budget on Topo must report a violation starting with Want.
type mutant struct {
	Name, File, From, To string
	Budget, Topo, Want   string
}

// The first group plants defects in the shim core, classify and the fake;
// the second one per row of the contract with the lifecycle core (design
// section 4.4).
var mutants = []mutant{
	{"end.json before the drain", "internal/shim/core/core.go",
		"\t\t\ts.Phase = Ending\n\t\t\tout = append(out, Drain{})",
		"\t\t\ts.Phase, s.Writing = Ending, true\n\t\t\tout = append(out, WriteEnd{Exit: s.Exit, Stopped: s.LastSig > 0})",
		"0,1,0,0", "plain", "I16"},
	{"a live leader with its stamp counts as gone", "internal/supervisor/runview/classify.go",
		"\t\tif o.Leader.Start == childStart {\n\t\t\treturn MembersAlive",
		"\t\tif o.Leader.Start == childStart {\n\t\t\treturn MembersNone",
		"0,0,0,1", "plain", "I6"},
	{"a run with end.json never ran", "internal/supervisor/runview/classify.go",
		"return Result{Verdict: VEnded, End: ExitedRun, Code: in.EndCode, Known: true, Stopped: in.EndStopped} // C2",
		"return Result{Verdict: VEnded, End: NeverRan} // C2",
		"0,1,0,0", "plain", "C1"},
	{"C2 loses the exit code", "internal/supervisor/runview/classify.go",
		"return Result{Verdict: VEnded, End: ExitedRun, Code: in.EndCode, Known: true, Stopped: in.EndStopped} // C2",
		"return Result{Verdict: VEnded, End: ExitedRun, Stopped: in.EndStopped} // C2",
		"0,1,0,0", "plain", "C2"},
	{"a census error ends the run", "internal/supervisor/runview/classify.go",
		"\tcase o.Census < 0:\n\t\treturn MembersUnknown",
		"\tcase o.Census < 0:\n\t\treturn MembersNone",
		"0,1,1,1", "plain", "I6"},
	{"an unread boot id counts as a reboot", "internal/supervisor/runview/classify.go",
		"\tcase in.BootSpec == \"\" || in.BootNow == \"\":\n",
		"\tcase false:\n",
		"0,0,1,1", "plain", "C3"},
	{"the matcher reads banner and daemon lines only", "internal/shim/explore/actions_test.go",
		"\treturn log[start:]\n}",
		"\treturn slices.DeleteFunc(slices.Clone(log), func(e logEntry) bool { return e.Kind == logOutput })\n}",
		"0,0,0,0", "plain", "P1"},
	{"the spawn worker does not lock the run", "internal/shim/explore/actions_test.go",
		"Scope: t.Scope, Lock: []int{pid}})",
		"Scope: t.Scope})",
		"0,0,0,0", "plain", "I5"},

	{"Spawn: a run takes a name or port another run holds", "internal/supervisor/runview/daemon.go",
		"taken := slices.ContainsFunc(d.Runs, func(r Run) bool { return r.Server == e.Server || e.Port != 0 && r.Port == e.Port })",
		"taken := slices.ContainsFunc(d.Runs, func(r Run) bool { return false })",
		"1,0,0,0", "plain", "I8"},
	{"Cancel: a cancelled run still publishes", "internal/supervisor/runview/daemon.go",
		"\t\tif r.Kind == Reserved {\n\t\t\tr.Kind = Cancelled\n\t\t}",
		"\t\tif r.Kind == Reserved {\n\t\t\tr.Kind = Reserved\n\t\t}",
		"1,0,0,0", "plain", "Cancel"},
	{"CloseAdmission: a detach keeps admitting", "internal/supervisor/runview/daemon.go",
		"\tdefault:\n\t\td.Mode = Detaching",
		"\tdefault:\n\t\td.Mode = Serving",
		"1,0,0,0", "plain", "I20"},
	{"ExitApplied: settled without waiting for it", "internal/supervisor/runview/daemon.go",
		"\t\t\tr.settleAt(T2)\n\t\t\tout = append(out, RunEnded{l, r.Exit})",
		"\t\t\tr.settleAt(T3)\n\t\t\tout = append(out, RunEnded{l, r.Exit}, CreateSettled{l})",
		"0,1,0,0", "plain", "I14"},
	{"Held: a hello deadline proves the session", "internal/supervisor/runview/daemon.go",
		"return d.verdict(r, g.In, SessionSilent, out)",
		"return d.verdict(r, g.In, SessionProven, out)",
		"0,0,1,1", "plain", "C5"},
	{"SpawnFailed: a cancelled publication is not reported", "internal/supervisor/runview/daemon.go",
		"\t\tcase PublishCancelled:\n\t\t\tout = append(out, SpawnFailed{l, SpawnCancelled})",
		"\t\tcase PublishCancelled:",
		"1,0,0,0", "plain", "d4"},
	{"Signalled: an ack is not reported", "internal/supervisor/runview/daemon.go",
		"\t\treturn append(out, Signalled{r.lane(), e.Result})",
		"\t\treturn out",
		"1,1,0,0", "plain", "Signalled"},
	{"Ended: the stop that end.json records is dropped", "internal/supervisor/runview/daemon.go",
		"ev := Evidence{End: res.End, Code: res.Code, Known: res.Known, Stopped: res.Stopped}",
		"ev := Evidence{End: res.End, Code: res.Code, Known: res.Known}",
		"1,0,0,0", "plain", "C2"},
	{"Released: a run is released before settled exists", "internal/supervisor/runview/daemon.go",
		"\t\t\tr.Crash = e.Crash\n\t\t\tr.settleAt(T3)\n\t\t\tout = append(out, CreateSettled{l})",
		"\t\t\tr.Crash = e.Crash\n\t\t\tr.settleAt(T3)\n\t\t\tout = append(out, CreateSettled{l}, Released{l})",
		"0,1,0,0", "plain", "F4"},

	// One each for the signal ledger, the shim-side write cuts, P3 and
	// settled's durability.
	{"Ledger: the frame carries another signal than the core asked for", "internal/supervisor/runview/daemon.go",
		"SendSignal{Lane: r.lane(), Conn: p.Conn, N: r.Sig.N, Sig: r.Sig.Sig}",
		"SendSignal{Lane: r.lane(), Conn: p.Conn, N: r.Sig.N, Sig: core.SigKill}",
		"1,0,0,0", "plain", "I9"},
	{"Write cuts: an unread cgroup.events counts as empty", "internal/supervisor/runview/classify.go",
		"\t\tcase o.Unread:\n\t\t\treturn MembersUnknown\n",
		"",
		"0,0,1,1", "scope", "I6"},
	{"Settled: a failed create is never retried", "internal/supervisor/runview/daemon.go",
		"\tif r.Kind == Ended && r.T == T3Retry {\n\t\tout = append(out, Retry{t})\n\t}\n",
		"",
		"0,1,1,0", "plain", "P2"},

	// One per session finding of the third run view review, each removed
	// by construction, and the cross-run dependences I18 must find.
	{"Waits: a wait inside a classify attempt keeps the attempt's number", "internal/supervisor/runview/daemon.go",
		"\tr.Op++\n\tr.Session = s",
		"\tif _, ok := s.(Probing); ok {\n\t\tr.Op++\n\t}\n\tr.Session = s",
		"0,0,0,0", "plain", "I22"},
	{"Writes: connection effects wait in the run's lane", "internal/supervisor/runview/events.go",
		"func (CloseConn) isNow()          {}\nfunc (SendSignal) isNow()         {}\n",
		"",
		"1,0,1,0", "plain", "I9"},
	{"Status: an ack is spliced into the proven status", "internal/supervisor/runview/daemon.go",
		"\t\t\tr.Acked = max(r.Acked, e.N)",
		"\t\t\tr.Acked = max(r.Acked, e.N)\n\t\t\tr.Snap.LastSig = max(r.Snap.LastSig, e.N)",
		"1,0,0,0", "plain", "Held"},
	{"I18: a hello marks other proven runs as stopped with TERM", "internal/supervisor/runview/daemon.go",
		"\t\tr.Snap = st\n\t\treturn d.verdict(r, s.In, SessionProven, out)",
		"\t\tr.Snap = st\n\t\tfor i := range d.Runs {\n\t\t\tif d.Runs[i].Held() {\n\t\t\t\td.Runs[i].Snap.LastKind = core.SigTerm\n\t\t\t}\n\t\t}\n\t\treturn d.verdict(r, s.In, SessionProven, out)",
		"0,0,0,1", "two", "I18"},
	{"I18: a hello is taken only while no other run is held", "internal/supervisor/runview/daemon.go",
		"\tcase Greeting:\n\t\tif bad != SessionNone {",
		"\tcase Greeting:\n\t\tif bad != SessionNone || slices.ContainsFunc(d.Runs, func(o Run) bool { return o.Held() }) {",
		"0,0,0,1", "two", "I18"},

	// One per finding of the fourth run view review, and the kill
	// ledger's comparison of Signalled with the kill's result.
	{"Settled: a settlement retry keeps the failed wait's number", "internal/supervisor/runview/daemon.go",
		"\tr.T = t\n\tr.enter(Idle{})",
		"\tr.T = t",
		"0,1,1,0", "plain", "I22"},
	{"Launched: an unanswered hello ends the start before its timeout", "internal/supervisor/runview/daemon.go",
		"\t\tcase greeting && r.Kind == Launched:\n\t\t\tr.enter(Idle{})\n\t\t\treturn append(out, CloseConn{r.lane(), g.Conn})",
		"\t\tcase greeting && r.Kind == Launched:\n\t\t\treturn d.probe(r, out)",
		"0,0,1,0", "plain", "d4"},
	{"I18: the inventory reports a port that depends on the other runs", "internal/supervisor/runview/daemon.go",
		"Port: r.Port, Record: r.Record, Why: why})\n\t\tout = d.probe(r, out)",
		"Port: r.Port + len(d.Runs) - 1, Record: r.Record, Why: why})\n\t\tout = d.probe(r, out)",
		"0,0,0,1", "two", "I18"},
	{"I22: a late event of a released run changes the others", "internal/supervisor/runview/daemon.go",
		"\tif r == nil {\n\t\treturn out\n\t}\n\tif r.stale(ev) {",
		"\tif r == nil {\n\t\tfor i := range d.Runs {\n\t\t\td.Runs[i].Why = WhyVersion\n\t\t}\n\t\treturn out\n\t}\n\tif r.stale(ev) {",
		"0,1,0,0", "two", "I22"},
	{"Signalled: an ack's result is reported as delivered", "internal/supervisor/runview/daemon.go",
		"\t\treturn append(out, Signalled{r.lane(), e.Result})",
		"\t\treturn append(out, Signalled{r.lane(), core.Delivered})",
		"1,1,0,0", "plain", "Signalled"},
}

// TestMutants plants each mutant through a build overlay, which leaves
// the files alone, and runs its search as a child process, one at a time,
// killed past rssCap. It runs only with SHIM_MUTANTS=1; SHIM_MUTANT keeps
// the mutants whose name contains it.
func TestMutants(t *testing.T) {
	if os.Getenv("SHIM_MUTANTS") != "1" {
		t.Skip("set SHIM_MUTANTS=1")
	}
	out, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Dir(strings.TrimSpace(string(out)))
	killed, n := 0, 0
	for _, m := range mutants {
		if !strings.Contains(m.Name, os.Getenv("SHIM_MUTANT")) {
			continue
		}
		n++
		if v := runMutant(t, root, m); v != "" {
			killed++
			t.Logf("killed: %s: %s", m.Name, v)
		} else {
			t.Errorf("survived: %s", m.Name)
		}
	}
	t.Logf("%d of %d mutants killed", killed, n)
}

const rssCap = 2 << 20 // KB

// runMutant returns the violation the search reports, or "" if it reports
// none matching m.Want.
func runMutant(t *testing.T, root string, m mutant) string {
	src, err := os.ReadFile(filepath.Join(root, m.File))
	if err != nil {
		t.Fatal(err)
	}
	if n := bytes.Count(src, []byte(m.From)); n != 1 {
		t.Fatalf("%s: %q occurs %d times in %s", m.Name, m.From, n, m.File)
	}
	dir := t.TempDir()
	mutated := filepath.Join(dir, filepath.Base(m.File))
	if err := os.WriteFile(mutated, bytes.Replace(src, []byte(m.From), []byte(m.To), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	ov, _ := json.Marshal(map[string]map[string]string{"Replace": {filepath.Join(root, m.File): mutated}})
	overlay := filepath.Join(dir, "overlay.json")
	if err := os.WriteFile(overlay, ov, 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "explore.test")
	build := exec.Command("go", "test", "-overlay", overlay, "-c", "-o", bin, "./internal/shim/explore")
	build.Dir = root
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%s: build: %v\n%s", m.Name, err, b)
	}
	var buf bytes.Buffer
	cmd := exec.Command(bin, "-test.run", "^TestExplore$")
	cmd.Env = append(os.Environ(), "SHIM_EXPLORE_BUDGET="+m.Budget, "SHIM_EXPLORE_TOPO="+m.Topo, "SHIM_EXPLORE_MEM=1024")
	cmd.Stdout, cmd.Stderr = &buf, &buf
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait() // a found violation fails the search: the output tells
		close(done)
	}()
	deadline := time.After(10 * time.Minute)
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-done:
			for _, line := range strings.Split(buf.String(), "\n") {
				if i := strings.Index(line, ": "+m.Want); i >= 0 {
					return strings.TrimSpace(line[i+2:])
				}
			}
			t.Logf("%s:\n%s", m.Name, buf.String())
			return ""
		case <-deadline:
			_ = cmd.Process.Kill() // the search overran; it counts as survived
			<-done
			return ""
		case <-tick.C:
			rss, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(cmd.Process.Pid)).Output()
			if n, _ := strconv.Atoi(strings.TrimSpace(string(rss))); err == nil && n > rssCap {
				_ = cmd.Process.Kill() // past the memory cap; it counts as survived
				<-done
				return ""
			}
		}
	}
}

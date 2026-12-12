package shimclient

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/shim/core"
	"github.com/padmk/portside/internal/shim/proto"
	"github.com/padmk/portside/internal/shim/seglog"
	"github.com/padmk/portside/internal/supervisor/runview"
)

// TestSessionSignalAndEnd: a real shim answers the hello with its whole
// state, acks a numbered signal, ends the connection when it retires, and
// the probe then reads its end.json as a stopped exit.
func TestSessionSignalAndEnd(t *testing.T) {
	root, shims := newShims(t)
	spec := newSpec(root, "boot", "sleep", "30")
	r := launch(t, shims, spec)
	c := dialHello(t, r, core.Proto)
	st := next[Status](t, c)
	if st.Proto != core.Proto || st.ID != spec.ID || st.Phase != core.Running || st.PGID <= 0 || st.HasExit {
		t.Fatalf("hello's reply %+v", st)
	}
	if in, _ := Probe(r.dir, "boot"); in.Lock != runview.LockHeld || !in.FilesOK {
		t.Fatalf("probe of a live shim %+v, want the lock held and the files read", in)
	}
	if err := c.Signal(1, core.SigTerm); err != nil {
		t.Fatal(err)
	}
	if ack := next[Ack](t, c); ack != (Ack{N: 1, Result: core.Delivered}) {
		t.Fatalf("ack %+v, want request 1 delivered", ack)
	}
	_ = untilEOF(t, c)
	if code := r.exit(t); code != 0 {
		t.Fatalf("shim exit %d, want 0", code)
	}
	in, f := Probe(r.dir, "boot")
	res := runview.Classify(in)
	if want := (runview.Result{Verdict: runview.VEnded, End: runview.ExitedRun, Code: 128 + 15, Known: true, Stopped: true}); res != want {
		t.Fatalf("classify %+v from %+v, want %+v", res, in, want)
	}
	if f.Child == nil || f.Child.PGID != st.PGID || f.End == nil {
		t.Fatalf("facts %+v, want child.json of group %d and end.json", f, st.PGID)
	}
}

// TestHelloOfAnotherLevel: a shim answers a hello of another level with
// the error code "version", and the client reads it as such.
func TestHelloOfAnotherLevel(t *testing.T) {
	root, shims := newShims(t)
	r := launch(t, shims, newSpec(root, "boot", "sleep", "30"))
	c := dialHello(t, r, core.Proto+1)
	if e := next[Error](t, c); !e.Version() {
		t.Fatalf("reply %+v, want the version error", e)
	}
}

// TestPeerOfAnotherUser: a socket served by another uid than the one
// expected is refused, and the shim's own user is accepted.
func TestPeerOfAnotherUser(t *testing.T) {
	root, shims := newShims(t)
	r := launch(t, shims, newSpec(root, "boot", "sleep", "30"))
	_ = next[Status](t, dialHello(t, r, core.Proto)) // the socket is up
	sock := filepath.Join(r.dir, shim.SockFile)
	if c, err := dial(t.Context(), sock, os.Getuid()+1); err == nil {
		_ = c.Close()
		t.Fatal("a peer of another uid was accepted")
	}
}

// TestInputAndResize: input reaches the server's terminal after the
// resize sent before it.
func TestInputAndResize(t *testing.T) {
	root, shims := newShims(t)
	spec := newSpec(root, "boot", "sh", "-c", `read l; stty size; echo "got $l"`)
	r := launch(t, shims, spec)
	c := dialHello(t, r, core.Proto)
	_ = next[Status](t, c)
	if err := c.Resize(100, 30); err != nil {
		t.Fatal(err)
	}
	if err := c.Input([]byte("hi\n")); err != nil {
		t.Fatal(err)
	}
	_ = untilEOF(t, c)
	r.exit(t)
	data, err := os.ReadFile(seglog.SegmentPath(spec.LogDir, spec.Server, 1))
	if err != nil {
		t.Fatal(err)
	}
	if text := string(data); !strings.Contains(text, "30 100") || !strings.Contains(text, "got hi") {
		t.Fatalf("log %q, want the new size and the input", text)
	}
}

// TestShimRefusesSpec: a shim that refuses its spec ends before child.json;
// the probe reads a run that never ran, and shim.log gives the reason.
func TestShimRefusesSpec(t *testing.T) {
	root, shims := newShims(t)
	spec := newSpec(root, "boot", "sleep", "30")
	spec.Dir = filepath.Join(root, "missing")
	r := launch(t, shims, spec)
	if code := r.exit(t); code != 2 {
		t.Fatalf("shim exit %d, want 2", code)
	}
	in, _ := Probe(r.dir, "boot")
	if res := runview.Classify(in); res.Verdict != runview.VEnded || res.End != runview.NeverRan {
		t.Fatalf("classify %+v, want never ran", res)
	}
	if log, _ := os.ReadFile(filepath.Join(r.dir, ShimLogFile)); !strings.Contains(string(log), "working directory") {
		t.Fatalf("shim.log %q, want the working directory's error", log)
	}
	if hint, err := ReadHint(r.dir); err != nil || hint.PID <= 0 || hint.Start == "" {
		t.Fatalf("shim.json %+v (%v), want the shim's pid and start", hint, err)
	}
}

func TestDecodeStatus(t *testing.T) {
	code := 3
	cases := []struct {
		name string
		in   proto.StatusMsg
		want core.Exit
		bad  bool
	}{
		{"code", proto.StatusMsg{Proto: core.Proto, Phase: "exited", Exit: &proto.Exit{Code: &code}}, core.Exit{Code: 3}, false},
		{"signal", proto.StatusMsg{Proto: core.Proto, Phase: "exited", Exit: &proto.Exit{Signal: "SIGKILL"}}, core.Exit{Code: 137, Signal: 9}, false},
		{"unnamed signal", proto.StatusMsg{Proto: core.Proto, Phase: "exited", Exit: &proto.Exit{Signal: "SIG40"}}, core.Exit{Code: 168, Signal: 40}, false},
		{"no exit", proto.StatusMsg{Proto: core.Proto, Phase: "exited", Exit: &proto.Exit{}}, core.Exit{}, true},
		{"unknown phase", proto.StatusMsg{Proto: core.Proto, Phase: "gone"}, core.Exit{}, true},
		{"another level", proto.StatusMsg{Proto: core.Proto + 1, Phase: "gone"}, core.Exit{}, false},
	}
	for _, tc := range cases {
		st, err := decodeStatus(tc.in)
		if (err != nil) != tc.bad || st.Exit != tc.want {
			t.Errorf("%s: %+v, %v", tc.name, st, err)
		}
	}
}

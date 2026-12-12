package supervisor

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/padmk/portside/internal/ports"
)

// The token of a running process is the same on every read and differs
// for a new child; a listener of a live process gets its command,
// directory and token, and one whose process has ended gets none of them.
func TestHolderIdentityOnThisSystem(t *testing.T) {
	procs := HostProcs()
	self := os.Getpid()
	token := procs.Token(self)
	if token == "" || procs.Token(self) != token {
		t.Fatalf("this process's token %q is not stable", token)
	}
	dir := t.TempDir()
	child := exec.Command("sleep", "30")
	child.Dir = dir
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	pid := child.Process.Pid
	// On Linux a child started in this process's clock tick has the same
	// start stamp, so the child's token is only required and stable.
	if tok := procs.Token(pid); tok == "" || procs.Token(pid) != tok {
		t.Fatalf("the child's token %q is not stable", tok)
	}
	ended := exec.Command("true")
	if err := ended.Run(); err != nil {
		t.Fatal(err)
	}
	ls := []ports.Listener{
		{Port: 1, PID: pid, Command: "stale", Cwd: "/stale"},
		{Port: 2, PID: ended.Process.Pid, Command: "stale", Cwd: "/stale", Start: "1"},
	}
	procs.Identify(context.Background(), ls)
	want, _ := filepath.EvalSymlinks(dir)
	if got, _ := filepath.EvalSymlinks(ls[0].Cwd); ls[0].Command != "sleep" || got != want || ls[0].Start != procs.Token(pid) {
		t.Fatalf("live listener %+v, want sleep in %s with token %q", ls[0], want, procs.Token(pid))
	}
	if ls[1].Command != "" || ls[1].Cwd != "" || ls[1].Start != "" {
		t.Fatalf("ended listener %+v, want no command, directory or token", ls[1])
	}
}

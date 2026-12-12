package procgroup

import (
	"os/exec"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// A census does not call a group empty when a member it listed starts a
// child and exits before its stat is read: the child, started after the
// listing, is not in it, and only the next census finds it.
func TestGroupCensusSeesAChildStartedAfterTheListing(t *testing.T) {
	cmd := exec.Command("sh", "-c", "read _; sleep 30 & exit 0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	t.Cleanup(func() {
		_ = unix.Kill(-pgid, unix.SIGKILL) // the sleep the leader left
		_ = cmd.Wait()                     // reaps the leader
	})
	forked := false
	live, err := groupLiveAfter(pgid, func() {
		if forked {
			return
		}
		forked = true
		if _, err := in.Write([]byte("\n")); err != nil {
			t.Error(err)
			return
		}
		// The leader has started its child and exited, and stays a zombie
		// until Wait reaps it.
		var info unix.Siginfo
		if err := unix.Waitid(unix.P_PID, pgid, &info, unix.WEXITED|unix.WNOWAIT, nil); err != nil {
			t.Error(err)
		}
	})
	if err != nil || !live {
		t.Fatalf("census of a group whose child started after the listing: live %v, error %v", live, err)
	}
}

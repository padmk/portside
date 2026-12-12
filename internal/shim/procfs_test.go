package shim

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/padmk/portside/internal/procgroup"
)

func TestScopeTexts(t *testing.T) {
	text := "12:pids:/legacy\n0::/user.slice/user-501.slice/user@501.service/app.slice/" + scopeUnit("0123456789abcdef") + "\n"
	path, err := cgroupPath(text)
	if err != nil || path != "/user.slice/user-501.slice/user@501.service/app.slice/portside-shim-0123456789abcdef.scope" {
		t.Fatalf("cgroupPath = %q, %v", path, err)
	}
	if _, err := cgroupPath("12:pids:/legacy\n"); err == nil {
		t.Fatal("a text without the unified hierarchy has a path")
	}
	if !inService(text) || inService("0::/user.slice/session-2.scope\n") {
		t.Fatal("inService tells a service from a session wrongly")
	}
	if !inService("1:name=systemd:/system.slice/cron.service\n") || inService("1:name=systemd:/user.slice/session-2.scope\n") {
		t.Fatal("inService misreads a host without the unified hierarchy")
	}
	if pids, err := parsePids("12\n345\n"); err != nil || !slices.Equal(pids, []int{12, 345}) {
		t.Fatalf("parsePids = %v, %v", pids, err)
	}
	if _, err := parsePids("12\nx\n"); err == nil {
		t.Fatal("a malformed cgroup.procs was read")
	}
}

// fakeProc is a /proc and cgroup tree: the scope s holds procs, and every
// pid of stats has a stat line with its state and group.
func fakeProc(procs string, stats map[int][2]string) procFS {
	files := map[string]string{cgroupRoot + "/s/cgroup.procs": procs}
	names := []string{"self"}
	for pid, st := range stats {
		names = append(names, fmt.Sprint(pid))
		files[fmt.Sprintf("/proc/%d/stat", pid)] = fmt.Sprintf("%d (a) b) %s 1 %s %s", pid, st[0], st[1], st[1]) + strings.Repeat(" 0", 20)
	}
	return procFS{
		self: 1,
		ProcFS: procgroup.ProcFS{
			ReadFile: func(name string) ([]byte, error) {
				if text, ok := files[name]; ok {
					return []byte(text), nil
				}
				return nil, os.ErrNotExist
			},
			ReadDir: func(string, int) ([]string, error) { return names, nil },
		},
	}
}

// TestCensusCountsLiveMembers: a scope's census is its one listing, a
// listed pid counting whatever its stat says by now; the group census
// leaves out only the ended leader, not a member that reads Z because its
// main thread ended while others run.
func TestCensusCountsLiveMembers(t *testing.T) {
	scope := fakeProc("1\n100\n101\n", map[int][2]string{100: {"Z", "100"}}) // 101 ended after the listing
	if n, err := scope.members(100, "/s"); n != 2 || err != nil {
		t.Fatalf("scope census = %d, %v, want 2", n, err)
	}
	group := fakeProc("", map[int][2]string{100: {"Z", "100"}, 101: {"Z", "100"}, 102: {"S", "7"}})
	if n, err := group.members(100, ""); n != 1 || err != nil {
		t.Fatalf("group census = %d, %v, want the threaded member alone", n, err)
	}
	leader := fakeProc("", map[int][2]string{100: {"Z", "100"}, 102: {"S", "7"}})
	if n, err := leader.members(100, ""); n != 0 || err != nil {
		t.Fatalf("group census = %d, %v, want 0 with only the ended leader", n, err)
	}
}

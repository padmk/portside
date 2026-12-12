package procgroup

import (
	"errors"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// ProcFS reads one machine's /proc for the Linux census: Proc in
// process_linux.go is this machine's, tests give fakes. It has no build
// tag, so those tests run on every platform.
type ProcFS struct {
	ReadFile func(name string) ([]byte, error)
	ReadDir  func(name string, n int) ([]string, error) // at most n names
	listed   func()                                     // called after each listing of /proc, when set (tests)
}

// procScanLimit bounds the entries of /proc one census reads.
const procScanLimit = 1 << 17

// Stat reads pid's state and the fields from it on out of
// /proc/<pid>/stat (fields[0] is the state, fields[2] the group). The
// command field before them may hold spaces and parentheses, so they
// start after its last ")".
func (fs ProcFS) Stat(pid int) (state string, fields []string, err error) {
	data, err := fs.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return "", nil, err
	}
	text := string(data)
	fields = strings.Fields(text[strings.LastIndexByte(text, ')')+1:])
	if len(fields) < 3 {
		return "", nil, errors.New("short /proc stat")
	}
	return fields[0], fields, nil
}

// Members lists the live members of process group pgid, whose leader the
// caller started and keeps unreaped; an error means the census could not
// be taken ("cannot tell", never "empty").
//
// One census is not a snapshot, unlike Darwin's sysctl: a listed member
// can start a child and exit before its stat is read, and the child,
// started after the listing, is not in it. So the group is empty only
// when a second census, listed after the first ended, finds no member
// either: such a child was started before the first census read its
// parent, so it is in the second listing. A group whose members keep
// doing this, one listed member exiting after starting a child in each
// of the two censuses, still reads as empty.
func (fs ProcFS) Members(pgid int) ([]int, error) {
	for range 2 {
		if pids, err := fs.census(pgid); err != nil || len(pids) > 0 {
			return pids, err
		}
	}
	return nil, nil
}

// census is one census of group pgid. Only the leader is judged by its
// state, as it stays unreaped while its group is watched: any other
// member that reads Z may be one whose main thread ended while its other
// threads run, so it counts as live.
func (fs ProcFS) census(pgid int) ([]int, error) {
	names, err := fs.ReadDir("/proc", procScanLimit)
	if err != nil {
		return nil, err
	}
	if len(names) == procScanLimit {
		return nil, errors.New("too many processes to take a census of")
	}
	if fs.listed != nil {
		fs.listed()
	}
	want := strconv.Itoa(pgid)
	var pids []int
	for _, name := range names {
		pid, err := strconv.Atoi(name)
		if err != nil {
			continue
		}
		state, fields, err := fs.Stat(pid)
		switch {
		case errors.Is(err, os.ErrNotExist), errors.Is(err, unix.ESRCH):
			continue // exited between the listing and the read
		case errors.Is(err, os.ErrPermission):
			// Another account's process under hidepid: not one of the
			// group's, whose members all run as this user.
			continue
		case err != nil:
			return nil, err
		}
		if fields[2] == want && (pid != pgid || state != "Z" && state != "X") {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

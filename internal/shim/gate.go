package shim

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// Gate exit codes (design section 3.4): the gate pipe closed before its
// byte, and a command that could not be started.
const (
	gateClosed  = 125
	gateNoStart = 127
)

// GateMain is the hidden shim-gate command. Its contract is frozen, so any
// build at the installed path does the same: read one byte from
// descriptor 3, then exec argv in place (same pid, group and start stamp),
// resolving argv[0] with the PATH of its environment from its working
// directory, with no descriptor above 2. End of file exits 125; a failed
// exec prints the error and exits 127.
func GateMain(argv []string) int {
	gate := os.NewFile(3, "gate")
	var b [1]byte
	if n, _ := gate.Read(b[:]); n != 1 || len(argv) == 0 {
		return gateClosed
	}
	_ = gate.Close() // before the sweep, so no finalizer closes a reused 3
	err := closeOnExec()
	var path string
	if err == nil {
		path, err = lookPath(argv[0], os.Getenv("PATH"), ".")
	}
	if err == nil {
		err = syscall.Exec(path, argv, os.Environ())
	}
	fmt.Fprintf(os.Stderr, "%s: %v\n", argv[0], err)
	return gateNoStart
}

// closeOnExec marks every descriptor above 2 close-on-exec, any the shim
// inherited included, so the server gets the terminal and nothing else.
func closeOnExec() error {
	dir, err := os.Open(fdDir)
	if err != nil {
		return err
	}
	names, err := dir.Readdirnames(-1)
	_ = dir.Close() // read; its descriptor is among the names and gone now
	if err != nil {
		return err
	}
	for _, name := range names {
		fd, err := strconv.Atoi(name)
		if err != nil || fd <= 2 {
			continue
		}
		if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, unix.FD_CLOEXEC); err != nil && !errors.Is(err, unix.EBADF) {
			return err
		}
	}
	return nil
}

// lookPath resolves name as a shell would: a name with a slash as a path
// from dir, any other in the directories of pathList, relative entries
// from dir. Only an executable regular file counts.
func lookPath(name, pathList, dir string) (string, error) {
	if strings.Contains(name, "/") {
		return name, executable(resolve(dir, name))
	}
	for _, entry := range filepath.SplitList(pathList) {
		if entry == "" {
			entry = "."
		}
		p := filepath.Join(entry, name)
		if executable(resolve(dir, p)) == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s not found in PATH", name)
}

func resolve(dir, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(dir, p)
}

func executable(path string) error {
	st, err := os.Stat(path)
	switch {
	case err != nil:
		return err
	case !st.Mode().IsRegular():
		return errors.New(path + " is not a regular file")
	case st.Mode()&0o111 == 0:
		return errors.New(path + " is not executable")
	}
	return nil
}

// pathOf is the value of PATH in env, the first one as the gate's
// environment keeps it; s2 refuses an env that sets a name twice.
func pathOf(env []string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			return v
		}
	}
	return ""
}

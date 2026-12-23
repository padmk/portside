package daemon

import (
	"runtime"
	"syscall"
)

// raiseFileLimit lets servers open as many files as macOS allows one
// process. launchd gives the daemon 256, too few for a file watcher, while
// terminals and coding agents often raise theirs. Go raises the limit of its
// own process but hands children the original one until it is set here.
// systemd's limit stays: it is chosen for programs that use select.
func raiseFileLimit() {
	if runtime.GOOS != "darwin" {
		return
	}
	var lim syscall.Rlimit
	if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim) == nil {
		_ = syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lim)
	}
}

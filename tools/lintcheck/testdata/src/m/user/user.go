package user

import (
	"syscall"

	"m/internal/procgroup"
)

const all = -1

var X = 1

func group(pid int) {
	_ = syscall.Kill(-pid, syscall.SIGKILL)    // want `a kill with a negative pid`
	_ = syscall.Kill((-pid), syscall.SIGKILL)  // want `a kill with a negative pid`
	_ = syscall.Kill(all, syscall.SIGKILL)     // want `a kill with a negative pid`
	_ = syscall.Kill(pid, syscall.SIGKILL)     // one process: allowed
	_ = procgroup.Child{}                      // want `procgroup.Child is built only by procgroup.Of`
	_ = procgroup.Signal(procgroup.Child{}, 0) // want `procgroup.Child is built only by procgroup.Of`
}

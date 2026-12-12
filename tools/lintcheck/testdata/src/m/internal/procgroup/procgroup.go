package procgroup

import (
	"os"
	"syscall"
)

type Child struct{ pgid int }

func Of(p *os.Process) Child { return Child{pgid: p.Pid} }

func Signal(c Child, sig syscall.Signal) error { return syscall.Kill(-c.pgid, sig) }

func forged(pid int) Child { return Child{pgid: pid} } // want `procgroup.Child is built only by procgroup.Of`

func elsewhere(pid int) error { return syscall.Kill(-pid, syscall.SIGTERM) } // want `a kill with a negative pid`

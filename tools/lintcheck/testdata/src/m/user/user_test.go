package user

import "syscall"

func cleanup(pid int) { _ = syscall.Kill(-pid, syscall.SIGKILL) }

package shimclient

import (
	"golang.org/x/sys/unix"

	"github.com/padmk/portside/internal/procgroup"
	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/supervisor/runview"
)

// BootID is this boot's id, kern.bootsessionuuid.
func BootID() (string, error) { return unix.Sysctl("kern.bootsessionuuid") }

// groupObs reads the membership of a dead shim's group (row C4). macOS
// has no scope: kern.proc.pid for the leader, then kern.proc.pgrp, both
// without zombies.
func groupObs(child shim.Child) runview.GroupObs { return plainObs(child.PGID) }

// Survivors lists the live processes of a run whose shim is gone, for the
// "End" action of a Recorded{survivors} run.
func Survivors(child shim.Child) ([]int, error) { return procgroup.Members(child.PGID) }

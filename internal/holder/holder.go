// Package holder identifies and signals the process that holds a port,
// which the daemon may not have started. A port holder is named to
// clients by its pid and an identity token: the kernel's start stamp of
// the process at full precision, as the shim records a run's leader (shim.ProcState: microseconds since the epoch on
// macOS, clock ticks since boot with the boot id on Linux). Clients only
// echo the token back; the kill action signals the pid only while its
// token is still the one the client named.
package holder

import (
	"context"
	"syscall"

	"github.com/padmk/portside/internal/ports"
	"github.com/padmk/portside/internal/shim"
)

// Procs is what identifying and signalling a port holder asks of the
// system; tests replace it.
type Procs struct {
	// Token is the identity token of the live process pid, "" when no
	// live process has it.
	Token func(pid int) string
	// Command is pid's command name, "" when it cannot be read.
	Command func(pid int) string
	// Cwds is the working directory of each pid, where it can be read.
	Cwds func(ctx context.Context, pids []int) map[int]string
	// Hold holds the live process pid with its token, false when it is
	// gone: signals through it reach that process only.
	Hold func(pid int) (Held, string, bool)
}

// Held is a process held for a signal.
type Held interface {
	Signal(sig syscall.Signal) error
	Close()
}

// HostProcs is Procs on this machine.
func HostProcs() Procs {
	return Procs{
		Token:   processToken,
		Command: processCommand,
		Cwds:    ports.Cwds,
		Hold: func(pid int) (Held, string, bool) {
			fp, ok := openForeign(pid)
			if !ok {
				return nil, "", false
			}
			return &foreign{fp: fp}, fp.start, true
		},
	}
}

// processToken is the identity token of the live (not zombie) process pid,
// "" when there is none.
func processToken(pid int) string {
	start, zombie, err := shim.ProcState(pid)
	if err != nil || zombie {
		return ""
	}
	return start
}

// Identify sets each listener's Command, Cwd and Start (its token). Every
// field is read between two token reads of its pid; when they differ, or
// the process is gone, the listener keeps only its port, pid and
// addresses, so no client can name it for a kill or take another
// process's directory for it.
func (p Procs) Identify(ctx context.Context, ls []ports.Listener) {
	before := map[int]string{}
	var pids []int
	for _, l := range ls {
		if _, seen := before[l.PID]; seen || l.PID <= 0 {
			continue
		}
		before[l.PID] = p.Token(l.PID)
		if before[l.PID] != "" {
			pids = append(pids, l.PID)
		}
	}
	commands := map[int]string{}
	for _, pid := range pids {
		commands[pid] = p.Command(pid)
	}
	var cwds map[int]string
	if len(pids) > 0 {
		cwds = p.Cwds(ctx, pids)
	}
	same := map[int]bool{}
	for _, pid := range pids {
		same[pid] = p.Token(pid) == before[pid]
	}
	for i := range ls {
		pid := ls[i].PID
		if !same[pid] {
			ls[i].Command, ls[i].Cwd, ls[i].Start = "", "", ""
			continue
		}
		ls[i].Command, ls[i].Cwd, ls[i].Start = commands[pid], cwds[pid], before[pid]
	}
}

// IdentifyOne is Identify for one listener.
func (p Procs) IdentifyOne(ctx context.Context, l ports.Listener) ports.Listener {
	ls := []ports.Listener{l}
	p.Identify(ctx, ls)
	return ls[0]
}

// Open holds the live process pid while its token is token; false when
// the pid runs no process or another one. The process is held before its
// token is compared, so the one compared is the one held.
func (p Procs) Open(pid int, token string) (Held, bool) {
	if token == "" {
		return nil, false
	}
	h, got, ok := p.Hold(pid)
	if !ok {
		return nil, false
	}
	if got != token {
		h.Close()
		return nil, false
	}
	return h, true
}

// foreign is a process this daemon did not start, held while a kill action
// signals it: signals reach that process only, also once its pid belongs to
// another one (foreign_linux.go, foreign_darwin.go).
type foreign struct{ fp *foreignProcess }

// Signal sends sig to the held process while it runs.
func (f *foreign) Signal(sig syscall.Signal) error { return f.fp.signal(sig) }

// Close lets go of the process.
func (f *foreign) Close() { f.fp.close() }

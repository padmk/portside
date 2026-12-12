package supervisor

import (
	"fmt"
	"log"
	"os"
	"slices"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/supervisor/host"
	"github.com/padmk/portside/internal/supervisor/shimclient"
)

// Inventory is what a daemon's start reads of the run directories before
// it chooses any port or admits any start (design 6.4, step 5): the sweep
// of the shims directory, then every run directory's spec.json. It is
// local file I/O only.
type Inventory struct {
	shims   string
	entries []shimclient.Entry
	// err is why the shims directory could not be read.
	err error
}

// ReadInventory sweeps the shims directory below stateDir and reads every
// run directory in it.
func ReadInventory(stateDir string) Inventory {
	inv := Inventory{shims: paths.ShimsDir(stateDir)}
	if err := os.MkdirAll(inv.shims, paths.DirMode); err != nil {
		log.Printf("state: %v", err) // the starts that need it fail and say why
	}
	if err := shimclient.Sweep(inv.shims); err != nil {
		log.Printf("shims: sweep: %v", err) // what it leaves is swept at the next start
	}
	inv.entries, inv.err = shimclient.Inventory(inv.shims)
	for i := range inv.entries {
		e := &inv.entries[i]
		if meta := decodeMeta(e.Spec.Meta); meta != nil {
			e.Task = meta.Def.Oneshot
		}
	}
	return inv
}

// Listed fails when the shims directory could not be listed: then no run
// is known, not none (known limit L47), and a daemon chooses no port and
// starts nothing until it can be read. The error says what to do.
func (inv Inventory) Listed() error {
	if inv.err == nil {
		return nil
	}
	return fmt.Errorf("cannot list the run directories in %s (%w), so the servers that may still run are not known; the daemon starts nothing and takes no port until it can be read; `%s doctor` checks it", paths.ShortenHome(inv.shims), inv.err, app.ID)
}

// Ports reports the ports the runs found were launched on, which no
// automatic port may take while they live.
func (inv Inventory) Ports() func(port int) bool {
	held := map[int]bool{}
	for _, e := range inv.entries {
		if e.Err == nil && e.Spec.Port > 0 {
			held[e.Spec.Port] = true
		}
	}
	return func(port int) bool { return held[port] }
}

// Unreadable names what the inventory could not read: the shims
// directory, or each run directory whose spec.json it could not read,
// with why. Such a run shows as a removed server's run that is never
// signalled, and its port is not known.
func (inv Inventory) Unreadable() []string {
	if inv.err != nil {
		return []string{paths.ShortenHome(inv.shims) + ": " + inv.err.Error()}
	}
	var out []string
	for _, e := range inv.entries {
		if e.Err != nil {
			out = append(out, paths.ShortenHome(host.RunDir(inv.shims, e.ID))+": "+e.Err.Error())
		}
	}
	return out
}

// hasRun says the inventory found a run of server.
func hasRun(entries []shimclient.Entry, server string) bool {
	return slices.ContainsFunc(entries, func(e shimclient.Entry) bool { return e.Err == nil && e.Spec.Server == server })
}

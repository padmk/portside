package supervisor

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/holder"
	"github.com/padmk/portside/internal/logbuf"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/ports"
	"github.com/padmk/portside/internal/shellenv"
	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/supervisor/loop"
)

// logLimit is the size of one segment of a server's output on disk; the
// newest two are kept.
const logLimit = 10 << 20

// specInputs is what a start's spec reads of the shell, taken on the host
// goroutine when the loop stages the run.
type specInputs struct {
	name      string
	port      int
	def       config.Server
	global    *config.Config
	release   func(context.Context, int)
	published func(server string, port int) bool
	logs      *logbuf.LogBuffer
	logDir    string
	cols      uint16
	rows      uint16
	// recent: a run of the server exited within the last 10 s.
	recent bool
}

// recentExit says a run of server exited within the last 10 s, by the
// latest snapshot.
func recentExit(s *Supervisor, server string) bool {
	v, ok := s.snapViewLocked(server)
	return ok && v.LastExit.At != 0 && time.Since(clockOf(v.LastExit.At)) < 10*time.Second
}

// specFor is the host's Spec hook: called on the host goroutine as the loop
// stages run, right after the host published the step's snapshot. It reads
// the server's definition and the applied configuration as they are now,
// and returns the function that builds the spec on the effect's goroutine.
func (s *Supervisor) specFor(run loop.RunID, l loop.Launch) func() (shim.Spec, *loop.StageFailure) {
	s.mu.Lock()
	r := s.recs[l.Name]
	if r == nil {
		s.mu.Unlock()
		return nil
	}
	in := specInputs{
		name: l.Name, port: l.Port, def: r.cfg, global: s.appliedLocked(), release: s.release, published: s.publishedPort,
		logs: r.logs, logDir: s.logDir, cols: r.cols, rows: r.rows,
		recent: recentExit(s, l.Name),
	}
	in.def.Port = l.Port
	s.mu.Unlock()
	return func() (shim.Spec, *loop.StageFailure) {
		spec, fail, owner := s.buildSpec(context.Background(), in)
		if owner != nil {
			s.mu.Lock()
			if v, ok := s.snap.View(l.Name); ok && !v.Dropped && v.Run == run && s.recs[l.Name] == r {
				r.external = owner
			}
			s.mu.Unlock()
		}
		return spec, fail
	}
}

// buildSpec checks what a start needs and builds its spec: it frees the
// port this daemon holds for another purpose, waits briefly for a port a
// run of the server just left, checks the port and the directory, reads
// the environment and builds the command. A start never ends another
// process: a busy port fails it, naming the holder, which it returns.
func (s *Supervisor) buildSpec(ctx context.Context, in specInputs) (shim.Spec, *loop.StageFailure, *ports.Listener) {
	sv, cfg := in.def, in.global
	if sv.Port > 0 && in.release != nil {
		in.release(ctx, sv.Port)
	}
	for i := 0; sv.Port > 0 && in.recent && i < 30 && ports.Listening(sv.Port); i++ {
		time.Sleep(100 * time.Millisecond) // a server that just exited may need a moment to release its port
	}
	if sv.Port > 0 && ports.Listening(sv.Port) && !composeOwnsPort(ctx, in.name, sv.Cmd, sv.Port, in.published) {
		owner, found := ports.Owner(ctx, sv.Port)
		note := fmt.Sprintf("port %d is already in use", sv.Port)
		var held *ports.Listener
		if found {
			owner = holder.HostProcs().IdentifyOne(ctx, owner)
			held = &owner
			note = fmt.Sprintf("port %d is used by %s (pid %d)", sv.Port, owner.Command, owner.PID)
		}
		return shim.Spec{}, &loop.StageFailure{Text: note, PortBusy: true}, held
	}
	if st, err := os.Stat(sv.Dir); err != nil || !st.IsDir() {
		msg := "directory not found: " + paths.ShortenHome(sv.Dir)
		fmt.Fprintf(in.logs, "\r\n\x1b[31m%s\x1b[0m\r\n", msg)
		return shim.Spec{}, &loop.StageFailure{Text: msg}, nil
	}
	base := s.env.Get(ctx, cfg.OwnEnv, nil)
	launch := shellenv.BuildLaunch(ctx, base, sv, cfg)
	meta, err := json.Marshal(runMeta{
		Def: sv, Shell: cfg.Shell, Tool: launch.Tool,
		Inputs: &launchInputs{Base: slices.Clone(base), Path: slices.Clone(cfg.PathPrepend), Env: maps.Clone(cfg.Env), Detect: launch.Detect},
	})
	if err != nil {
		return shim.Spec{}, &loop.StageFailure{Text: err.Error()}, nil
	}
	return shim.Spec{
		Argv: launch.Argv, Env: launch.Env, Dir: sv.Dir, Cols: in.cols, Rows: in.rows,
		LogDir: in.logDir, LogLimit: logLimit, Banner: banner(launch.Command, launch.Tool, launch.Note), Meta: meta,
	}, nil, nil
}

// banner is what the shim writes to the server's log before its command
// starts: the time and the command, and the tool environment it enters.
func banner(script, tool, note string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\r\n\x1b[2m── %s  %s ──\x1b[0m\r\n\x1b[2m$ %s\x1b[0m\r\n", time.Now().Format("15:04:05"), "start", script)
	if tool != "" {
		fmt.Fprintf(&b, "\x1b[2m(in the %s environment)\x1b[0m\r\n", tool)
	}
	if note != "" {
		fmt.Fprintf(&b, "\x1b[33m%s\x1b[0m\r\n", note)
	}
	return b.String()
}

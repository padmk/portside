package supervisor

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/logbuf"
	"github.com/padmk/portside/internal/procgroup"
	"github.com/padmk/portside/internal/shellenv"
	"github.com/padmk/portside/internal/supervisor/host"
	"github.com/padmk/portside/internal/supervisor/loop"
)

// hookTimeout bounds one hook command's run; its process group is then
// terminated.
var hookTimeout = 30 * time.Second

const (
	// hookOutputWait bounds how long a finished command's output is read:
	// a background process it started (in another session, which ending
	// its group misses) can hold the output open.
	hookOutputWait = 2 * time.Second
	// hookLines and hookTailBytes bound the log tail a command gets.
	hookLines     = 20
	hookTailBytes = 8 << 10
	// hookOutput is how much of a failed command's output the daemon log keeps.
	hookOutput = 512
)

// hookSlots bounds the hook commands running at once; more wait for a slot.
var hookSlots = make(chan struct{}, 4)

// headWriter keeps the first max bytes written to it and drops the rest.
type headWriter struct {
	buf bytes.Buffer
	max int
}

func (w *headWriter) Write(p []byte) (int, error) {
	if room := w.max - w.buf.Len(); room > 0 {
		w.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// Events a hook command reports, in PORTSIDE_EVENT: a server that crashed
// for good (on_crash), a running one that stopped answering (on_unready),
// and one of those ready again (on_recover).
const (
	eventCrashed   = "crashed"
	eventUnready   = "unready"
	eventRecovered = "recovered"
)

// Triggers say what began a server's round of runs, which its automatic
// restarts continue, in PORTSIDE_TRIGGER: a start someone asked for (also
// of a dependency), the daemon bringing it back when it started, its
// schedule, or a change of its watched files.
const (
	triggerStart    = "start"
	triggerRestore  = "restore"
	triggerSchedule = "schedule"
	triggerWatch    = "watch"
)

// hookReport is what a hook command learns about a server.
type hookReport struct {
	event    string
	server   string
	group    string
	trigger  string
	exitCode *int // crashed only; nil when the process never ran (a failed start)
	uptime   time.Duration
	restarts int
	streak   int           // crashed: reports in a row without the server ready in between
	from     string        // recovered: the event it recovered from
	downtime time.Duration // recovered: since that event's problem began
	note     string
	logFile  string
	tail     []string
	at       time.Time // when the event happened
}

// vars are the report's environment variables, which is the only way the
// command gets it: never in its command line.
func (r hookReport) vars() map[string]string {
	code, streak, downtime := "", "", ""
	if r.exitCode != nil {
		code = strconv.Itoa(*r.exitCode)
	}
	if r.streak > 0 {
		streak = strconv.Itoa(r.streak)
	}
	if r.event == eventRecovered {
		downtime = strconv.Itoa(int(r.downtime.Seconds()))
	}
	return map[string]string{
		app.Env("EVENT"):          r.event,
		app.Env("TIME"):           r.at.Format(time.RFC3339),
		app.Env("SERVER"):         r.server,
		app.Env("GROUP"):          r.group,
		app.Env("TRIGGER"):        r.trigger,
		app.Env("EXIT_CODE"):      code,
		app.Env("UPTIME"):         strconv.Itoa(int(r.uptime.Seconds())),
		app.Env("RESTARTS"):       strconv.Itoa(r.restarts),
		app.Env("STREAK"):         streak,
		app.Env("RECOVERED_FROM"): r.from,
		app.Env("DOWNTIME"):       downtime,
		app.Env("NOTE"):           r.note,
		app.Env("LOG_FILE"):       r.logFile,
		app.Env("LOG_TAIL"):       boundedTail(r.tail, hookTailBytes),
	}
}

// boundedTail joins the last lines that fit in max bytes.
func boundedTail(lines []string, max int) string {
	size, start := 0, len(lines)
	for start > 0 && size+len(lines[start-1])+1 <= max {
		start--
		size += len(lines[start]) + 1
	}
	return strings.Join(lines[start:], "\n")
}

// reportLocked starts a report on r, whose view is v, for event, with the
// reportLocked starts a report on r, whose view is v, for event, with the
// fields every event has; the caller adds the rest.
func reportLocked(r *rec, v loop.View, event string) hookReport {
	return hookReport{
		event:    event,
		server:   v.Name,
		group:    r.cfg.Group,
		trigger:  triggerName(v.Round),
		restarts: v.Retries,
		note:     v.Note,
		logFile:  r.logs.Path(),
		tail:     r.logs.Tail(hookLines, 1000),
		at:       time.Now(),
	}
}

// triggerName is a start's trigger as hooks name it.
func triggerName(t loop.Trigger) string {
	switch t {
	case loop.TriggerRestore:
		return triggerRestore
	case loop.TriggerSchedule:
		return triggerSchedule
	case loop.TriggerWatch:
		return triggerWatch
	case loop.TriggerStart, loop.TriggerAuto:
	}
	return triggerStart
}

// triggerNamed is the trigger hooks call name.
func triggerNamed(name string) loop.Trigger {
	switch name {
	case triggerRestore:
		return loop.TriggerRestore
	case triggerSchedule:
		return loop.TriggerSchedule
	case triggerWatch:
		return loop.TriggerWatch
	}
	return loop.TriggerStart
}

// runHookLocked runs a hook command for r in the background, so a slow one
// never delays the supervisor; its failures go to the daemon log. It
// reports whether the command runs: not when it is "" or the daemon is
// stopping.
func (s *Supervisor) runHookLocked(key, command string, r hookReport) bool {
	if command == "" || s.ending {
		return false
	}
	cfg := s.appliedLocked()
	go func() {
		// The login-shell read may take seconds, so it happens here, outside the lock.
		env := shellenv.Merge(shellenv.WithPath(s.env.Get(context.Background(), cfg.OwnEnv, nil), cfg.PathPrepend), cfg.Env)
		runHook(key, command, shellenv.Merge(env, r.vars()), r.server)
	}()
	return true
}

// fireEffects is T4 of a run (the host's FireEffects hook): the line in
// its server's log, the latest exit, and, for a crash that no automatic
// restart follows (also an exit after which restart = "always" gave up,
// or a stop for memory_limit), on_crash whatever the notify setting and
// connected apps, and the desktop notification of a server that went
// down for good. A task's success ends its crash streak.
func (s *Supervisor) fireEffects(f host.Fired) {
	ev, run := f.Run.Exit, f.Run
	uptime := time.Duration(ev.UptimeMs) * time.Millisecond
	s.mu.Lock()
	r := s.recs[f.E.Server]
	if r == nil || f.View.Dropped {
		s.mu.Unlock()
		writeEnd(s.logFor(f.E.Server), run)
		return
	}
	writeEnd(r.logs, run)
	if r.boundRun == run.ID {
		r.cpu, r.mem, r.listening = 0, 0, false
	}
	switch {
	case run.Record != "" && (f.View.ID != run.Record || r.record != "" && r.record != run.Record):
		// The name now resolves to another record: the run's exit runs
		// none of that record's hooks.
		log.Printf("hooks of %s (run %s) skipped: the server was replaced", f.E.Server, run.ID)
	case f.E.Crash:
		rep := reportLocked(r, f.View, eventCrashed)
		rep.uptime, rep.streak = uptime, f.View.Hooks.Streak+1
		if ev.Known {
			code := ev.Code
			rep.exitCode = &code
		}
		incident := ""
		if s.runHookLocked("on_crash", r.cfg.OnCrash, rep) {
			incident = eventCrashed
		}
		s.tellLocked(loop.HookCrashed{Record: run.Record, Incident: incident, Since: time.Now().UnixNano()})
		if run.Memory != "" {
			s.notifyDownLocked(f.E.Server, "stopped", fmt.Sprintf("Stopped after %s: %s", uptime.Round(time.Second), run.Memory))
		} else {
			s.notifyDownLocked(f.E.Server, "crashed", fmt.Sprintf("Exited with code %d after %s", ev.Code, uptime.Round(time.Second)))
		}
	case run.TaskSucceeded():
		s.reportReadyLocked(r, f.View)
	}
	s.mu.Unlock()
}

// writeEnd writes the line that marks a run's end in its server's log.
func writeEnd(logs *logbuf.LogBuffer, run loop.Run) {
	ev := run.Exit
	switch {
	case ev.Stopped && run.Memory != "":
		logLine(logs, true, "stopped: "+run.Memory)
	case ev.Stopped:
		logLine(logs, false, "stopped")
	case run.TaskSucceeded():
		logLine(logs, false, "done (code 0)")
	case ev.Known && ev.Code == 0:
		logLine(logs, false, "exited (code 0)")
	case ev.Known:
		logLine(logs, true, fmt.Sprintf("crashed (code %d)", ev.Code))
	default:
		logLine(logs, true, "crashed")
	}
}

// logLine writes a separator line to a server's log, red for a problem.
func logLine(logs *logbuf.LogBuffer, red bool, text string) {
	color := "2"
	if red {
		color = "31"
	}
	fmt.Fprintf(logs, "\r\n\x1b[%sm── %s  %s ──\x1b[0m\r\n", color, time.Now().Format("15:04:05"), text)
}

// startFailed counts a start that failed before a run ran (the host's
// StartFailed hook) and runs on_crash, with no notification.
func (s *Supervisor) startFailed(x loop.StartFailed, v loop.View) {
	s.mu.Lock()
	r := s.recs[x.Server]
	if r == nil {
		s.mu.Unlock()
		return
	}
	rep := reportLocked(r, v, eventCrashed)
	rep.streak = v.Hooks.Streak + 1
	if rep.note == "" {
		rep.note = x.Err
	}
	incident := ""
	if s.runHookLocked("on_crash", r.cfg.OnCrash, rep) {
		incident = eventCrashed
	}
	s.tellLocked(loop.HookCrashed{Record: v.ID, Incident: incident, Since: time.Now().UnixNano()})
	s.mu.Unlock()
}

// fireRecover notes that a run became ready (the host's FireRecover
// hook).
func (s *Supervisor) fireRecover(run loop.Run) {
	s.mu.Lock()
	r := s.recs[run.Server]
	v, ok := s.snap.View(run.Server)
	if r == nil || !ok || v.Dropped || run.Record != "" && v.ID != run.Record {
		s.mu.Unlock()
		return
	}
	s.reportReadyLocked(r, v)
	s.mu.Unlock()
}

// notifyDownLocked shows a desktop notification that name went down for
// good, with msg, unless notify is off: what is "crashed", which a
// connected app announces itself from the state, or "stopped" for
// memory_limit, which apps do not announce, so the daemon always does.
func (s *Supervisor) notifyDownLocked(name, what, msg string) {
	if s.appliedLocked().Notify && s.notifier != nil && (s.desktopClients == 0 || what != "crashed") {
		notifier := s.notifier
		go notifier(name+" "+what, msg)
	}
}

// unreadyLocked runs on_unready once a running server has not answered for
// its unready_after, once per problem.
func (s *Supervisor) unreadyLocked(r *rec, v loop.View, started, now time.Time) {
	after := cmp.Or(r.cfg.UnreadyAfter, config.DefaultUnreadyAfter)
	if v.Hooks.Incident != "" || r.missingSince.IsZero() || now.Sub(r.missingSince) < after {
		return
	}
	rep := reportLocked(r, v, eventUnready)
	rep.uptime = now.Sub(started)
	if s.runHookLocked("on_unready", r.cfg.OnUnready, rep) {
		s.tellLocked(loop.HookProblem{Record: v.ID, Incident: eventUnready, Since: unixNano(r.missingSince)})
	}
}

// reportReadyLocked notes that a server is ready: its run became ready or
// answers again, or a task is done. Its crash streak ends, and a problem
// a hook reported is over, which on_recover reports. It reports whether
// anything changed.
func (s *Supervisor) reportReadyLocked(r *rec, v loop.View) bool {
	if v.Hooks == (loop.HookState{}) {
		return false
	}
	now := time.Now()
	if v.Hooks.Incident != "" {
		rep := reportLocked(r, v, eventRecovered)
		if w := s.watches[v.Run]; w != nil && !w.started.IsZero() {
			rep.uptime = now.Sub(w.started)
		}
		rep.from, rep.downtime = v.Hooks.Incident, now.Sub(clockOf(v.Hooks.Since))
		s.runHookLocked("on_recover", r.cfg.OnRecover, rep)
	}
	s.tellLocked(loop.HookRecovered{Record: v.ID})
	return true
}

// runHook runs the command of hook key with sh in the home directory and
// its own process group, ending the group after hookTimeout.
func runHook(key, command string, env []string, server string) {
	hookSlots <- struct{}{}
	defer func() { <-hookSlots }()
	cmd := exec.Command("sh", "-c", command)
	cmd.Env = env
	if home, err := os.UserHomeDir(); err == nil {
		cmd.Dir = home
	}
	out := &headWriter{max: hookOutput + 1}
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = hookOutputWait
	if err := cmd.Start(); err != nil {
		log.Printf("%s for %s: %v", key, server, err)
		return
	}
	err, timedOut := procgroup.WaitBounded(cmd, hookTimeout, 2*time.Second)
	switch {
	case timedOut:
		log.Printf("%s for %s did not finish in %s and was stopped", key, server, hookTimeout)
	case errors.Is(err, exec.ErrWaitDelay):
		log.Printf("%s for %s ran; a process it left running kept its output open", key, server)
	case err != nil:
		log.Printf("%s for %s failed: %v: %s", key, server, err, firstBytes(out.buf.String(), hookOutput))
	default:
		log.Printf("%s for %s ran", key, server)
	}
}

func firstBytes(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

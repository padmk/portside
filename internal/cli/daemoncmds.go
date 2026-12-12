package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"time"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/client"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/daemon"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/service"
	"github.com/padmk/portside/internal/stopmark"
	"github.com/padmk/portside/internal/supervisor"
	"github.com/padmk/portside/internal/supervisor/host"
)

func cmdDaemon(e *env, args []string) error {
	if len(args) == 0 {
		err := daemon.Run(e.cfgPath)
		if errors.Is(err, daemon.ErrAlreadyRunning) || errors.Is(err, daemon.ErrPortHeld) {
			// A clean exit, so launchd or systemd does not keep starting a second daemon.
			fmt.Fprintf(e.errOut, "%s: %v\n", app.ID, err)
			return nil
		}
		return err
	}
	c := client.New(e.port())
	switch args[0] {
	case "start":
		h, err := c.Ensure(e.ctx)
		if err != nil {
			return err
		}
		fmt.Fprintf(e.out, "%s daemon running (pid %d) at %s\n", app.Name, h.PID, c.Base())
	case "stop":
		fs := flag.NewFlagSet("daemon stop", flag.ContinueOnError)
		all := fs.Bool("all", false, "")
		if _, err := parse(fs, args[1:]); err != nil {
			return err
		}
		if *all {
			return stopEverything(e)
		}
		ran, kept, err := stopDaemon(e)
		if err != nil {
			return err
		}
		if !ran {
			fmt.Fprintln(e.out, "daemon is not running")
			return nil
		}
		fmt.Fprintln(e.out, detachedText(kept))
		if service.Query().Installed && service.OwnsState() {
			fmt.Fprintf(e.errOut, "note: the login service starts it at your next login; `%s service uninstall` turns that off\n", app.ID)
		}
	case "restart":
		fs := flag.NewFlagSet("daemon restart", flag.ContinueOnError)
		if _, err := parse(fs, args[1:]); err != nil {
			return err
		}
		if _, err := config.Load(e.cfgPath); err != nil {
			return fmt.Errorf("refusing to restart daemon: %w", err)
		}
		return daemonRestart(e, c)
	case "info":
		return daemonInfo(e, c, args[1:])
	case "status":
		h, err := c.Ping(e.ctx)
		if err != nil {
			fmt.Fprintf(e.out, "%s not running (%v)\n", e.paint(dim, "○"), err)
			return silentError{3}
		}
		if !h.Verified {
			fmt.Fprintf(e.out, "%s unverified  pid %d  version %s  %s: it cannot prove it is this account's daemon\n", e.paint(yellow, "●"), h.PID, h.Version, c.Base())
			return silentError{3}
		}
		fmt.Fprintf(e.out, "%s running  pid %d  version %s  %s\n", e.paint(green, "●"), h.PID, h.Version, c.Base())
	case "logs":
		fs := flag.NewFlagSet("daemon logs", flag.ContinueOnError)
		n := fs.Int("n", 100, "")
		follow := fs.Bool("f", false, "")
		if _, err := parse(fs, args[1:]); err != nil {
			return err
		}
		name, logArgs := "tail", []string{"-n", strconv.Itoa(*n)}
		if service.Journaled() {
			// systemd keeps the output of the daemon it runs in the user journal.
			name = "journalctl"
			logArgs = append(logArgs, "--user", "-u", service.Unit(), "-o", "cat", "--no-pager")
			if *follow {
				logArgs = append(logArgs, "-f")
			}
		} else {
			if *follow {
				logArgs = append(logArgs, "-F")
			}
			logArgs = append(logArgs, paths.DaemonLog())
		}
		cmd := exec.CommandContext(e.ctx, name, logArgs...)
		cmd.Stdout, cmd.Stderr = e.out, e.errOut
		return cmd.Run()
	default:
		return usageError{"unknown subcommand " + args[0]}
	}
	return nil
}

func cmdService(e *env, args []string) error {
	if len(args) != 1 {
		return usageError{""}
	}
	switch args[0] {
	case "install":
		if !service.Supported() && runtime.GOOS == "linux" {
			fmt.Fprint(e.out, service.NoSystemdHint())
			return nil
		}
		if err := e.ensureConfig(); err != nil {
			return err
		}
		c := client.New(e.port())
		if _, err := c.Ping(e.ctx); err == nil {
			// Hand over from a manually started daemon; the servers keep
			// running and the service's daemon adopts them.
			_ = shutdown(e, c, restartBody)
			_ = waitGone(e)
		}
		if err := service.Install(e.cfgPath); err != nil {
			return err
		}
		c = client.New(e.configPort())
		if _, err := c.Ensure(e.ctx); err != nil {
			return err
		}
		when := "login"
		if service.LingerOn() {
			when = "boot"
		}
		fmt.Fprintf(e.out, "%s Installed %s. The daemon now starts at %s.\n", e.paint(green, "✓"), paths.ShortenHome(service.File()), when)
		if service.MenuBarAppStartsDaemon() {
			fmt.Fprintf(e.errOut, "note: the %s app opens at login too and would start the daemon itself; one of the two is enough (turn off Launch at Login in the app, or `%s service uninstall`)\n", app.Name, app.ID)
		}
		lingerHint(e)
	case "uninstall":
		return uninstall(e)
	case "status":
		st := service.Query()
		switch {
		case !st.Installed:
			fmt.Fprintf(e.out, "not installed (run `%s service install`)\n", app.ID)
		case st.Running:
			fmt.Fprintf(e.out, "%s installed and running  %s\n", e.paint(green, "●"), paths.ShortenHome(st.File))
		default:
			fmt.Fprintf(e.out, "%s installed, not running  %s\n", e.paint(yellow, "○"), paths.ShortenHome(st.File))
		}
	default:
		return usageError{"unknown subcommand " + args[0]}
	}
	return nil
}

// detachedText is what `daemon stop` prints once the daemon stopped and
// kept servers running: kept is their count from its last state, -1 when
// it could not be read.
func detachedText(kept int) string {
	more := fmt.Sprintf("; `%s daemon stop --all` stops them too.", app.ID)
	switch kept {
	case -1:
		return "The daemon stopped. Servers it started may still be running" + more
	case 0:
		return "The daemon stopped. No server was running."
	case 1:
		return "The daemon stopped. 1 server keeps running" + more
	}
	return fmt.Sprintf("The daemon stopped. %d servers keep running", kept) + more
}

// uninstallService removes the login service's registration; tests
// replace it, so no test reaches the account's service manager.
var uninstallService = service.Uninstall

// uninstall is `service uninstall`: no manager may start a daemon again,
// so the registration goes first (the marker `all`, written before it,
// makes a start in between finish the stop instead of serving). Then the
// daemon (it may run outside the service) and every server stop, as with
// `daemon stop --all`, and this command keeps daemon.lock through the
// purge: it removes the run directories only when every run ended.
// Otherwise it leaves them and says what remains. The lock file always
// stays: every daemon and stop of this state directory locks that one
// file, so none can hold a lock on a file another no longer sees.
func uninstall(e *env) error {
	if err := stopmark.MarkAll(); err != nil {
		return err
	}
	if err := uninstallService(); err != nil {
		return err
	}
	fmt.Fprintln(e.out, "Service removed.")
	lock, err := stopAll(e)
	if lock == nil {
		return err
	}
	defer lock.Close()
	stateDir := paths.StateDir()
	if err != nil {
		fmt.Fprintf(e.errOut, "kept the run directories in %s; `%s daemon stop --all` tries again\n", paths.ShortenHome(stateDir), app.ID)
		return err
	}
	if err := supervisor.PurgeRuns(stateDir); err != nil {
		return fmt.Errorf("every server stopped, but the run directories could not be removed: %w", err)
	}
	fmt.Fprintln(e.out, stoppedEverything)
	return nil
}

// stoppedEverything is what a stop-all that ended every run prints.
const stoppedEverything = "Stopped the daemon and every server it started."

// stopDaemon stops the daemon of this state directory and returns once no
// daemon holds the state lock. Its servers keep running for the next
// daemon (detach). It reports whether one was running, and how many
// servers it ran (-1 when its state could not be read). The stop marker,
// written first, keeps background clients (the menu bar app) and the
// service manager from starting a daemon again.
func stopDaemon(e *env) (ran bool, kept int, err error) {
	if err := stopmark.MarkDetach(); err != nil {
		return false, 0, err
	}
	ran, kept, err = askToStop(e, nil, time.Now().Add(stopWait(e.cfgPath)))
	if err != nil && ran {
		// It refused and runs on: nothing stopped, so this stop's marker
		// may not keep the daemon from running. A marker another stop
		// wrote since (an `all`) stays.
		if cerr := stopmark.ClearDetach(); cerr != nil {
			fmt.Fprintf(e.errOut, "note: the stop marker could not be removed: %v\n", cerr)
		}
	}
	return ran, kept, err
}

// stopEverything is `daemon stop --all`. Its verdict is printed while it
// still holds daemon.lock.
func stopEverything(e *env) error {
	lock, err := stopAll(e)
	if err == nil {
		fmt.Fprintln(e.out, stoppedEverything)
	}
	if lock != nil {
		lock.Close()
	}
	return err
}

// stopAllDeadline arms a stop-all's deadline; tests shorten it.
var stopAllDeadline = daemon.StopAllDeadline

// stopAll is the stop of everything (design 6.5): the marker says `all`,
// one absolute deadline is armed, every daemon that holds the state lock
// is asked to stop (it detaches), and once none does this command takes
// the lock and stops every run left, whichever daemon started it: the
// one verdict, which it prints. It returns the lock when it took it, and
// an error, after listing what remains, unless every run ended.
func stopAll(e *env) (*os.File, error) {
	if err := stopmark.MarkAll(); err != nil {
		return nil, err
	}
	cfg := daemon.StopConfig(e.cfgPath)
	deadline := stopAllDeadline(cfg)
	if _, _, err := askToStop(e, map[string]bool{"all": true}, deadline); err != nil {
		listRemaining(e)
		return nil, err
	}
	lock, err := daemon.Lock()
	if err != nil {
		listRemaining(e)
		return nil, fmt.Errorf("%w; run `%s daemon stop --all` again", err, app.ID)
	}
	v := supervisor.StopAllIn(cfg, paths.StateDir(), deadline)
	if v.SaveErr != "" {
		fmt.Fprintf(e.errOut, "note: the state was not saved: %s\n", v.SaveErr)
	}
	if !v.OK() {
		for _, l := range v.Left {
			fmt.Fprintf(e.errOut, "%s %s\n", e.paint(red, "✗"), daemon.SurvivorText(l))
		}
		return lock, fmt.Errorf("not every server stopped: %w", v.Err)
	}
	return lock, nil
}

// listRemaining lists, read-only, the run directories a stop-all that
// could not take the state lock leaves.
func listRemaining(e *env) {
	left, err := host.Remaining(paths.StateDir())
	if err != nil {
		fmt.Fprintf(e.errOut, "the run directories cannot be read: %v\n", err)
		return
	}
	for _, l := range left {
		fmt.Fprintf(e.errOut, "%s may still be running: %s\n", e.paint(yellow, "!"), daemon.SurvivorText(l))
	}
}

// askToStop asks every daemon that holds this state directory's lock to
// stop, with body, and returns once none holds it, failing at deadline.
// It reports whether one was running and how many live servers the first
// one it asked had (-1 when its state could not be read).
//
// The lock, not an answer on the port, tells whether a daemon runs: a
// daemon still starting holds the lock while it does not answer yet. So
// every daemon that answers while the lock is held is asked to stop once.
func askToStop(e *env, body any, deadline time.Time) (ran bool, kept int, err error) {
	wait := time.Until(deadline).Round(time.Second)
	// Requests end at the deadline too, so one that hangs cannot outlast it.
	ctx, cancel := context.WithDeadline(e.ctx, deadline)
	defer cancel()
	bounded := *e
	bounded.ctx = ctx
	port := e.port()
	kept = -1
	var asked *client.Health // the daemon run last asked to stop
	for client.DaemonRunning() {
		ran = true
		// A daemon that moved to another port records it once it serves.
		c := client.New(port)
		if p := client.LivePort(); p > 0 && e.envPort() == 0 {
			c = client.New(p)
		}
		if h, err := c.Ping(ctx); err == nil && (asked == nil || !sameDaemon(h, *asked)) {
			n := liveServers(&bounded, c)
			if err := c.Do(ctx, http.MethodPost, "/api/shutdown", body, nil); err == nil {
				if asked == nil {
					kept = n
				}
				asked = &h
			} else if again, pingErr := c.Ping(ctx); pingErr == nil && sameDaemon(again, h) {
				return true, kept, err
			}
			// Otherwise it went away meanwhile; the next round finds what
			// holds the lock.
		}
		if err := pause(e.ctx, deadline); err != nil {
			return true, kept, notStopped(err, wait)
		}
	}
	return ran, kept, nil
}

// liveServers counts the servers with a live process in the state of the
// daemon c talks to: -1 when it cannot be read.
func liveServers(e *env, c *client.Client) int {
	st, err := e.stateFrom(c)
	if err != nil {
		return -1
	}
	n := 0
	for _, v := range st.Servers {
		if v.PID != 0 {
			n++
		}
	}
	return n
}

// sameDaemon reports whether two health answers come from one daemon run.
func sameDaemon(a, b client.Health) bool {
	return a.PID == b.PID && a.StartedAt.Equal(b.StartedAt)
}

// stopWait is how long a daemon may take to stop: the longest stop_timeout
// of its servers, which SIGTERM and SIGKILL follow within seconds, and a
// minute for the rest of the shutdown and for a daemon still taking over
// from an upgrade in place.
func stopWait(cfgPath string) time.Duration {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		// The daemon then runs on the last good config; reading it writes
		// nothing for a config that does not load.
		cfg, _ = config.LoadRecoverable(cfgPath, paths.StateDir())
	}
	longest := cfg.StopTimeout
	for _, s := range cfg.Servers {
		longest = max(longest, s.Stop)
	}
	return longest + time.Minute
}

// errStillRunning means a daemon still held the state lock at the deadline.
var errStillRunning = errors.New("daemon did not stop")

// pause waits before the next look at the daemon. It fails once deadline
// has passed or ctx ends.
func pause(ctx context.Context, deadline time.Time) error {
	left := time.Until(deadline)
	if left <= 0 {
		return errStillRunning
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(min(200*time.Millisecond, left)):
		return nil
	}
}

func notStopped(err error, wait time.Duration) error {
	if errors.Is(err, errStillRunning) {
		return fmt.Errorf("%w within %s; it still holds %s; `%s daemon logs` shows why", err, wait, paths.ShortenHome(filepath.Join(paths.StateDir(), paths.LockName)), app.ID)
	}
	return err
}

// errStoppedMeanwhile ends a restart that a deliberate stop overtook: the
// stop wins, so the restart starts no daemon.
var errStoppedMeanwhile = fmt.Errorf("a stop was requested during the restart, so the daemon stays stopped; `%s daemon start` starts it", app.ID)

// restartBody tells /api/shutdown that a new daemon follows, so the stop is
// not recorded as deliberate.
var restartBody = map[string]bool{"restart": true}

// shutdown asks the daemon to exit through the API.
func shutdown(e *env, c *client.Client, body any) error {
	return c.Do(e.ctx, http.MethodPost, "/api/shutdown", body, nil)
}

// The service manager as `daemon restart` uses it; tests replace them, so
// no test reaches the account's service manager.
var (
	serviceOwns    = service.Owns
	serviceRunning = func() bool { return service.Query().Running }
	restartService = service.Restart
)

// daemonRestart stops a running daemon and starts this binary's, through
// the login service when it runs this daemon, so the service keeps
// supervising it. The servers keep running: the new daemon adopts them,
// and starts the wanted ones that are not running. It is an explicit
// start: it ends a deliberate stop (the stop marker) before it asks for
// a daemon, unless a stop of everything is under way; a stop requested
// after that wins over the restart.
func daemonRestart(e *env, c *client.Client) error {
	old, pingErr := c.Ping(e.ctx)
	running := pingErr == nil
	if running && old.Verified {
		if err := refuseDowngrade(old); err != nil {
			return err
		}
	}
	if err := stopmark.ClearForStart(); err != nil {
		return err
	}
	if serviceOwns(e.cfgPath) {
		// A daemon started outside the service holds the lock, so a service
		// restart alone would not replace it.
		if running && !serviceRunning() {
			if err := shutdown(e, c, restartBody); err != nil {
				return err
			}
			if err := waitGone(e); err != nil {
				return err
			}
			running = false
		}
		if stopmark.Stopped() {
			return errStoppedMeanwhile
		}
		err := restartService()
		if err == nil {
			deadline := time.Now().Add(100 * time.Second)
			for time.Now().Before(deadline) {
				if stopmark.Stopped() {
					return errStoppedMeanwhile
				}
				next := e.nextClient()
				if h, err := next.Ping(e.ctx); err == nil && h.Verified && (!running || h.PID != old.PID) {
					fmt.Fprintf(e.out, "daemon restarted by the login service (pid %d) at %s; servers kept running\n", h.PID, next.Base())
					return nil
				}
				time.Sleep(200 * time.Millisecond)
			}
			return fmt.Errorf("the login service did not bring the daemon back; `%s daemon logs` shows why", app.ID)
		}
		fmt.Fprintf(e.errOut, "note: %v; restarting the daemon outside the login service\n", err)
		_, pingErr = c.Ping(e.ctx)
		running = pingErr == nil
	}
	if running {
		if err := shutdown(e, c, restartBody); err != nil {
			return err
		}
		if err := waitGone(e); err != nil {
			return err
		}
	}
	if stopmark.Stopped() {
		return errStoppedMeanwhile
	}
	next := e.nextClient()
	h, err := next.Ensure(e.ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(e.out, "daemon restarted (pid %d) at %s; servers kept running\n", h.PID, next.Base())
	return nil
}

// refuseDowngrade fails when the running daemon is a newer release than
// this command: downgrades are not supported.
func refuseDowngrade(old client.Health) error {
	if !app.Newer(old.Version) {
		return nil
	}
	return fmt.Errorf("the daemon runs %s, newer than this command (%s); downgrades are not supported", old.Version, app.Version)
}

// nextClient is a client for the daemon that comes up next: at the port it
// records in daemon.port once it listens (it may have chosen another port
// than the config names), else where the config says.
func (e *env) nextClient() *client.Client {
	if p := e.envPort(); p > 0 {
		return client.New(p)
	}
	if p := client.LivePort(); p > 0 {
		return client.New(p)
	}
	return client.New(e.configPort())
}

// waitGone waits until no daemon holds the state lock, as long as a stop
// may take (stopWait). A daemon that no longer answers may still be
// stopping its servers or taking over from an upgrade in place.
func waitGone(e *env) error {
	wait := stopWait(e.cfgPath)
	deadline := time.Now().Add(wait)
	for client.DaemonRunning() {
		if err := pause(e.ctx, deadline); err != nil {
			return notStopped(err, wait)
		}
	}
	return nil
}

// Exit codes of `daemon info` besides 0 (running) and 1 (other errors); the
// macOS app (macos/Sources/Portside/Daemon.swift) relies on them.
const (
	infoNotRunning  = 3
	infoConfigError = 4
)

// daemonInfo prints where the daemon listens as JSON, starting it unless
// --no-start is given. It is the menu bar app's contract: when no daemon
// answers it still prints JSON with running=false and exits 3, or exits 4
// with configError set when the config file does not load. A running daemon
// keeps the last config that loaded, so it is reported with exit 0 and
// configError set. A daemon that
// answers but cannot prove itself (one from before verified requests, or
// another program) is reported running with verified=false and the version
// it claims, so the app can offer a restart.
func daemonInfo(e *env, c *client.Client, args []string) error {
	fs := flag.NewFlagSet("daemon info", flag.ContinueOnError)
	noStart := fs.Bool("no-start", false, "only report a running daemon")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	var h client.Health
	var err error
	if *noStart {
		h, err = c.Ping(e.ctx)
	} else {
		h, err = c.Ensure(e.ctx)
	}
	// Without a config that loads the port is a guess, so what answers there
	// unproven says nothing about this daemon; the config error comes first.
	var cfgErr error
	if _, statErr := os.Stat(e.cfgPath); statErr == nil {
		_, cfgErr = config.Load(e.cfgPath)
	}
	answered := err == nil || errors.Is(err, client.ErrUnverified)
	if answered && !h.Verified && cfgErr != nil {
		err = c.Unverified()
	} else if answered {
		out := map[string]any{"running": true, "verified": h.Verified, "url": c.Base(), "port": c.Port(), "pid": h.PID, "version": h.Version,
			"config": e.cfgPath, "stateDir": paths.StateDir(), "cli": app.Version, "tokenFile": filepath.Join(paths.StateDir(), paths.TokenName)}
		if cfgErr != nil {
			// The daemon goes on with the last config that loaded.
			out["configError"] = cfgErr.Error()
		}
		if !h.Verified {
			out["error"] = c.Unverified().Error()
		} else if app.Older(h.Version) {
			// The app upgrades such a daemon in place on its own.
			out["outdated"] = true
		} else if app.Newer(h.Version) {
			// Restarting would downgrade it; the app tells the user to update itself instead.
			out["newer"] = true
		}
		return printJSON(e, out)
	}
	out := map[string]any{"running": false, "stopped": stopmark.Stopped(), "config": e.cfgPath, "stateDir": paths.StateDir(), "cli": app.Version, "error": err.Error()}
	if cfgErr != nil {
		out["configError"] = cfgErr.Error()
		if perr := printJSON(e, out); perr != nil {
			return perr
		}
		return silentError{infoConfigError}
	}
	if !*noStart {
		return err
	}
	if perr := printJSON(e, out); perr != nil {
		return perr
	}
	return silentError{infoNotRunning}
}

// lingerHint explains, on Linux, that the daemon only runs while the account
// is logged in unless lingering is enabled.
func lingerHint(e *env) {
	if service.LingerOff() {
		fmt.Fprintf(e.errOut, "note: systemd stops the daemon and its servers when you log out, and starts it only at login. To keep it running and start it at boot: sudo loginctl enable-linger $USER\n")
	}
}

// cmdVersion prints the version.
func cmdVersion(e *env, _ []string) error {
	fmt.Fprintf(e.out, "%s %s (%s/%s)\n", app.ID, app.Version, runtime.GOOS, runtime.GOARCH)
	return nil
}

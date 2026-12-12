package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"time"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/client"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/daemon"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/ports"
	"github.com/padmk/portside/internal/service"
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
		fmt.Fprintf(e.out, "%s daemon running (pid %d) at %s\n", app.Name, h.PID, c.Base)
	case "stop":
		ran, err := stopDaemon(e)
		if err != nil {
			return err
		}
		if !ran {
			fmt.Fprintln(e.out, "daemon is not running")
			return nil
		}
		fmt.Fprintln(e.out, "daemon stopped; servers it ran were stopped too. Any command starts it again.")
		if service.Query().Installed && service.OwnsState() {
			fmt.Fprintf(e.errOut, "note: the login service starts it at your next login; `%s service uninstall` turns that off\n", app.ID)
		}
	case "restart":
		fs := flag.NewFlagSet("daemon restart", flag.ContinueOnError)
		inPlace := fs.Bool("in-place", false, "only upgrade a running daemon in place")
		if _, err := parse(fs, args[1:]); err != nil {
			return err
		}
		if _, err := config.Load(e.cfgPath); err != nil {
			return fmt.Errorf("refusing to restart daemon: %w", err)
		}
		if *inPlace {
			return daemonUpgrade(e, c)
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
			fmt.Fprintf(e.out, "%s unverified  pid %d  version %s  %s: it cannot prove it is this account's daemon\n", e.paint(yellow, "●"), h.PID, h.Version, c.Base)
			return silentError{3}
		}
		fmt.Fprintf(e.out, "%s running  pid %d  version %s  %s\n", e.paint(green, "●"), h.PID, h.Version, c.Base)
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
			// Hand over from a manually started daemon; restore brings servers back.
			_ = shutdown(e, c, restartBody)
			_ = waitGone(e)
		}
		// Locations an earlier version kept under XDG variables move now that
		// no daemon uses them, before the service is pinned to them again.
		cfgPath, notes := paths.MoveLegacyForService(e.cfgPath)
		for _, note := range notes {
			fmt.Fprintf(e.errOut, "%s: %s\n", app.ID, note)
		}
		e.cfgPath = cfgPath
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
		// The daemon may run outside the service (started by the app or a
		// command), so it is stopped first, the same way as `daemon stop`.
		ran, err := stopDaemon(e)
		if err != nil {
			return err
		}
		if err := service.Uninstall(); err != nil {
			return err
		}
		if ran {
			fmt.Fprintln(e.out, "Service removed and the daemon stopped, with the servers it ran. Any command starts it again on demand.")
		} else {
			fmt.Fprintln(e.out, "Service removed; no daemon was running. Any command starts one on demand.")
		}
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

// stopDaemon stops the daemon of this state directory, with its servers,
// and returns once no daemon holds the state lock. It reports whether one
// was running. The stop marker, written first, keeps background clients
// (the menu bar app) from starting a daemon again, and a daemon taking over
// from an upgrade in place finds it and stops instead of serving.
//
// The lock, not an answer on the port, tells whether a daemon runs: the
// replacement of an upgrade in place holds the lock it inherited while it
// does not answer yet, and a stop request can reach the old daemon just
// before it re-executes. So every daemon that answers while the lock is
// held is asked to stop once, a replacement too.
func stopDaemon(e *env) (bool, error) {
	if err := daemon.MarkStopped(); err != nil {
		return false, err
	}
	wait := stopWait(e.cfgPath)
	deadline := time.Now().Add(wait)
	// Requests end at the deadline too, so one that hangs cannot outlast it.
	ctx, cancel := context.WithDeadline(e.ctx, deadline)
	defer cancel()
	bounded := *e
	bounded.ctx = ctx
	port := e.port()
	ran := false
	var asked *client.Health // the daemon run last asked to stop
	for client.DaemonRunning() {
		ran = true
		// A daemon that moved to another port records it once it serves.
		c := client.New(port)
		if p := client.LivePort(); p > 0 && e.envPort() == 0 {
			c = client.New(p)
		}
		if h, err := c.Ping(ctx); err == nil && (asked == nil || !sameDaemon(h, *asked)) {
			if err := shutdown(&bounded, c, nil); err == nil {
				asked = &h
			} else if again, pingErr := c.Ping(ctx); pingErr == nil && sameDaemon(again, h) {
				// It refused and runs on: nothing stopped, so nothing may
				// keep the daemon from running.
				daemon.ClearStopped()
				return true, err
			}
			// Otherwise it re-executed or went away meanwhile; the next
			// round finds what holds the lock.
		}
		if err := pause(e.ctx, deadline); err != nil {
			return true, notStopped(err, wait)
		}
	}
	return ran, nil
}

// sameDaemon reports whether two health answers come from one daemon run:
// an upgrade in place keeps the pid and changes the start time.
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

// stoppedMeanwhile reports whether the stop marker appeared since a
// restart began, when there was none (marked false).
func stoppedMeanwhile(marked bool) bool { return !marked && daemon.Stopped() }

// restartBody tells /api/shutdown that a new daemon follows, so the stop is
// not recorded as deliberate.
var restartBody = map[string]bool{"restart": true}

// shutdown asks the daemon to exit through the API. A daemon from before
// verified requests cannot prove itself, so the client sends it nothing
// signed (or it refuses signatures as unauthenticated); when it is provably
// this account's daemon (the process of this user listening on its port,
// with the pid it reports, holding this state directory's lock), it gets
// SIGTERM instead, which stops it the way a restart does: no stop marker,
// servers restored by the next daemon.
func shutdown(e *env, c *client.Client, body any) error {
	err := c.Do(e.ctx, http.MethodPost, "/api/shutdown", body, nil)
	var apiErr *client.APIError
	if !errors.Is(err, client.ErrUnverified) && (!errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized) {
		return err
	}
	h, pingErr := c.Ping(e.ctx)
	if pingErr != nil || h.PID <= 0 {
		return err
	}
	if !daemonListens(e.ctx, c.Port, h.PID) || syscall.Kill(h.PID, 0) != nil {
		return err
	}
	// A daemon of this account with another state directory is not this
	// one: this state directory's lock must be held, and by that process
	// where its open files can be seen.
	ph := client.PortHolder(e.ctx, c.Port)
	if !client.DaemonRunning() || (ph.StateDir != "" && !paths.SamePath(ph.StateDir, paths.StateDir())) {
		if ph.Ours() {
			return errors.New(ph.Refusal(c.Port))
		}
		return err
	}
	fmt.Fprintf(e.errOut, "note: the daemon (pid %d, %s) predates verified requests; stopping it with SIGTERM\n", h.PID, h.Version)
	return syscall.Kill(h.PID, syscall.SIGTERM)
}

// daemonListens reports whether pid, a process of this account, listens on
// port at 127.0.0.1 and at ::1 wherever something answers there. lsof and
// ss list only what this account may see, so a listener of another account
// at either address counts against it.
func daemonListens(ctx context.Context, port, pid int) bool {
	owners := ports.LoopbackListeners(ctx, port)
	if owners["127.0.0.1"] != pid {
		return false
	}
	if owners["::1"] == pid {
		return true
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("::1", strconv.Itoa(port)), 500*time.Millisecond)
	if err != nil {
		return true // nothing listens there
	}
	conn.Close()
	return false
}

// daemonRestart replaces a running daemon with this binary in place,
// keeping its servers running. A daemon too old for that, or none at all,
// is stopped and started again, through the login service when it runs
// this daemon, so the service keeps supervising it.
func daemonRestart(e *env, c *client.Client) error {
	marked := daemon.Stopped()
	old, pingErr := c.Ping(e.ctx)
	running := pingErr == nil
	// One that cannot prove itself gets no signed request; shutdown stops it
	// when it is this account's daemon.
	if running && old.Verified {
		if err := refuseDowngrade(old); err != nil {
			return err
		}
		if done, err := upgradeInPlace(e, c, old); done || err != nil {
			return err
		}
	}
	if service.Owns(e.cfgPath) {
		// A daemon started outside the service holds the lock, so a service
		// restart alone would not replace it.
		if running && !service.Query().Running {
			if err := shutdown(e, c, restartBody); err != nil {
				return err
			}
			if err := waitGone(e); err != nil {
				return err
			}
			running = false
		}
		if stoppedMeanwhile(marked) {
			return errStoppedMeanwhile
		}
		err := service.Restart()
		if err == nil {
			deadline := time.Now().Add(100 * time.Second)
			for time.Now().Before(deadline) {
				if stoppedMeanwhile(marked) {
					return errStoppedMeanwhile
				}
				next := e.nextClient()
				if h, err := next.Ping(e.ctx); err == nil && h.Verified && (!running || h.PID != old.PID) {
					fmt.Fprintf(e.out, "daemon restarted by the login service (pid %d) at %s; servers that were running are being restored\n", h.PID, next.Base)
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
	if stoppedMeanwhile(marked) {
		return errStoppedMeanwhile
	}
	next := e.nextClient()
	h, err := next.Ensure(e.ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(e.out, "daemon restarted (pid %d) at %s; servers that were running are being restored\n", h.PID, next.Base)
	return nil
}

// daemonUpgrade replaces a running daemon with this binary in place and
// fails instead of stopping it when that is not possible, so its servers
// never restart. The menu bar app runs it for a daemon older than itself.
func daemonUpgrade(e *env, c *client.Client) error {
	old, err := c.Ping(e.ctx)
	if err != nil {
		return fmt.Errorf("no daemon is running: %w", err)
	}
	if !old.Verified {
		return c.Unverified()
	}
	if err := refuseDowngrade(old); err != nil {
		return err
	}
	done, err := upgradeInPlace(e, c, old)
	if err != nil {
		return err
	}
	if !done {
		return fmt.Errorf("the daemon (version %s) cannot be upgraded in place; `%s daemon restart` replaces it and restarts its servers", old.Version, app.ID)
	}
	return nil
}

// refuseDowngrade fails when the running daemon is a newer release than
// this command: downgrades are not supported. The daemon checks the same
// for the binary it is asked to run.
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

// upgradeInPlace asks the daemon to re-execute this binary and waits until
// the new one answers with this version. It reports false without an error
// when the daemon predates in-place upgrades.
func upgradeInPlace(e *env, c *client.Client, old client.Health) (bool, error) {
	marked := daemon.Stopped()
	exe, err := os.Executable()
	if err != nil {
		return false, nil //nolint:nilerr // without its own path this binary cannot take over; the caller restarts instead
	}
	err = c.Do(e.ctx, http.MethodPost, "/api/upgrade", map[string]any{"exe": exe}, nil)
	if errors.Is(err, client.ErrUnverified) {
		return false, nil
	}
	if apiErr, ok := errors.AsType[*client.APIError](err); ok {
		// Not found or not implemented: a daemon without in-place upgrades.
		// Unauthorized: one from before verified requests.
		if apiErr.Status == http.StatusNotFound || apiErr.Status == http.StatusNotImplemented || apiErr.Status == http.StatusUnauthorized {
			return false, nil
		}
		return true, fmt.Errorf("the daemon keeps running %s: %s", old.Version, apiErr.Msg)
	}
	// On success the old daemon drops the connection as it turns into the
	// new one, so err is usually a transport error here.
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		// The new daemon then stops instead of serving, or a stop follows it.
		if stoppedMeanwhile(marked) {
			return true, errStoppedMeanwhile
		}
		next := e.nextClient()
		h, err := next.Ping(e.ctx)
		if err == nil && h.Verified && h.PID == old.PID && !h.StartedAt.Equal(old.StartedAt) {
			if h.Version != app.Version {
				return true, fmt.Errorf("the daemon now runs version %s, not %s", h.Version, app.Version)
			}
			fmt.Fprintf(e.out, "daemon %s in place to %s (pid %d) at %s; servers kept running\n", app.Replacement(old.Version), h.Version, h.PID, next.Base)
			return true, nil
		}
		if err == nil && h.Verified && h.PID != old.PID {
			fmt.Fprintf(e.out, "daemon restarted (pid %d) at %s; servers that were running are being restored\n", h.PID, next.Base)
			return true, nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	// The new binary did not come up. A fresh daemon recovers the servers
	// as after a crash, unless a stop came meanwhile.
	if stoppedMeanwhile(marked) {
		return true, errStoppedMeanwhile
	}
	next := e.nextClient()
	h, err := next.Ensure(e.ctx)
	if err != nil {
		return true, fmt.Errorf("the upgraded daemon did not answer and none could be started: %w; `%s daemon logs` shows why", err, app.ID)
	}
	return true, fmt.Errorf("the upgraded daemon did not answer; started a fresh one (pid %d), which restores servers that were running; `%s daemon logs` shows why", h.PID, app.ID)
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
		out := map[string]any{"running": true, "verified": h.Verified, "url": c.Base, "port": c.Port, "pid": h.PID, "version": h.Version,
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
	out := map[string]any{"running": false, "stopped": daemon.Stopped(), "config": e.cfgPath, "stateDir": paths.StateDir(), "cli": app.Version, "error": err.Error()}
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

// cmdVersion prints the version; `version --handoff` adds the handoff
// formats this binary reads, which a daemon checks before an upgrade in
// place hands its servers to it.
func cmdVersion(e *env, args []string) error {
	fmt.Fprintf(e.out, "%s %s (%s/%s)\n", app.ID, app.Version, runtime.GOOS, runtime.GOARCH)
	if len(args) == 1 && args[0] == "--handoff" {
		fmt.Fprintln(e.out, daemon.HandoffFormats())
	}
	return nil
}

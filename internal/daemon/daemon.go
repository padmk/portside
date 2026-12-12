// Package daemon runs the long-lived process: it owns the supervisor and
// serves the HTTP API, dashboard and proxy until it receives a signal.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/padmk/portside/internal/agentskill"
	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/docker"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/remote"
	"github.com/padmk/portside/internal/server"
	"github.com/padmk/portside/internal/share"
	"github.com/padmk/portside/internal/supervisor"
	"github.com/padmk/portside/internal/tailnet"
	"github.com/padmk/portside/web"
)

// ErrAlreadyRunning means another daemon holds the state directory's lock.
var ErrAlreadyRunning = errors.New("another daemon is already running")

// MarkStopped records a deliberate stop, so background clients do not start
// a daemon again until something starts one explicitly.
func MarkStopped() error {
	if err := os.MkdirAll(paths.StateDir(), paths.DirMode); err != nil {
		return err
	}
	return paths.WriteFile(paths.StopMarker(), []byte(time.Now().Format(time.RFC3339)+"\n"))
}

// ClearStopped removes the record of a deliberate stop.
func ClearStopped() { _ = os.Remove(paths.StopMarker()) }

// Stopped reports whether the daemon was stopped deliberately and none started since.
func Stopped() bool {
	_, err := os.Stat(paths.StopMarker())
	return err == nil
}

// Run blocks until the daemon is asked to stop. It returns ErrAlreadyRunning
// when another daemon owns the state directory.
func Run(cfgPath string) error {
	stateDir := paths.StateDir()
	if err := os.MkdirAll(stateDir, paths.DirMode); err != nil {
		return err
	}
	// A daemon that re-executed itself to upgrade left its lock, sockets
	// and servers to this process.
	ho := takeHandoff(stateDir)
	lockPath := filepath.Join(stateDir, paths.LockName)
	var lock *os.File
	if ho != nil {
		var err error
		if lock, err = inheritLock(ho.Lock, lockPath); err != nil {
			log.Printf("handoff: lock: %v", err)
		}
	}
	if lock == nil {
		var err error
		if lock, err = acquireLock(lockPath); err != nil {
			return err
		}
	}
	defer lock.Close()
	// Whoever started this daemon wants it running, so the stop is over;
	// but a stop requested while the previous binary handed over wins.
	stopDuringUpgrade := ho != nil && Stopped()
	if !stopDuringUpgrade {
		ClearStopped()
	}

	if _, err := os.Stat(cfgPath); errors.Is(err, os.ErrNotExist) {
		if err := config.WriteStarter(cfgPath); err != nil {
			return err
		}
		log.Printf("created %s", cfgPath)
	}
	// Files left by older versions or created by other tools (the service's
	// log redirect) lose group and other access.
	paths.Restrict(cfgPath, stateDir)
	// Save automatic ports first; an invalid file is reported by LoadRecoverable.
	_, portsErr := config.LoadAssignedPorts(cfgPath, copyPorts(stateDir, ho != nil))
	cfg, configErr := config.LoadRecoverable(cfgPath, stateDir)
	if configErr != nil {
		log.Printf("config: %v; using recovered settings", configErr)
	} else if portsErr != nil {
		log.Printf("config: saving automatic ports: %v", portsErr)
	}
	for _, w := range cfg.Warnings {
		log.Printf("config: %s", w)
	}

	// The sockets of an upgrade, when they all came over, else new ones.
	var listeners []net.Listener
	inherited := false
	if ho != nil {
		var err error
		if listeners, inherited, err = takeOverListeners(ho, cfg); err != nil {
			return err
		}
	}
	if listeners == nil {
		var err error
		if listeners, err = listenConfigured(cfg, cfgPath, stateDir, copyPorts(stateDir, ho != nil)); err != nil {
			return err
		}
	}

	// The dashboard host is new on every cold start, so a page another
	// program served on the old one while the port was free (a service
	// worker, say) has no hold on it. An upgrade that kept all its sockets
	// never released the port, so it keeps the host and its sessions; one
	// that had to listen anew gets a new host as well.
	keepHost := ""
	if ho != nil && inherited {
		keepHost = ho.DashboardHost
	} else if ho != nil {
		log.Printf("handoff: listening anew, so the dashboard gets a new address")
	}
	creds, err := server.LoadCredentials(stateDir, keepHost)
	if err != nil {
		return fmt.Errorf("credentials: %w", err)
	}
	sup := supervisor.New(cfg, stateDir)
	dock := docker.NewMonitor(sup, supervisor.SampleInterval, func() string { return sup.Config().DockerStart })
	dock.UseStateDir(stateDir)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var once sync.Once
	stop := make(chan struct{})
	shutdown := func() { once.Do(func() { close(stop) }) }
	stopping := func() bool {
		select {
		case <-stop:
			return true
		default:
			return false
		}
	}
	// A stop requested over the API is deliberate unless a restart follows.
	// The marker is written before the listeners close, so a client that
	// finds the daemon gone also finds the marker.
	requestShutdown := func(restart bool) {
		if !restart {
			if err := MarkStopped(); err != nil {
				log.Printf("stop marker: %v", err)
			}
		}
		shutdown()
	}

	ts := tailnet.NewCache(time.Minute)
	sup.SetTailnet(ts.SelfAddrs)
	dock.SetTailnet(ts.SelfAddrs)
	rem := remote.New(cfg.Port, stateDir, ts)
	sup.SetPortRelease(rem.Release)
	sup.SetForwarded(rem.Forwarded)
	rem.SetLocalWant(sup.WantsPort)
	sh := share.New(cfg.Port, stateDir, ts)
	sh.SetNotifier(sup.NotifyUser)

	upgrades := make(chan upgradeRequest)
	// upgrade checks the new binary, then has the main loop exec it. It
	// returns only when the exec did not happen. No compose job begins from
	// here on (its output pipe would not survive the exec) until the exec
	// fails.
	upgrade := func(exe string) error {
		release, err := dock.HoldJobs()
		if err != nil {
			return err
		}
		defer release()
		if exe == "" {
			if exe, err = selfExecutable(); err != nil {
				return err
			}
		}
		version, err := checkBinary(exe)
		if err != nil {
			return err
		}
		if err := refuseDowngrade(exe, version); err != nil {
			return err
		}
		if stopping() {
			return errors.New("the daemon is shutting down")
		}
		req := upgradeRequest{exe: exe, version: version, result: make(chan error, 1)}
		select {
		case upgrades <- req:
		case <-stop:
			return errors.New("the daemon is shutting down")
		}
		return <-req.result
	}

	srv := server.New(server.Options{
		Supervisor:    sup,
		ConfigError:   errorText(configErr),
		Docker:        dock,
		ConfigPath:    cfgPath,
		StateDir:      stateDir,
		Port:          cfg.Port,
		PortAuto:      cfg.PortAuto,
		UI:            web.Assets(),
		Token:         creds.Token,
		DashboardHost: creds.Host,
		Shutdown:      requestShutdown,
		Upgrade:       upgrade,
		Remote:        rem,
		Share:         sh,
	})
	sh.SetHandler(srv.PeerHandler())

	if ho != nil {
		adopted := sup.Adopt(ho.Servers)
		log.Printf("%s from %s to %s; kept %d of %d running servers", app.Replacement(ho.Version), ho.Version, app.Version, len(adopted), len(ho.Servers))
	}
	// Recover before serving: a request handled earlier could overwrite the
	// state file that records the previous run's process groups.
	sup.Recover(!stopDuringUpgrade)
	if stopDuringUpgrade {
		log.Printf("a stop was requested during the upgrade")
		shutdown()
	}
	// A stop that came while this daemon started wins too, until the moment
	// it serves: `daemon stop` writes the marker before it looks for a
	// daemon, and the marker was cleared or acted on above, so one present
	// now is new.
	if !stopDuringUpgrade && Stopped() {
		log.Printf("a stop was requested while the daemon started")
		shutdown()
	}
	httpSrv := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second, ConnContext: server.ConnContext}
	// serve runs the API on lns. Closing them for an upgrade sets the
	// returned flag first, so that is not taken for a failure.
	serve := func(lns []net.Listener) *atomic.Bool {
		var handedOff atomic.Bool
		for _, ln := range lns {
			go func(ln net.Listener) {
				if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && !handedOff.Load() {
					log.Printf("http: %v", err)
					shutdown()
				}
			}(ln)
		}
		return &handedOff
	}
	handedOff := serve(listeners)
	log.Printf("%s %s listening on http://127.0.0.1:%d (pid %d)", app.Name, app.Version, cfg.Port, os.Getpid())
	// Clients find a daemon whose config has since moved to another port here.
	portFile := filepath.Join(stateDir, paths.PortName)
	_ = paths.WriteFile(portFile, []byte(strconv.Itoa(cfg.Port)+"\n"))
	defer func() { _ = os.Remove(portFile) }() // best effort: the next daemon writes it again
	// Keep an installed agent skill in step with this binary. Instances with
	// their own config or state (tests, development) leave it alone. It runs
	// in the background because locating the agents may read the login shell.
	if refreshInstalledSkill(cfgPath) {
		go func(port int) {
			if err := agentskill.Refresh(port, cfgPath); err != nil {
				log.Printf("agent skill: %v", err)
			}
		}(cfg.Port)
	}

	go sup.Run(ctx)
	go srv.WatchContainerIssues(ctx)
	go dock.Run(ctx)
	go srv.WatchConfig(ctx)
	// Sharing is applied in the background (it runs the tailscale CLI); with
	// it off this also withdraws a Serve entry left by a crashed daemon.
	go func() {
		if st := sh.Apply(ctx); st.Error != "" {
			log.Printf("share: %s", st.Error)
		} else if st.Active {
			log.Printf("shared with your other devices at %s", st.URL)
		}
		sh.Run(ctx)
	}()
	// The computer this daemon was connected to when it stopped.
	go rem.Resume(ctx)

	// reexec replaces this process with req.exe and hands the servers over.
	// It returns only when the exec failed, with everything running again.
	reexec := func(req upgradeRequest) error {
		nonce, err := newNonce()
		if err != nil {
			return err
		}
		files, err := listenerFiles(listeners)
		if err != nil {
			return fmt.Errorf("listening sockets: %w", err)
		}
		servers, err := sup.PrepareHandoff()
		if err != nil {
			closeFiles(files)
			return err
		}
		hoPath := handoffPath(stateDir)
		// A descriptor kept open across the exec would leak into any process
		// started meanwhile (a server, lsof, git, an editor), so nothing
		// starts from the first such descriptor until the exec or until
		// all of them close on exec again.
		syscall.ForkLock.Lock()
		forkLocked := true
		closeOnExec := func() {
			if !forkLocked {
				return
			}
			_, _ = keepOnExec(files, false)
			_, _ = keepOnExec([]*os.File{lock}, false)
			_ = supervisor.KeepTerminalsOnExec(servers, false)
			syscall.ForkLock.Unlock()
			forkLocked = false
		}
		fail := func(err error) error {
			closeOnExec()
			sup.CancelHandoff()
			_ = os.Remove(hoPath)
			closeFiles(files)
			return err
		}
		fds, err := keepOnExec(files, true)
		if err != nil {
			return fail(fmt.Errorf("listening sockets: %w", err))
		}
		lockFD, err := supervisor.KeepOnExec(lock, true)
		if err != nil {
			return fail(err)
		}
		if err := supervisor.KeepTerminalsOnExec(servers, true); err != nil {
			return fail(err)
		}
		h := handoff{Format: handoffFormat, Nonce: nonce, PID: os.Getpid(), Version: app.Version,
			Lock: lockFD, Port: cfg.Port, Listeners: fds, Servers: servers, DashboardHost: creds.Host}
		if err := writeHandoff(hoPath, h); err != nil {
			return fail(err)
		}
		// A stop requested from here on finds its marker in the new daemon.
		if stopping() {
			return fail(errors.New("the daemon is shutting down"))
		}
		// The sockets stay open in files: connections wait in the backlog
		// until the new binary accepts them.
		handedOff.Store(true)
		for _, ln := range listeners {
			ln.Close()
		}
		log.Printf("upgrading to %s %s (%s); %d running servers keep running", app.Name, req.version, req.exe, len(servers))
		env := append(withoutEnv(os.Environ(), handoffEnv), handoffEnv+"="+nonce)
		execErr := syscall.Exec(req.exe, append([]string{req.exe}, os.Args[1:]...), env)
		// Still this binary: serve again on the same sockets.
		closeOnExec()
		var lns []net.Listener
		for _, f := range files {
			if ln, err := net.FileListener(f); err == nil {
				lns = append(lns, ln)
			}
		}
		if len(lns) == 0 {
			if lns, err = listen(cfg.Port); err != nil {
				log.Printf("upgrade: %v", err)
				shutdown()
			}
		}
		listeners = lns
		handedOff = serve(lns)
		return fail(fmt.Errorf("could not run %s: %w", req.exe, execErr))
	}

	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
wait:
	for {
		select {
		case s := <-sig:
			log.Printf("received %s, stopping servers", s)
			break wait
		case <-stop:
			log.Printf("shutdown requested, stopping servers")
			break wait
		case req := <-upgrades:
			// A stop requested at the same time wins.
			if stopping() {
				req.result <- errors.New("the daemon is shutting down")
				log.Printf("shutdown requested, stopping servers")
				break wait
			}
			err := reexec(req)
			log.Printf("upgrade: %v; still running %s", err, app.Version)
			req.result <- err
		}
	}
	// A second signal skips the graceful wait.
	go func() {
		<-sig
		log.Printf("forced exit")
		os.Exit(1)
	}()
	cancel()
	srv.EndKills()
	rem.Close()
	cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
	sh.Close(cctx)
	ccancel()
	// Starts are refused from here on; Stops still reach the state while
	// the servers drain, and once they have, commands are refused and
	// the state is written. A Stop accepted meanwhile answers once that
	// write is done, which the HTTP shutdown below waits for; streams stay
	// open until then.
	sup.Shutdown(srv.CloseCommands)
	sctx, scancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer scancel()
	_ = httpSrv.Shutdown(sctx)
	log.Printf("bye")
	return nil
}

// acquireLock guarantees a single daemon per state directory.
func acquireLock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, paths.FileMode)
	if err != nil {
		return nil, err
	}
	// Clients test the lock with a brief shared hold (client.DaemonRunning),
	// so a moment's contention is retried before giving up.
	for tries := 0; ; tries++ {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if tries == 5 {
			f.Close()
			return nil, fmt.Errorf("%w (lock %s)", ErrAlreadyRunning, paths.ShortenHome(path))
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = f.Truncate(0)
	_, _ = f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	return f, nil
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// copyPorts reports the ports of the worktree copies saved in stateDir,
// which the starting daemon must not assign to configured servers, only
// when it takes over in place (upgrade): a cold start does not restore
// copies, so their ports are free again.
func copyPorts(stateDir string, upgrade bool) func(port int) bool {
	if !upgrade {
		return func(int) bool { return false }
	}
	return supervisor.SavedTemporaryPorts(stateDir)
}

// refreshInstalledSkill reports whether this daemon is the account's main
// one, with the default config and state, which the installed skill names.
func refreshInstalledSkill(cfgPath string) bool {
	return paths.Default(cfgPath, paths.StateDir())
}

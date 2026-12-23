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
	"github.com/padmk/portside/internal/stopmark"
	"github.com/padmk/portside/internal/supervisor"
	"github.com/padmk/portside/internal/tailnet"
	"github.com/padmk/portside/web"
)

// ErrAlreadyRunning means another daemon holds the state directory's lock.
var ErrAlreadyRunning = errors.New("another daemon is already running")

// Run blocks until the daemon is asked to stop. It returns ErrAlreadyRunning
// when another daemon owns the state directory, and nil without serving
// while a deliberate stop is in effect: whatever starts a daemon explicitly
// removes the stop marker first, so only a start by the service manager
// finds it.
func Run(cfgPath string) error {
	stateDir := paths.StateDir()
	if err := os.MkdirAll(stateDir, paths.DirMode); err != nil {
		return err
	}
	lock, err := acquireLock(filepath.Join(stateDir, paths.LockName))
	if err != nil {
		return err
	}
	defer lock.Close()
	raiseFileLimit()
	if m := stopmark.Read(); m != stopmark.None {
		log.Printf("not starting: the daemon was stopped on purpose (%s); `%s daemon start` starts it", m, app.ID)
		return nil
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
	// Every run an earlier daemon left is known, with its port, before this
	// one chooses any port: its listener's, a server's automatic one or a
	// temporary copy's, and before it admits any start.
	inv := supervisor.ReadInventory(stateDir)
	// Without the list of run directories no run is known: this daemon
	// would choose ports that live runs hold and restore servers that run.
	// It chooses no port and starts nothing (known limit L47).
	if err := inv.Listed(); err != nil {
		return err
	}
	held, saved := inv.Ports(), supervisor.SavedTemporaryPorts(stateDir)
	avoid := func(port int) bool { return held(port) || saved(port) }
	// Save automatic ports first; an invalid file is reported by
	// LoadRecoverable. A run whose spec.json cannot be read holds a port
	// nobody knows, so no automatic port is saved while one is left.
	var portsErr error
	if len(inv.Unreadable()) == 0 {
		_, portsErr = config.LoadAssignedPorts(cfgPath, avoid)
	}
	cfg, configErr := config.LoadRecoverable(cfgPath, stateDir)
	if configErr != nil {
		log.Printf("config: %v; using recovered settings", configErr)
	} else if portsErr != nil {
		log.Printf("config: saving automatic ports: %v", portsErr)
	}
	for _, w := range cfg.Warnings {
		log.Printf("config: %s", w)
	}

	listeners, err := listenConfigured(cfg, cfgPath, stateDir, avoid)
	if err != nil {
		return err
	}

	// The dashboard host is new on every start, so a page another program
	// served on the old one while the port was free (a service worker, say)
	// has no hold on it.
	creds, err := server.LoadCredentials(stateDir)
	if err != nil {
		return fmt.Errorf("credentials: %w", err)
	}
	sup := supervisor.Open(cfg, stateDir, inv)
	dock := docker.NewMonitor(sup, supervisor.SampleInterval, func() string { return sup.Config().DockerStart })
	dock.UseStateDir(stateDir)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var once sync.Once
	stop := make(chan struct{})
	// shutdown ends the main loop. From its first call, whatever decided
	// the stop (a request or a signal), no server
	// starts, and the servers keep running for the next daemon (detach):
	// no signal reaches them.
	shutdown := func() {
		once.Do(func() {
			sup.BeginShutdown()
			close(stop)
		})
	}
	// A stop requested over the API is deliberate unless a restart
	// follows: its marker is written before the route answers (MarkStop),
	// so a client that finds the daemon gone also finds the marker. A stop
	// of everything wrote its own marker before it asked, and stops the
	// servers itself once it holds the lock this daemon releases.
	ts := tailnet.NewCache(time.Minute)
	sup.SetTailnet(ts.SelfAddrs)
	dock.SetTailnet(ts.SelfAddrs)
	rem := remote.New(cfg.Port, stateDir, ts)
	sup.SetPortRelease(rem.Release)
	sup.SetForwarded(rem.Forwarded)
	rem.SetLocalWant(sup.WantsPort)
	sh := share.New(cfg.Port, stateDir, ts)
	sh.SetNotifier(sup.NotifyUser)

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
		MarkStop:      stopmark.MarkDetach,
		Shutdown:      shutdown,
		Remote:        rem,
		Share:         sh,
	})
	sh.SetHandler(srv.PeerHandler())

	// Recover before serving: a request handled earlier could overwrite the
	// state file the previous daemon saved.
	sup.Recover()
	httpSrv := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second, ConnContext: server.ConnContext}
	for _, ln := range listeners {
		go func(ln net.Listener) {
			if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("http: %v", err)
				shutdown()
			}
		}(ln)
	}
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

	go boundLog(ctx, os.Stderr)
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

	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sig)
	select {
	case s := <-sig:
		log.Printf("received %s, stopping; servers keep running", s)
	case <-stop:
		log.Printf("shutdown requested")
	}
	// A second signal skips the graceful wait.
	go func() {
		<-sig
		log.Printf("forced exit")
		os.Exit(1)
	}()
	// A signal detaches.
	shutdown()
	cancel()
	rem.Close()
	cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
	sh.Close(cctx)
	ccancel()
	// Starts are refused; Stops still reach the state. Then commands are
	// refused and the state is written. A Stop accepted meanwhile answers once that write
	// is done, which the HTTP shutdown below waits for; streams stay open
	// until then.
	sup.Shutdown(srv.CloseCommands)
	sctx, scancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer scancel()
	_ = httpSrv.Shutdown(sctx)
	log.Printf("bye")
	return nil
}

// Lock takes this state directory's daemon.lock for a command that acts
// on the run directories while no daemon runs (`daemon stop --all`). A
// daemon that holds it a moment (one the service manager started, which
// exits at once while the stop marker exists) is waited for up to five
// seconds.
func Lock() (*os.File, error) {
	path := filepath.Join(paths.StateDir(), paths.LockName)
	deadline := time.Now().Add(5 * time.Second)
	for {
		f, err := acquireLock(path)
		if err == nil || !errors.Is(err, ErrAlreadyRunning) || time.Now().After(deadline) {
			return f, err
		}
		time.Sleep(100 * time.Millisecond)
	}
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

// refreshInstalledSkill reports whether this daemon is the account's main
// one, with the default config and state, which the installed skill names.
func refreshInstalledSkill(cfgPath string) bool {
	return paths.Default(cfgPath, paths.StateDir())
}

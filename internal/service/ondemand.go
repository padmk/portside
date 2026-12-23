package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/paths"
)

// ErrNoOnDemand means the system has no service manager that starts the
// daemon without the login service being installed.
var ErrNoOnDemand = errors.New("no on-demand start on this system")

const (
	// demandWatch bounds how long a start on demand is watched for a daemon
	// that exits; clients wait as long for it to answer.
	demandWatch = 10 * time.Second
	// demandPoll is the pause between two looks at the job.
	demandPoll = 100 * time.Millisecond
	// launchctlWait bounds one launchctl command.
	launchctlWait = 10 * time.Second
)

// launchctl runs launchctl, which a session's PATH may lack, and returns its
// output.
func launchctl(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, launchctlWait)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/bin/launchctl", args...).CombinedOutput()
	if err != nil {
		err = fmt.Errorf("launchctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), err
}

// demandLabel names the launchd job of this state directory's daemon.
func demandLabel() string {
	sum := sha256.Sum256([]byte(filepath.Clean(paths.StateDir())))
	return app.ServiceLabel + ".daemon." + hex.EncodeToString(sum[:4])
}

func guiDomain() string { return "gui/" + strconv.Itoa(os.Getuid()) }

func demandTarget() string { return guiDomain() + "/" + demandLabel() }

// StartOnDemand has launchd start a daemon for this process's config and
// state directory with env, when the login service does not run it. The
// daemon is then no descendant of the client that needed it: tools such as
// coding agents kill what descends from a session when the session ends, and
// that took the daemon and every server with it.
//
// The job is loaded for this start only: launchd neither starts it at login
// nor again after it exits. The channel delivers the daemon's exit within
// demandWatch (nil for a clean one). It fails when ctx ends first, without a
// GUI login (a Mac reached only over SSH) and, with ErrNoOnDemand, outside
// macOS.
func StartOnDemand(ctx context.Context, env []string) (<-chan error, error) {
	if runtime.GOOS != "darwin" {
		return nil, ErrNoOnDemand
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	if err := os.MkdirAll(paths.StateDir(), paths.DirMode); err != nil {
		return nil, err
	}
	// Loading the job again ends a daemon it runs, so clients that start one
	// at the same time take turns.
	turn, err := demandTurn(ctx)
	if err != nil {
		return nil, err
	}
	serving, err := loadDemandJob(ctx, exe, env)
	if err != nil || serving {
		turn.Close()
		return nil, err
	}
	exited := make(chan error, 1)
	go watchDemandJob(context.WithoutCancel(ctx), turn, exited)
	return exited, nil
}

// demandTurn waits for the lock that StartOnDemand holds until the daemon
// it started holds its own.
func demandTurn(ctx context.Context) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(paths.StateDir(), paths.LaunchLockName), os.O_CREATE|os.O_RDWR, paths.FileMode)
	if err != nil {
		return nil, err
	}
	for deadline := time.Now().Add(demandWatch); ; time.Sleep(demandPoll) {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if ctx.Err() != nil {
			f.Close()
			return nil, ctx.Err()
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, fmt.Errorf("another command is starting the daemon: %w", err)
		}
	}
}

// loadDemandJob writes the job's definition and loads it, which starts the
// daemon. serving means another start brought a daemon up first. A job still
// running without a daemon.lock is a daemon on its way out or in; it is
// waited for.
func loadDemandJob(ctx context.Context, exe string, env []string) (serving bool, err error) {
	for deadline := time.Now().Add(demandWatch); ; time.Sleep(demandPoll) {
		if paths.LockHeld(filepath.Join(paths.StateDir(), paths.LockName)) {
			return true, nil
		}
		out, err := launchctl(ctx, "print", demandTarget())
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if err != nil {
			break // not loaded
		}
		if ended, _ := jobEnded(out); ended {
			// The definition may have changed since, such as the binary's path.
			if _, err := launchctl(ctx, "bootout", demandTarget()); err != nil {
				return false, err
			}
			break
		}
		if time.Now().After(deadline) {
			return false, errors.New("the daemon's launchd job runs without serving")
		}
	}
	// launchd would create the log readable by others.
	log, err := os.OpenFile(paths.DaemonLog(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, paths.FileMode)
	if err != nil {
		return false, err
	}
	log.Close()
	file := filepath.Join(paths.StateDir(), paths.LaunchJobName)
	if err := paths.WriteFile(file, []byte(demandPlist(exe, env))); err != nil {
		return false, err
	}
	_, err = launchctl(ctx, "bootstrap", guiDomain(), file)
	return false, err
}

// watchDemandJob releases turn once the started daemon holds daemon.lock or
// its job ended, and delivers an exit within demandWatch. It outlives the
// request that needed the daemon. launchd is not asked while the lock is
// held: the daemon runs.
func watchDemandJob(ctx context.Context, turn *os.File, exited chan<- error) {
	defer turn.Close()
	for deadline := time.Now().Add(demandWatch); time.Now().Before(deadline); time.Sleep(demandPoll) {
		if paths.LockHeld(filepath.Join(paths.StateDir(), paths.LockName)) {
			turn.Close()
			continue
		}
		out, err := launchctl(ctx, "print", demandTarget())
		if err != nil {
			continue
		}
		if ended, failed := jobEnded(out); ended {
			exited <- failed
			return
		}
	}
}

var (
	jobState = regexp.MustCompile(`(?m)^\tstate = (.+)$`)
	jobExit  = regexp.MustCompile(`(?m)^\tlast (?:exit code|terminating signal) = (.+)$`)
)

// jobEnded reads `launchctl print`: whether the job ran and ended, and the
// error it ended with. A job launchd has yet to start has not ended.
func jobEnded(out string) (ended bool, failed error) {
	if m := jobState.FindStringSubmatch(out); m == nil || m[1] != "not running" {
		return false, nil
	}
	for _, m := range jobExit.FindAllStringSubmatch(out, -1) {
		switch m[1] {
		case "(never exited)":
			return false, nil
		case "0":
		default:
			return true, fmt.Errorf("the daemon exited: %s", m[1])
		}
		ended = true
	}
	return ended, nil
}

// demandPlist is the launchd job that runs exe as the daemon once, with env
// and this process's config and state directory. What the daemon opened for
// the user, such as an editor, outlives it.
func demandPlist(exe string, env []string) string {
	config, state := app.Env("CONFIG")+"=", app.Env("STATE_DIR")+"="
	vars := slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		return strings.HasPrefix(kv, config) || strings.HasPrefix(kv, state)
	})
	vars = append(vars, config+paths.ConfigFile(), state+paths.StateDir())
	return agentPlist(demandLabel(), exe, vars, "\n  <key>AbandonProcessGroup</key><true/>")
}

// ForgetOnDemand unloads the job of StartOnDemand and removes its
// definition; a daemon the job runs ends as after `daemon stop`.
func ForgetOnDemand() {
	if runtime.GOOS != "darwin" {
		return
	}
	file := filepath.Join(paths.StateDir(), paths.LaunchJobName)
	if _, err := os.Stat(file); err != nil {
		return
	}
	_, _ = launchctl(context.Background(), "bootout", demandTarget())
	_ = os.Remove(file)
}

// Package service registers the daemon with the OS so it starts at login:
// a launchd agent on macOS, a systemd user unit on Linux.
package service

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/paths"
)

// Status describes the installed service.
type Status struct {
	Installed bool
	Running   bool
	File      string
	Detail    string
}

// executable is the binary the service definition starts: this one, by
// the PATH link to it when there is one.
func executable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	if strings.Contains(exe, "/go-build") {
		return "", errors.New("refusing to install a temporary `go run` binary; build or install it first")
	}
	// A link on PATH to this binary, such as Homebrew's bin entry, outlives
	// an upgrade that replaces the versioned file it points to.
	if p, err := exec.LookPath(app.ID); err == nil && filepath.IsAbs(p) {
		if r, err := filepath.EvalSymlinks(p); err == nil && r == exe {
			return p, nil
		}
	}
	return exe, nil
}

// File returns the path of the service definition.
func File() string {
	home, _ := os.UserHomeDir()
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "LaunchAgents", app.ServiceLabel+".plist")
	}
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "systemd", "user", Unit())
}

// ErrNoSystemd means this Linux system does not run systemd, so there is
// no user service manager to register the daemon with.
var ErrNoSystemd = errors.New("this system does not run systemd")

// Supported reports whether this system has a service manager that Install
// can use: launchd on macOS, a running systemd on Linux.
func Supported() bool {
	switch runtime.GOOS {
	case "darwin":
		return true
	case "linux":
		return systemdRunning()
	}
	return false
}

// systemdRunning reports whether systemd is the init system, the check
// sd_booted(3) makes, and systemctl is installed.
func systemdRunning() bool {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return false
	}
	st, err := os.Stat("/run/systemd/system")
	return err == nil && st.IsDir()
}

// NoSystemdHint explains how to start the daemon at login without systemd.
func NoSystemdHint() string {
	exe, err := executable()
	if err != nil {
		exe = app.ID
	}
	return fmt.Sprintf(`This system does not run systemd, so there is no login service to install.
Start the daemon from your shell profile instead, for example in ~/.profile:

    %[1]s daemon start >/dev/null 2>&1

or have your init system (OpenRC, runit, s6) run "%[1]s daemon" as your user.
Without either, any %[2]s command starts the daemon when it is needed.
`, exe, app.ID)
}

// Install writes the service definition and starts it. On Linux without
// systemd it returns ErrNoSystemd.
func Install(configPath string) error {
	if runtime.GOOS == "linux" && !systemdRunning() {
		return ErrNoSystemd
	}
	exe, err := executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(paths.StateDir(), paths.DirMode); err != nil {
		return err
	}
	file := File()
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	switch runtime.GOOS {
	case "darwin":
		return installLaunchd(exe, file, configPath)
	case "linux":
		return installSystemd(exe, file, configPath)
	}
	return fmt.Errorf("services are not supported on %s", runtime.GOOS)
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

func installLaunchd(exe, file, configPath string) error {
	if err := os.WriteFile(file, []byte(launchdPlist(exe, configPath)), 0o644); err != nil {
		return err
	}
	_ = exec.Command("launchctl", "bootout", launchdTarget()).Run()
	ForgetOnDemand() // the service runs the daemon from now on
	return run("launchctl", "bootstrap", guiDomain(), file)
}

// launchdPlist is the launchd agent that runs exe as the daemon for
// configPath and this process's state directory.
func launchdPlist(exe, configPath string) string {
	return agentPlist(app.ServiceLabel, exe,
		[]string{app.Env("CONFIG") + "=" + configPath, app.Env("STATE_DIR") + "=" + paths.StateDir()},
		"\n  <key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>")
}

// agentPlist is a launchd agent that runs exe as the daemon when it is
// loaded, with the variables env and further keys.
func agentPlist(label, exe string, env []string, keys string) string {
	var vars strings.Builder
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		fmt.Fprintf(&vars, "<key>%s</key><string>%s</string>", xmlEscape(k), xmlEscape(v))
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>%s</string>
  <key>ProgramArguments</key>
  <array><string>%s</string><string>daemon</string></array>
  <key>EnvironmentVariables</key>
  <dict>%s</dict>
  <key>RunAtLoad</key><true/>%s
  <key>ProcessType</key><string>Interactive</string>
  <key>ExitTimeOut</key><integer>60</integer>
  <key>StandardOutPath</key><string>%s</string>
  <key>StandardErrorPath</key><string>%s</string>
</dict>
</plist>
`, xmlEscape(label), xmlEscape(exe), vars.String(), keys,
		xmlEscape(paths.DaemonLog()), xmlEscape(paths.DaemonLog()))
}

// installSystemd writes the user unit. It is wanted by default.target, so
// it also runs without a desktop (over SSH, with lingering); on a desktop it
// is ordered after graphical-session.target, but not part of it, so ending
// the desktop session leaves its servers running. That ordering does not
// give it DISPLAY: the desktop has to import its session variables into the
// user manager (most do with `systemctl --user import-environment` or
// `dbus-update-activation-environment --systemd` at session start), and
// importSessionEnv does so from the CLI.
func installSystemd(exe, file, configPath string) error {
	if err := os.WriteFile(file, []byte(systemdUnit(exe, configPath)), 0o644); err != nil {
		return err
	}
	importSessionEnv()
	if err := run("systemctl", "--user", "daemon-reload"); err != nil {
		return err
	}
	return run("systemctl", "--user", "enable", "--now", Unit())
}

// systemdUnit is the user unit that runs exe as the daemon for configPath
// and this process's state directory.
func systemdUnit(exe, configPath string) string {
	return fmt.Sprintf(`[Unit]
Description=%s dev server manager
After=graphical-session.target

[Service]
ExecStart=%s daemon
Environment=%s=%s
Environment=%s=%s
Restart=on-failure
KillMode=mixed
TimeoutStopSec=60

[Install]
WantedBy=default.target
`, app.Name, strconv.Quote(exe), app.Env("CONFIG"), strconv.Quote(configPath),
		app.Env("STATE_DIR"), strconv.Quote(paths.StateDir()))
}

// Unit is the systemd user unit's name.
func Unit() string { return app.ID + ".service" }

// Journaled reports whether the daemon of this state directory is systemd's
// to run, so its output is in the user journal: the unit is installed for
// this state directory and not stopped (running, starting or failed, so the
// output of a start that failed is found too).
func Journaled() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	if _, err := exec.LookPath("journalctl"); err != nil {
		return false
	}
	if !OwnsState() {
		return false
	}
	out, err := exec.Command("systemctl", "--user", "show", "-p", "ActiveState", "--value", Unit()).Output()
	state := strings.TrimSpace(string(out))
	return err == nil && state != "" && state != "inactive"
}

// manage runs a service manager command; tests replace it, so no test
// reaches the account's service manager.
var manage = run

// Uninstall stops the service and removes its definition. When the
// service manager keeps the service (a failed `launchctl bootout`, or a
// failed `systemctl disable --now` that leaves the unit enabled or
// active) it fails and keeps the definition; a service that was not
// loaded is removed.
func Uninstall() error {
	file := File()
	switch runtime.GOOS {
	case "darwin":
		if err := manage("launchctl", "bootout", launchdTarget()); err != nil && manage("launchctl", "print", launchdTarget()) == nil {
			return fmt.Errorf("the login service is still loaded: %w", err)
		}
	case "linux":
		if err := manage("systemctl", "--user", "disable", "--now", Unit()); err != nil &&
			(manage("systemctl", "--user", "is-enabled", "--quiet", Unit()) == nil || manage("systemctl", "--user", "is-active", "--quiet", Unit()) == nil) {
			return fmt.Errorf("the login service is still enabled or running: %w", err)
		}
	}
	if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if runtime.GOOS == "linux" {
		_ = manage("systemctl", "--user", "daemon-reload") // the unit file is gone; a stale cache only lists it
	}
	return nil
}

// Query reports whether the service is installed and running.
func Query() Status {
	st := Status{File: File()}
	if _, err := os.Stat(st.File); err == nil {
		st.Installed = true
	}
	switch runtime.GOOS {
	case "darwin":
		out, err := exec.Command("launchctl", "print", launchdTarget()).Output()
		if err == nil {
			st.Running = strings.Contains(string(out), "state = running")
		}
	case "linux":
		out, _ := exec.Command("systemctl", "--user", "is-active", Unit()).Output()
		st.Detail = strings.TrimSpace(string(out))
		st.Running = st.Detail == "active"
	}
	return st
}

// launchdTarget is the agent's service target in the user's GUI domain.
func launchdTarget() string {
	return guiDomain() + "/" + app.ServiceLabel
}

// Owns reports whether the installed service runs the daemon for configPath
// with this process's state directory and the configured port, so starting
// the service starts the daemon that a client with these settings talks to.
// A service installed before it pinned the state directory runs with the
// default one.
func Owns(configPath string) bool {
	if os.Getenv(app.Env("PORT")) != "" {
		return false
	}
	data, err := os.ReadFile(File())
	if err != nil {
		return false
	}
	cfg, ok := unitEnv(string(data), app.Env("CONFIG"))
	return ok && cfg == configPath && ownsState(string(data))
}

// OwnsState reports whether the installed service runs the daemon of this
// process's state directory. A service installed before it pinned the state
// directory runs with the default one.
func OwnsState() bool {
	data, err := os.ReadFile(File())
	return err == nil && ownsState(string(data))
}

// ownsState reports whether the service definition def runs the daemon of
// this process's state directory.
func ownsState(def string) bool {
	state, ok := unitEnv(def, app.Env("STATE_DIR"))
	if !ok {
		return paths.Default(paths.DefaultConfigFile(), paths.StateDir())
	}
	return filepath.Clean(state) == filepath.Clean(paths.StateDir())
}

// unitEnv returns the value the service definition sets for the
// environment variable key.
func unitEnv(def, key string) (string, bool) {
	switch runtime.GOOS {
	case "darwin":
		prefix := "<key>" + key + "</key><string>"
		i := strings.Index(def, prefix)
		if i < 0 {
			return "", false
		}
		rest := def[i+len(prefix):]
		before, _, ok := strings.Cut(rest, "</string>")
		if !ok {
			return "", false
		}
		return strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&").Replace(before), true
	case "linux":
		for line := range strings.SplitSeq(def, "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(line), "Environment="+key+"="); ok {
				if u, err := strconv.Unquote(v); err == nil {
					return u, true
				}
				return v, true
			}
		}
	}
	return "", false
}

// sessionEnv are the variables a daemon needs from the desktop session to
// show notifications and open editors and terminals.
var sessionEnv = []string{"DISPLAY", "WAYLAND_DISPLAY", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "XDG_SESSION_TYPE"}

// importSessionEnv copies the desktop session's variables that this process
// has into the systemd user manager, so the service gets them when it
// starts. Desktops that import them themselves make this a no-op. A display
// forwarded over SSH is left out: it ends with the SSH session.
func importSessionEnv() {
	var names []string
	for _, k := range sessionEnv {
		if os.Getenv(k) == "" || (k == "DISPLAY" && !localDisplay()) {
			continue
		}
		names = append(names, k)
	}
	if len(names) == 0 {
		return
	}
	_ = exec.Command("systemctl", append([]string{"--user", "import-environment"}, names...)...).Run()
}

// localDisplay reports whether DISPLAY names this computer's own display
// rather than one forwarded over SSH (`ssh -X` sets localhost:10.0 and the
// like, with SSH_CONNECTION).
func localDisplay() bool {
	d := os.Getenv("DISPLAY")
	if d == "" || os.Getenv("SSH_CONNECTION") != "" {
		return false
	}
	host, _, _ := strings.Cut(d, ":")
	return host == "" || strings.HasPrefix(host, "/") || host == "unix"
}

// MissingDisplay reports, on Linux, whether this process runs in a desktop
// session (a local DISPLAY or a WAYLAND_DISPLAY) while the running
// service's daemon has neither, so it cannot show notifications or open
// windows.
func MissingDisplay() bool {
	if runtime.GOOS != "linux" || (!localDisplay() && (os.Getenv("WAYLAND_DISPLAY") == "" || os.Getenv("SSH_CONNECTION") != "")) {
		return false
	}
	out, err := exec.Command("systemctl", "--user", "show", "-p", "MainPID", "--value", Unit()).Output()
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 0 {
		return false
	}
	has, known := HasDisplay(pid)
	return known && !has
}

// HasDisplay reports whether process pid runs with a DISPLAY or
// WAYLAND_DISPLAY (Linux), which desktop notifications need; known is false
// when its environment cannot be read.
func HasDisplay(pid int) (has, known bool) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/environ")
	if err != nil {
		return false, false
	}
	for kv := range strings.SplitSeq(string(data), "\x00") {
		if k, v, _ := strings.Cut(kv, "="); (k == "DISPLAY" || k == "WAYLAND_DISPLAY") && v != "" {
			return true, true
		}
	}
	return false, true
}

// Start starts the installed service's daemon if it is not running.
func Start() error {
	switch runtime.GOOS {
	case "darwin":
		return run("launchctl", "kickstart", launchdTarget())
	case "linux":
		importSessionEnv()
		return run("systemctl", "--user", "start", Unit())
	}
	return fmt.Errorf("services are not supported on %s", runtime.GOOS)
}

// Restart stops the service's daemon, if it runs, and starts it again.
func Restart() error {
	switch runtime.GOOS {
	case "darwin":
		return run("launchctl", "kickstart", "-k", launchdTarget())
	case "linux":
		importSessionEnv()
		return run("systemctl", "--user", "restart", Unit())
	}
	return fmt.Errorf("services are not supported on %s", runtime.GOOS)
}

func run(name string, args ...string) error {
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// LingerOff reports whether systemd ends the account's user services at
// logout (Linux only), so the daemon neither outlives a session nor starts at
// boot. It is false when this cannot be determined.
func LingerOff() bool { return linger() == "no" }

// LingerOn reports whether systemd keeps the account's user services running
// without a session and starts them at boot (Linux only).
func LingerOn() bool { return linger() == "yes" }

// linger is loginctl's Linger value for this account, "" when unknown.
func linger() string {
	if runtime.GOOS != "linux" {
		return ""
	}
	user := os.Getenv("USER")
	if user == "" {
		return ""
	}
	out, err := exec.Command("loginctl", "show-user", user, "-p", "Linger").Output()
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.TrimSpace(string(out)), "Linger=")
}

// MenuBarAppStartsDaemon reports whether the macOS menu bar app opens at
// login, which starts the daemon too. The app records that setting in its
// preferences.
func MenuBarAppStartsDaemon() bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	out, err := exec.Command("defaults", "read", app.MenuBarAppID, "launchAtLogin").Output()
	return err == nil && strings.TrimSpace(string(out)) == "1"
}

package remote

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/client"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/tui/ui"
	"github.com/padmk/portside/internal/viewfmt"
)

// execDoneMsg is the end of a command the terminal UI suspended for.
type execDoneMsg struct {
	what string
	err  error
}

// RestartOff is why `:restart-daemon` does nothing: it replaces the
// daemon of this computer with this binary's, unless that would downgrade it.
func RestartOff(env *ui.Env) string {
	if why := daemonOff(env); why != "" {
		return why
	}
	if v := env.State.Daemon.Version; app.Newer(v) {
		return fmt.Sprintf("the daemon runs %s, newer than this command (%s); downgrades are not supported", ui.VersionLabel(v), ui.VersionLabel(app.Version))
	}
	return ""
}

func daemonOff(env *ui.Env) string {
	switch {
	case env.Session.Remote():
		return "only on this computer; :on local returns"
	case env.State == nil || !env.Connected:
		return "not connected to the daemon"
	}
	return ""
}

// runCLI suspends the terminal UI and runs this binary with args in the
// same config and state (the environment carries them), then waits for
// enter so its output can be read. It ends with the program (ui.Process).
func runCLI(env *ui.Env, what string, args ...string) tea.Cmd {
	exe, err := os.Executable()
	if err != nil {
		return ui.Notice(ui.LevelError, what+": "+err.Error())
	}
	script := `"$0" "$@"; status=$?; printf '\n[exit %s] Press enter to return to the terminal UI ' "$status"; read _; exit $status`
	cmd := exec.Command("/bin/sh", append([]string{"-c", script, exe}, args...)...) //nolint:noctx // ui.Process hangs it up when the UI ends
	return ui.Exec(&ui.Process{Ctx: env.ProgramContext(), Cmd: cmd}, func(err error) tea.Msg {
		return execDoneMsg{what: what, err: err}
	})
}

// daemonLines are the daemon's details: version, process, port, uptime,
// files, the dashboard's address and where the token is.
func daemonLines(env *ui.Env, now time.Time) [][2]string {
	st := env.State
	if st == nil {
		return [][2]string{{"Daemon", "not connected yet"}}
	}
	d, cfg := st.Daemon, st.Config
	version := ui.VersionLabel(d.Version)
	switch {
	case env.Session.Remote():
	case app.Older(d.Version):
		version += " (this command is " + ui.VersionLabel(app.Version) + "; :restart-daemon replaces it)"
	case app.Newer(d.Version):
		version += " (newer than this command, " + ui.VersionLabel(app.Version) + ")"
	}
	out := [][2]string{}
	if env.Session.Remote() {
		out = append(out, [2]string{"Computer", viewfmt.PlainText(env.Session.Computer)})
	}
	out = append(out,
		[2]string{"Version", version},
		[2]string{"Process", "pid " + strconv.Itoa(d.PID)},
		[2]string{"Port", strconv.Itoa(d.Port)},
	)
	if !d.StartedAt.IsZero() {
		out = append(out, [2]string{"Uptime", uptime(now.Sub(d.StartedAt)) + " (since " + d.StartedAt.Local().Format("Jan 2 15:04") + ")"})
	}
	cfgPath := cfg.PathDisplay
	if cfgPath == "" {
		cfgPath = cfg.Path
	}
	out = append(out, [2]string{"Config", viewfmt.PlainText(cfgPath)})
	if cfg.StateDir != "" {
		out = append(out, [2]string{"State", viewfmt.PlainText(paths.ShortenHome(cfg.StateDir))})
	}
	if env.Session.Remote() {
		return out
	}
	out = append(out, [2]string{"Dashboard", client.DashboardURL(d.Port) + " (`" + app.ID + " open` signs a browser in)"})
	if cfg.StateDir != "" {
		out = append(out, [2]string{"Token", paths.ShortenHome(filepath.Join(cfg.StateDir, paths.TokenName)) + " (requests are signed with it; it is never sent)"})
	}
	return out
}

// uptime is a duration in its two largest units: "3d 4h", "2h 5m", "40s".
func uptime(d time.Duration) string {
	d = max(0, d.Round(time.Second))
	days, hours, mins := int(d/(24*time.Hour)), int(d/time.Hour)%24, int(d/time.Minute)%60
	switch {
	case days > 0:
		return fmt.Sprintf("%dd %dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("%dh %dm", hours, mins)
	case mins > 0:
		return fmt.Sprintf("%dm %ds", mins, int(d/time.Second)%60)
	}
	return fmt.Sprintf("%ds", int(d/time.Second))
}

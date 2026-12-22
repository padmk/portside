package shimclient

import (
	"errors"
	"slices"
	"testing"

	"github.com/padmk/portside/internal/shim"
)

// The Linux launcher's choices and readings, pure so they run on every
// platform. The launch through systemd-run itself is checked by the Linux
// service end to end.

func TestChooseLauncher(t *testing.T) {
	cases := []struct {
		name               string
		manager, inService bool
		stateDir           string
		want               string // "" for a refusal
	}{
		{"user manager", true, false, "/home/u/.local/state/x", shim.LaunchScope},
		{"user manager from a service", true, true, "/home/u/.local/state/x", shim.LaunchScope},
		{"user manager, $ in the state directory", true, false, "/home/u/$x", ""},
		{"service without a user manager", false, true, "/var/lib/x", ""},
		{"no systemd", false, false, "/data/$x", shim.LaunchPlain},
	}
	for _, tc := range cases {
		l, err := chooseLauncher(tc.manager, tc.inService, tc.stateDir)
		if l.Mode != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("%s: %+v, %v; want %q", tc.name, l, err, tc.want)
		}
	}
	if _, err := chooseLauncher(false, true, "/x"); !errors.Is(err, errInService) {
		t.Errorf("a service without a user manager: %v, want the fail-closed message", err)
	}
}

func TestLauncherArgv(t *testing.T) {
	const id = "0123456789abcdef"
	if got := (Launcher{Mode: shim.LaunchPlain}).argv("/bin/x", id, "/s/"+id); !slices.Equal(got, []string{"/bin/x", "shim", "/s/" + id}) {
		t.Errorf("plain argv %q", got)
	}
	want := []string{"systemd-run", "--user", "--scope", "--quiet", "--collect", "-p", "OOMPolicy=continue",
		"--unit=" + shim.ScopeUnit(id), "--", "/bin/x", "shim", "/s/" + id}
	if got := (Launcher{Mode: shim.LaunchScope}).argv("/bin/x", id, "/s/"+id); !slices.Equal(got, want) {
		t.Errorf("scope argv %q, want %q", got, want)
	}
}

// A systemd that refuses OOMPolicy for scopes gets launches without it. A
// scope that failed for another reason decides nothing, so the next launch
// asks again.
func TestLauncherLeavesOutARefusedOOMPolicy(t *testing.T) {
	failed := errors.New("exit status 1")
	answers := []struct {
		out string
		err error
	}{
		{"Failed to connect to bus: No medium found\n", failed},
		{"Unknown assignment: OOMPolicy=continue\n", failed},
	}
	asked := 0
	l := Launcher{Mode: shim.LaunchScope, oom: &oomProbe{try: func() (string, error) {
		a := answers[asked]
		asked++
		return a.out, a.err
	}}}
	for i, want := range []bool{true, false, false} {
		if got := slices.Contains(l.argv("/bin/x", "0123456789abcdef", "/s/x"), oomPolicy); got != want {
			t.Errorf("launch %d: with OOMPolicy %v, want %v", i+1, got, want)
		}
	}
	if asked != 2 {
		t.Errorf("asked systemd %d times, want 2", asked)
	}
}

func TestPopulated(t *testing.T) {
	cases := []struct {
		text     string
		want, ok bool
	}{
		{"populated 1\nfrozen 0\n", true, true},
		{"populated 0\nfrozen 0\n", false, true},
		{"frozen 0\n", false, false},
		{"populated x\n", false, false},
	}
	for _, tc := range cases {
		got, err := populated(tc.text)
		if got != tc.want || (err == nil) != tc.ok {
			t.Errorf("populated(%q) = %v, %v", tc.text, got, err)
		}
	}
}

func TestRuntimeDir(t *testing.T) {
	if got := runtimeDir("", 1000); got != "/run/user/1000" {
		t.Errorf("default runtime dir %q", got)
	}
	if got := runtimeDir("/tmp/r", 1000); got != "/tmp/r" {
		t.Errorf("runtime dir from the environment %q", got)
	}
}

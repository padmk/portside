package supervisor

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// processStart identifies a process by its start time, as ps prints it in
// the C locale so that the text does not depend on the daemon's locale. It
// returns "" when the process does not exist or ps does not answer within
// psWait.
func processStart(pid int) string { return psStart(pid, cLocaleEnv()) }

// psWait bounds a ps call that reads one process's start time.
const psWait = 5 * time.Second

func psStart(pid int, env []string) string {
	ctx, cancel := context.WithTimeout(context.Background(), psWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.Join(strings.Fields(string(out)), " ")
}

func cLocaleEnv() []string {
	return append(os.Environ(), "LC_ALL=C", "LC_TIME=C", "LANG=C")
}

const startLayout = "Mon Jan 2 15:04:05 2006"

// sameStart reports whether the live process pid has the start time saved
// for it earlier. Older daemons saved it in their own locale; such a value
// is compared with ps in the current locale, so a process whose saved time
// cannot be confirmed never counts as the same.
func sameStart(pid int, saved string) bool {
	now := processStart(pid)
	if now == "" || saved == "" {
		return false
	}
	saved = strings.Join(strings.Fields(saved), " ")
	if now == saved {
		return true
	}
	if _, err := time.Parse(startLayout, saved); err == nil {
		return false
	}
	return psStart(pid, os.Environ()) == saved
}

// ProcessStarts is ProcessStart for several processes with one ps call;
// a process that does not exist is left out.
func ProcessStarts(ctx context.Context, pids []int) map[int]string {
	out := map[int]string{}
	if len(pids) == 0 {
		return out
	}
	list := make([]string, len(pids))
	for i, pid := range pids {
		list[i] = strconv.Itoa(pid)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ps", "-o", "pid=,lstart=", "-p", strings.Join(list, ","))
	cmd.Env = cLocaleEnv()
	// ps exits with 1 when one of the processes has gone; the others are
	// still printed.
	text, _ := cmd.Output()
	for line := range strings.Lines(string(text)) {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		if pid, err := strconv.Atoi(f[0]); err == nil {
			out[pid] = strings.Join(f[1:], " ")
		}
	}
	return out
}

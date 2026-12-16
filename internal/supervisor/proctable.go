package supervisor

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

// procSample is one row of `ps`: parent, process group, resident memory in
// bytes and CPU percent.
type procSample struct {
	ppid int
	pgid int
	rss  int64
	cpu  float64
}

// sampleProcesses reads the process table once. It works on macOS and Linux.
func sampleProcesses(ctx context.Context) map[int]procSample {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-A", "-o", "pid=,ppid=,pgid=,rss=,%cpu=").Output()
	if err != nil {
		return nil
	}
	res := make(map[int]procSample, 512)
	for line := range strings.SplitSeq(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		pgid, err3 := strconv.Atoi(f[2])
		rss, err4 := strconv.ParseInt(f[3], 10, 64)
		cpu, err5 := strconv.ParseFloat(strings.Replace(f[4], ",", ".", 1), 64)
		if err := errors.Join(err1, err2, err3, err4, err5); err != nil {
			continue // a row this parser does not know; the rest still count
		}
		res[pid] = procSample{ppid: ppid, pgid: pgid, rss: rss * 1024, cpu: cpu}
	}
	return res
}

// procIndex finds a run's processes in one process table: the children of
// each pid, and the members of each process group.
type procIndex struct {
	children map[int][]int
	group    map[int][]int
}

func indexProcesses(table map[int]procSample) procIndex {
	idx := procIndex{children: make(map[int][]int, len(table)), group: make(map[int][]int, len(table))}
	for pid, s := range table {
		idx.children[s.ppid] = append(idx.children[s.ppid], pid)
		idx.group[s.pgid] = append(idx.group[s.pgid], pid)
	}
	return idx
}

// treeUsage sums CPU and memory over the run whose process group is root:
// root, every member of its group (also one whose parent exited) and all of
// their descendants. alive is false when none of them is in the table.
func treeUsage(table map[int]procSample, idx procIndex, root int) (cpu float64, mem int64, alive bool) {
	stack := slices.Clone(idx.group[root])
	if _, ok := table[root]; ok {
		stack = append(stack, root)
	}
	if len(stack) == 0 {
		return 0, 0, false
	}
	seen := map[int]bool{}
	for len(stack) > 0 {
		p := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[p] {
			continue
		}
		seen[p] = true
		s := table[p]
		cpu += s.cpu
		mem += s.rss
		stack = append(stack, idx.children[p]...)
	}
	return cpu, mem, true
}

// inProcessTree reports whether pid belongs to the run whose process group
// is root: it, or one of its ancestors, is root or a member of root's group.
func inProcessTree(table map[int]procSample, pid, root int) bool {
	for hops := 0; pid > 1 && hops < 64; hops++ {
		if pid == root {
			return true
		}
		p, ok := table[pid]
		if !ok {
			return false
		}
		if p.pgid == root {
			return true
		}
		pid = p.ppid
	}
	return false
}

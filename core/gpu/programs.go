package gpu

import (
	"os"
	"strconv"
)

// Programs are a process and all it has started, by their numbers, with when
// each began: numbers are used again.
//
// One that waits in the kernel for a card that failed does not end, not even when
// it is killed. So whoever starts programs on a card again and again, as a health
// check does, has to ask whether the last ones are still there. Otherwise they
// pile up until the machine has no memory left.
type Programs map[int]string

// ProgramsOf finds them while the process runs. Once it has ended, nobody knows
// any more what it started.
func ProgramsOf(pid uint32) Programs { return programs("/proc", int(pid)) }

func programs(proc string, first int) Programs {
	started := map[string][]int{}
	list, _ := os.ReadDir(proc)
	for _, e := range list {
		if pid, err := strconv.Atoi(e.Name()); err == nil {
			if f := stat(proc, pid); f != nil {
				started[f[1]] = append(started[f[1]], pid)
			}
		}
	}
	out := Programs{}
	for todo := []int{first}; len(todo) > 0; todo = todo[1:] {
		pid := todo[0]
		if at := began(proc, pid); at != "" && out[pid] == "" {
			out[pid] = at
			todo = append(todo, started[strconv.Itoa(pid)]...)
		}
	}
	return out
}

// Kill ends those that still run in the container's cgroup, and nothing outside
// of it, whoever has their numbers by now. A runtime's own helper is outside, too,
// like gVisor's: containerd ends that one when it deletes the command.
func (p Programs) Kill(cgroup string) {
	for pid, at := range p {
		x, err := os.FindProcess(pid) // holds on to the process, so that another one with its number is never the one that is killed
		if err != nil {
			continue
		}
		if began("/proc", pid) == at && inside("/proc", pid, cgroup) {
			_ = x.Kill()
		}
		_ = x.Release()
	}
}

// inside reports whether a process is in a cgroup or in one below it.
func inside(proc string, pid int, cgroup string) bool {
	in := map[string]bool{}
	addCgroups(in, line(proc, strconv.Itoa(pid), "cgroup"))
	return in[cgroup]
}

// Hang reports whether one of them is still there. Asked a moment after Kill.
func (p Programs) Hang() bool { return p.hang("/proc") }

func (p Programs) hang(proc string) bool {
	for pid, at := range p {
		f := stat(proc, pid)
		if f == nil || f[19] != at {
			continue
		}
		// One that ended and whose end nobody asks for stays in the list as "Z". So does the first thread of one whose others hang.
		if threads, _ := strconv.Atoi(f[17]); f[0] != "Z" || threads > 1 {
			return true
		}
	}
	return false
}

package fixes

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/lu2000luk/kild/core/initsys"
)

// Checks (D399) are the only commands Kild runs by itself to find out why
// something failed. They are chosen by id, and what they start is written here:
// nothing from a browser, a model or an error's text ever becomes a command.
// There is no shell. A pipe's filter is done in Go, on the program's lines.

// Program is one program of a check.
type Program struct {
	Argv []string
	Keep string // only the lines this matches, in any case
	Head int    // then only the first n lines
	Tail int    // or only the last n
	// Aside: the check answers without it too, so when it fails or is not
	// installed the check goes on and its exit code does not count.
	Aside bool
	// Finds: it exits with 1 when it finds nothing, which is an answer and no failure.
	Finds bool
}

// String is the program as a person would type it, its filter included.
func (p Program) String() string {
	var b strings.Builder
	for i, a := range p.Argv {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(quote(a))
	}
	if p.Keep != "" {
		b.WriteString(" | grep -iE " + quote(p.Keep))
	}
	if p.Head > 0 {
		fmt.Fprintf(&b, " | head -n %d", p.Head)
	}
	if p.Tail > 0 {
		fmt.Fprintf(&b, " | tail -n %d", p.Tail)
	}
	return b.String()
}

func quote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_=/.,:%+") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Check is one look at a machine.
type Check struct {
	ID    string
	Title string // what it looks at
	Root  bool   // it needs root; the others run as nobody
	Port  bool   // it needs a port number
	run   func(init initsys.Kind, port string) []Program
	line  func(out string) string // the line that matters in its output (lines.go); nil or "": the first one
	none  string                  // what it means when nothing is printed
	// newest: its output is a log, so the end of it matters.
	newest bool
}

// ErrPort is a run without a valid port for a check that needs one.
var ErrPort = errors.New("this check needs a port: a whole number from 1 to 65535")

// Programs is what the check starts on a machine with this init system, in order.
func (c Check) Programs(init initsys.Kind, port string) ([]Program, error) {
	if c.Port && !validPort(port) {
		return nil, ErrPort
	}
	if !c.Port {
		port = ""
	}
	return c.run(init, port), nil
}

// Commands is Programs to read; {1} stands for a port that is not known yet.
func (c Check) Commands(init initsys.Kind, port string) []string {
	if c.Port && !validPort(port) {
		port = "{1}"
	}
	var out []string
	for _, p := range c.run(init, port) {
		out = append(out, p.String())
	}
	return out
}

// Anywhere is what the check starts on a machine whose init system is not
// known here, and whether that is one of these commands or all of them.
func (c Check) Anywhere() (commands []string, oneOf bool) {
	for i, init := range []initsys.Kind{initsys.Systemd, initsys.OpenRC, initsys.Runit} {
		for _, l := range c.Commands(init, "") {
			if !slices.Contains(commands, l) {
				commands, oneOf = append(commands, l), i > 0
			}
		}
	}
	return commands, oneOf
}

// Log reports whether its output is a log, which matters from its end.
func (c Check) Log() bool { return c.newest }

// CheckByID is the check with this id.
func CheckByID(id string) (Check, bool) { c, ok := checks[id]; return c, ok }

// Checks is every check, by id.
func Checks() []Check {
	out := make([]Check, 0, len(checks))
	for _, c := range checks {
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b Check) int { return strings.Compare(a.ID, b.ID) })
	return out
}

func validPort(s string) bool {
	n, err := strconv.Atoi(s)
	return err == nil && n >= 1 && n <= 65535 && strconv.Itoa(n) == s
}

// one is a check of a single program.
func one(argv ...string) func(initsys.Kind, string) []Program {
	return each(Program{Argv: argv})
}

func each(ps ...Program) func(initsys.Kind, string) []Program {
	return func(initsys.Kind, string) []Program { return ps }
}

// dmesg is the last n lines of the kernel's log that match keep.
func dmesg(keep string, n int) Program {
	return Program{Argv: []string{"dmesg"}, Keep: keep, Tail: n}
}

// serviceLog is the end of a service's log, where this init system keeps it.
func serviceLog(svc string, n int) func(initsys.Kind, string) []Program {
	return func(init initsys.Kind, _ string) []Program {
		if f := init.LogFile(svc); f != "" {
			return []Program{{Argv: []string{"tail", "-n", strconv.Itoa(n), f}}}
		}
		return []Program{{Argv: []string{"journalctl", "-u", svc, "-n", strconv.Itoa(n), "--no-pager"}}}
	}
}

const noKernelLine = "The kernel's log says nothing about it"

var checks = byID(
	Check{ID: "cpu", Title: "Processor", run: one("lscpu"), line: cpuLine},
	Check{ID: "cpu-arch", Title: "Processor type", run: one("uname", "-m"), line: archLine},
	// ^flags: since Linux 5.6 an Intel processor has a second line for each thread, "vmx flags".
	Check{ID: "cpu-virtualization", Title: "Virtualization", line: virtLine, run: each(Program{Argv: []string{"grep", "-cE", "^flags.*(vmx|svm)", "/proc/cpuinfo"}, Finds: true})},

	Check{ID: "memory-top", Title: "Memory", line: memoryLine, run: each( // BusyBox' ps can't sort
		Program{Argv: []string{"free", "-h"}}, Program{Argv: []string{"ps", "-eo", "pid,comm,rss", "--sort=-rss"}, Head: 15, Aside: true})},
	Check{ID: "memory-kernel", Title: "Memory and kernel log", Root: true, line: memoryLine,
		run: each(Program{Argv: []string{"free", "-h"}}, dmesg("", 30))},
	Check{ID: "disk-space", Title: "Disk space", line: diskLine,
		run: each(Program{Argv: []string{"df", "-h", "/", "/var/lib"}}, Program{Argv: []string{"df", "-i", "/", "/var/lib"}})},
	Check{ID: "disk-space-agent", Title: "Disk space of the agent", line: diskLine, run: one("df", "-h", "/var/lib/kild-agent")},
	Check{ID: "mounts", Title: "Mounted disks", line: mountsLine, none: "No NFS, ext4 or xfs disk is mounted",
		run: each(Program{Argv: []string{"findmnt", "-t", "nfs,nfs4,ext4,xfs"}, Finds: true})},
	Check{ID: "process-limits", Title: "Process limits", line: limitsLine, run: one("sysctl", "kernel.pid_max", "kernel.threads-max")},

	Check{ID: "kernel-disks", Title: "Kernel log: disks", Root: true, line: lastLine, none: noKernelLine, newest: true, run: each(dmesg("i/o error|ext4|nvme|ata", 20))},
	Check{ID: "kernel-remount", Title: "Kernel log: file systems", Root: true, line: lastLine, none: noKernelLine, newest: true, run: each(dmesg("remount|EXT4-fs error|I/O error", 20))},
	Check{ID: "kernel-security", Title: "Kernel log: AppArmor and seccomp", Root: true, line: lastLine, none: noKernelLine, newest: true, run: each(dmesg("apparmor|seccomp", 20))},

	Check{ID: "cgroup-version", Title: "Version of cgroups", line: cgroupVersionLine, run: one("stat", "-fc", "%T", "/sys/fs/cgroup")},
	Check{ID: "cgroup-controllers", Title: "Controllers of cgroups", line: controllersLine, run: one("cat", "/sys/fs/cgroup/cgroup.controllers")},
	// The first setting exists on Ubuntu only.
	Check{ID: "user-namespaces", Title: "User namespaces", Root: true, line: usernsLine, run: each(
		Program{Argv: []string{"sysctl", "kernel.apparmor_restrict_unprivileged_userns", "user.max_user_namespaces"}, Aside: true}, dmesg("userns", 5))},

	Check{ID: "clock", Title: "Clock", line: clockLine, run: func(init initsys.Kind, _ string) []Program {
		if init != initsys.Systemd {
			return []Program{{Argv: []string{"date", "-u"}}}
		}
		return []Program{{Argv: []string{"timedatectl", "status"}}}
	}},
	// resolvectl is there only with systemd-resolved; the lookup answers either way. It lists every container's network.
	Check{ID: "dns", Title: "Name lookup", line: dnsLine, none: "registry-1.docker.io could not be looked up", run: each(
		Program{Argv: []string{"resolvectl", "status"}, Head: 40, Aside: true}, Program{Argv: []string{"getent", "hosts", "registry-1.docker.io"}})},
	Check{ID: "internet", Title: "Internet", line: pingLine, run: one("ping", "-n", "-c", "3", "-W", "2", "1.1.1.1")},
	// -q: no settings of any user.
	Check{ID: "registry-reachable", Title: "Docker Hub", line: httpLine,
		run: one("curl", "-q", "-sSI", "--max-time", "8", "https://registry-1.docker.io/v2/")},
	Check{ID: "listeners", Title: "Ports in use", Root: true, line: listenersLine, run: one("ss", "-ltnup")},
	Check{ID: "listeners-port", Title: "Who uses the port", Root: true, Port: true, line: listenerLine,
		run: func(_ initsys.Kind, port string) []Program {
			return []Program{{Argv: []string{"ss", "-ltnup", "sport = :" + port}}}
		}},

	Check{ID: "containerd-log", Title: "Log of containerd", Root: true, line: logLine, none: "The log is empty", newest: true, run: serviceLog("containerd", 100)},
	Check{ID: "incus-log", Title: "Log of Incus", Root: true, line: logLine, none: "The log is empty", newest: true, run: serviceLog("incus", 50)},
	Check{ID: "kild-db-users", Title: "Who has Kild's database open", Root: true, line: lsofLine, none: "No program has it open",
		// Every program that uses it holds this one of its files. BusyBox' lsof lists all files of all programs.
		run: each(Program{Argv: []string{"lsof", "-nP", "/var/lib/kild/kild.db"}, Keep: `^COMMAND|kild\.db`, Finds: true})},
)

func byID(cs ...Check) map[string]Check {
	out := make(map[string]Check, len(cs))
	for _, c := range cs {
		if _, dup := out[c.ID]; dup {
			panic("fixes: two checks are called " + c.ID)
		}
		out[c.ID] = c
	}
	return out
}

package build

// Limits for builds (D393). LimitsFor is the only place that works out what a
// build may have. limited.go holds a build to it: BuildKit's own options for
// steps do nothing in a rootless daemon, which is what nearly every server has
// (moby/buildkit util/rootless/specconv), and Railpack's frontend ignores them.

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

var (
	setLimitCPU = config.NewFloat("builder.limits.cpu", 0, buildScopes, buildGroup, config.ClientVisible(), config.UnitOf("vCPU"), config.Range(0, 256), config.StepOf(0.25), config.ZeroMeans("No limit"), config.WidgetOf("build-limit"),
		config.Desc("CPU of one build", "The most processor time one build may use, all its steps together. It counts for builds in microVMs (builder.isolation) too, instead of builder.microvm.cpu. It does not count for GitHub Actions, GitLab CI and Forgejo, which build on their own machines. A build with a limit keeps its own BuildKit cache, so the first one after setting it is slower. No project gets more than builder.limits.max_cpu."))
	setLimitMemory = config.NewInt("builder.limits.memory", 0, buildScopes, buildGroup, config.ClientVisible(), config.UnitOf("bytes"), config.Range(0, 1<<40), config.ZeroMeans("No limit"), config.WidgetOf("build-limit"),
		config.Desc("Memory of one build", "The most memory one build may use, all its steps together. A build that needs more is ended and says so, instead of making everything on this machine slow. It counts for builds in microVMs (builder.isolation) too, instead of builder.microvm.memory. It does not count for GitHub Actions, GitLab CI and Forgejo, which build on their own machines. No project gets more than builder.limits.max_memory."))
	setLimitMaxCPU = config.NewFloat("builder.limits.max_cpu", 0, buildGroup, config.ClientVisible(), config.UnitOf("vCPU"), config.Range(0, 256), config.StepOf(0.25), config.ZeroMeans("No upper bound"), config.WidgetOf("build-limit"),
		config.Desc("Most CPU a project may give a build", "The upper bound of builder.limits.cpu on this server. No workspace, project or environment gets past it, and a build without a limit of its own gets this one."))
	setLimitMaxMemory = config.NewInt("builder.limits.max_memory", 0, buildGroup, config.ClientVisible(), config.UnitOf("bytes"), config.Range(0, 1<<40), config.ZeroMeans("No upper bound"), config.WidgetOf("build-limit"),
		config.Desc("Most memory a project may give a build", "The upper bound of builder.limits.memory on this server. No workspace, project or environment gets past it, and a build without a limit of its own gets this one."))
	setLimitPids = config.NewInt("builder.limits.pids", 16384, buildGroup, config.IsAdvanced(), config.Range(256, 4_000_000),
		config.Desc("Processes of a build with limits", "The most processes and threads a build may have at a time when it has a limit for CPU or memory. In a microVM builder.microvm.pids counts instead."))
	setLimitStop = config.NewDuration("builder.limits.stop_timeout", 15*time.Second, buildGroup, config.IsAdvanced(), config.UnitOf("ms"), config.Range(1000, 600_000),
		config.Desc("Starting and ending a build with limits", "How long Kild waits for a build to be put under its limits, and at its end for what is left of it to be gone. What is still there is ended before the next one."))
	setLimitSample = config.NewDuration("builder.limits.sample_interval", time.Second, buildGroup, config.IsAdvanced(), config.UnitOf("ms"), config.Range(100, 60_000),
		config.Desc("Measuring a build with limits", "How often Kild looks at the memory of a build with limits. The most it saw is the last line of the build's log."))
)

// BuildKit and what it starts need this much, and a microVM is not smaller either.
const (
	minBuildMemory = 512 << 20
	minBuildCPU    = 250
)

// Machine is what the machine that builds has. 0: nobody knows.
type Machine struct {
	CPUMillis   uint32
	MemoryBytes uint64
}

// Limit is how much of one thing a build may have, and why.
type Limit struct {
	Value uint64      // thousandths of a vCPU, or bytes. 0: no limit
	Key   string      // the setting that counts
	Ref   *config.Ref // where it is set; nil: for the whole server
	Asked uint64      // what the project asks for, when it gets something else

	set    bool     // by somebody, so not a default
	locked string   // the file or variable it is set in, which no command changes
	off    []string // how to have no limit at all
}

// Limits is what a build may have.
type Limits struct {
	CPU, Memory Limit
	Notes       []string // for its log: what was asked for and is not given
}

// MaxLimits is the server's upper bound of a build, in thousandths of a vCPU
// and in bytes. 0: none.
func MaxLimits(cfg *config.Resolver) (cpu, memory uint64) {
	return uint64(setLimitMaxCPU.Get(cfg, config.Instance) * 1000), uint64(setLimitMaxMemory.Get(cfg, config.Instance)) //nolint:gosec // bounded by config
}

// Pids is how many processes and threads a build with limits may have.
func Pids(cfg *config.Resolver) uint32 { return uint32(setLimitPids.Get(cfg, config.Instance)) } //nolint:gosec // bounded by config

// StopTimeout is how long to wait for a build to be gone.
func StopTimeout(cfg *config.Resolver) time.Duration { return setLimitStop.Get(cfg, config.Instance) }

// Any says whether there is a limit at all.
func (l Limits) Any() bool { return l.CPU.Value > 0 || l.Memory.Value > 0 }

// LimitsFor works out what a build in chain may have on machine m. The most
// specific builder.limits.* counts, up to the server's upper bound and to what
// the machine has. vm: the build is in a microVM, which always has a size:
// builder.microvm.* where no limit is set.
func LimitsFor(cfg *config.Resolver, chain config.Chain, m Machine, vm bool) (Limits, error) {
	var l Limits
	for _, d := range []*config.Def{setLimitCPU.Def, setLimitMemory.Def, setLimitMaxCPU.Def, setLimitMaxMemory.Def} {
		if bad := cfg.Refused(d); len(bad) > 0 { // the resolver goes on without it, and this build would have no limit
			return l, refuse("%s is %q in %s, which is not a value it takes, so nothing was built: %w. Correct it there and restart kild", d.Key, fmt.Sprint(bad[0].Value), bad[0].Where, bad[0].Err)
		}
	}
	for _, d := range []*config.Def{setLimitCPU.Def, setLimitMemory.Def, setLimitMaxCPU.Def, setLimitMaxMemory.Def} {
		v := os.Getenv(d.EnvName()) // the resolver reads "8GB" as 8
		if _, err := strconv.ParseFloat(strings.TrimSpace(v), 64); v != "" && err != nil {
			return l, refuse("the environment variable %s is %q, and %s takes a plain number of %s, so nothing was built. Correct it and restart kild", d.EnvName(), v, d.Key, d.Unit)
		}
	}
	one := func(own, limit, most *config.Def, unit float64, least, has uint64, text func(uint64) string) Limit {
		read := func(d *config.Def, c config.Chain) Limit {
			r := cfg.Resolve(d.Key, c)
			f, _ := r.Value.(float64)
			out := Limit{Value: uint64(f * unit), Key: d.Key, set: r.Source != config.FromDefault}
			if r.Ref != nil && r.Ref.Scope != config.ScopeInstance {
				out.Ref = r.Ref
			} else {
				out.locked = r.Locked
			}
			return out
		}
		x, bound := read(limit, chain), read(most, config.Instance)
		var off []string
		for _, y := range []Limit{x, bound} { // both: without the one the other counts
			if y.Value > 0 {
				off = append(off, y.command(0))
			}
		}
		if x.Value == 0 && vm {
			x = read(own, chain)
		}
		asked := x.Value
		switch {
		case bound.Value > 0 && (asked == 0 || asked > bound.Value):
			if x.set && asked > 0 {
				l.Notes = append(l.Notes, fmt.Sprintf("%s asks for %s, and this server gives a build %s at most (%s)", x.Key, text(asked), text(bound.Value), bound.Key))
			}
			bound.set = x.set && asked > 0 // the size of a microVM nobody chose may still shrink
			x = bound
		case asked == 0:
			return Limit{}
		}
		if x.Value < least {
			l.Notes = append(l.Notes, fmt.Sprintf("%s is %s, and BuildKit does not work with less than %s, so the build gets that", x.Key, text(x.Value), text(least)))
			x.Value = least
		}
		if has >= least && x.Value > has && x.Key != own.Key { // how much a microVM may be is up to c/microvm
			l.Notes = append(l.Notes, fmt.Sprintf("%s is %s, and this machine has %s, so the build may use all of it", x.Key, text(x.Value), text(has)))
			x.Value = has
		}
		if asked != x.Value {
			x.Asked = asked
		}
		x.off = off
		return x
	}
	l.CPU = one(setCPU.Def, setLimitCPU.Def, setLimitMaxCPU.Def, 1000, minBuildCPU, uint64(m.CPUMillis), cpus)
	l.Memory = one(setMemory.Def, setLimitMemory.Def, setLimitMaxMemory.Def, 1, minBuildMemory, m.MemoryBytes, size)
	return l, nil
}

func cpus(millis uint64) string {
	if millis == 1000 {
		return "1 vCPU"
	}
	return fmt.Sprintf("%g vCPUs", float64(millis)/1000)
}

// where is "builder.limits.cpu, set for the project prj_1".
func (l Limit) where() string {
	if l.Ref == nil {
		return l.Key
	}
	return l.Key + ", set for the " + string(l.Ref.Scope) + " " + l.Ref.ID
}

// command sets the limit where it is set now.
func (l Limit) command(value uint64) string {
	if l.locked != "" {
		if l.locked == "instance.yaml" {
			return fmt.Sprintf("%s: %d in instance.yaml and a restart of kild", l.Key, value)
		}
		return fmt.Sprintf("the environment variable %s=%d and a restart of kild", l.locked, value)
	}
	c := fmt.Sprintf("kild config set %s %d", l.Key, value)
	if l.Ref != nil {
		c += " --scope " + string(l.Ref.Scope) + " --id " + l.Ref.ID
	}
	return c
}

// String is the line in the build's log: "at most 2 vCPUs (…) and 4 GiB of memory (…)".
func (l Limits) String() string {
	var s []string
	if l.CPU.Value > 0 {
		s = append(s, cpus(l.CPU.Value)+" ("+l.CPU.where()+")")
	}
	if l.Memory.Value > 0 {
		s = append(s, size(l.Memory.Value)+" of memory ("+l.Memory.where()+")")
	}
	return "at most " + strings.Join(s, " and ")
}

// Used is the last line of a build's log: the most memory it had, in bytes, and
// its processors on average, in thousandths of a vCPU. "" when nobody measured it.
func (l Limits) Used(memory, cpu uint64) string {
	if memory == 0 {
		return ""
	}
	of := func(l Limit, text func(uint64) string) string {
		if l.Value == 0 {
			return ""
		}
		return " of " + text(l.Value)
	}
	s := "The build used at most " + size(memory) + of(l.Memory, size) + " of memory"
	if cpu > 0 {
		s += fmt.Sprintf(", and %s on average", cpus(cpu/10*10)+of(l.CPU, func(v uint64) string { return fmt.Sprintf("%g", float64(v)/1000) }))
	}
	return s
}

// Refuse is the error of a build that has limits nothing here can hold it to.
// It says so and builds nothing: a limit that does nothing is worse than none.
func (l Limits) Refuse(why string) error {
	off := append(slices.Clone(l.CPU.off), l.Memory.off...)
	return refuse("this build may have %s, and nothing here can hold it to that, so nothing was built: %s. To build without a limit: %s", l, strings.TrimRight(why, ". "), strings.Join(off, " and "))
}

// more is a value worth trying after this one was not enough, 0 when the
// machine or the server's upper bound does not allow more.
func (l Limit) more(most uint64) uint64 {
	if most == 0 {
		return l.Value * 2
	}
	if next := min(l.Value*2, most); next > l.Value {
		return next
	}
	return 0
}

// machineFull is for a build that lost a process although it was within its limit, or had none.
const machineFull = "This machine ran out of memory, and the kernel ended one of the build's processes to free some. No limit of the build was the reason. Let fewer builds run at the same time (Parallel builds of the builder in Settings, Components), stop something else on this machine, or give builds less than is free (builder.limits.memory)"

// OutOfMemory says why the kernel ended a build that was at its limit, and what
// to do. machine is all the memory there is.
func (l Limits) OutOfMemory(cfg *config.Resolver, machine uint64) string {
	m := l.Memory
	most := machine
	if b := uint64(setLimitMaxMemory.Get(cfg, config.Instance)); b > 0 && m.Key == setLimitMemory.Key && (most == 0 || b < most) { //nolint:gosec // bounded by config
		most = b
	}
	how := ""
	switch next := m.more(most); {
	case next > 0:
		how = fmt.Sprintf("Raise it, for example to %s with %s,", size(next), m.command(next))
	case most == machine:
		how = "That is all this machine has, so build on a bigger one"
	default:
		how = fmt.Sprintf("That is the most this server gives a build (%s), which an administrator can raise,", setLimitMaxMemory.Key)
	}
	return fmt.Sprintf("The build ran out of memory, and the kernel ended one of its processes. It may have %s (%s). %s or make the build use less, such as with fewer parallel jobs", size(m.Value), m.where(), how)
}

package cgroup

import (
	"errors"
	"fmt"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// buildsDir holds a cgroup for every build that has limits (D393).
const buildsDir = "/kild-builds"

// BuildDir is a build's cgroup from the root of the hierarchy. Its limits are
// there and its processes are below it: one with children may have none itself.
func BuildDir(id string) string { return path.Join(buildsDir, id) }

// Build is a build and what it may have. 0: no limit.
type Build struct {
	ID          string // "<install>.<build>": two Kilds on one machine leave each other's builds alone
	PID         int    // everything it starts from now on is limited too
	Owner       int    // the user the process has to be of
	CPUMillis   uint32
	MemoryBytes uint64
	Pids        uint32
	Live        []string // the ids of all builds of this install that run: what is left of others is ended
}

// Builds puts builds under their limits. Only root may.
type Builds struct{ mu sync.Mutex }

var buildID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`) // no "..", as it is a directory

func (b Build) limits() (set []Limit) {
	if b.CPUMillis > 0 {
		set = append(set, Limit{File: "cpu.max", Value: CPUMax(b.CPUMillis), Must: true})
	}
	if b.MemoryBytes > 0 {
		set = append(set, Limit{File: "memory.max", Value: strconv.FormatUint(b.MemoryBytes, 10), Must: true},
			Limit{File: "memory.swap.max", Value: "0"}) // no file: no swap. With swap a build over its limit makes the whole machine slow instead
	}
	if b.Pids > 0 {
		set = append(set, Limit{File: "pids.max", Value: strconv.FormatUint(uint64(b.Pids), 10), Must: true})
	}
	return set
}

// leftover says whether the cgroup name is of a build of the same install that does not run any more.
func (b Build) leftover(name string) bool {
	install, _, _ := strings.Cut(b.ID, ".")
	return strings.HasPrefix(name, install+".") && name != b.ID && !slices.Contains(b.Live, name)
}

func owned(pid, owner int) error {
	uid, err := userOf(pid)
	if err != nil {
		return fmt.Errorf("the build's process %d is not on this machine: %w", pid, err)
	}
	if uid != owner {
		return fmt.Errorf("process %d is of the user %d, and only builds of the user %d are limited here", pid, uid, owner)
	}
	return nil
}

// Limit makes the build's cgroup and moves its process there. stop is how long
// processes of builds that are gone may take to end.
func (s *Builds) Limit(b Build, stop time.Duration) error {
	if !buildID.MatchString(b.ID) {
		return fmt.Errorf("%q is not the id of a build: letters, digits, \".\", \"_\" and \"-\"", b.ID)
	}
	if b.PID <= 1 {
		return fmt.Errorf("%d is not a process of a build", b.PID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	dir := BuildDir(b.ID)
	left, _ := os.ReadDir(abs(buildsDir))
	until := time.Now().Add(stop) // for all of them together
	for _, d := range left {
		if d.IsDir() && b.leftover(d.Name()) {
			_ = End(BuildDir(d.Name()), time.Until(until)) // it is tried again before the next build
		}
	}
	err := Make(dir, b.limits())
	if err == nil {
		err = Make(path.Join(dir, "daemon"), nil)
	}
	if err == nil { // only now: ending the others may have taken a while, and the number may be another process's
		err = owned(b.PID, b.Owner)
	}
	if err == nil {
		err = Move(path.Join(dir, "daemon"), b.PID)
	}
	if err != nil {
		_ = End(dir, stop)
	}
	return err
}

// End ends the build's processes and removes its cgroup.
func (s *Builds) End(id string, stop time.Duration) error {
	if !buildID.MatchString(id) {
		return fmt.Errorf("%q is not the id of a build", id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return End(BuildDir(id), stop)
}

// userOf is the user a process runs as.
func userOf(pid int) (uid int, err error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return 0, err
	}
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) > 2 && f[0] == "Uid:" {
			return strconv.Atoi(f[2]) // the effective one
		}
	}
	return 0, errors.New("the kernel does not say whose process it is")
}

package cgroup

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestBuildLimits(t *testing.T) {
	got := func(b Build) (s []string) {
		for _, l := range b.limits() {
			s = append(s, l.File+"="+l.Value)
		}
		return s
	}
	if s := got(Build{}); s != nil {
		t.Errorf("no limits: %q", s)
	}
	if s := got(Build{CPUMillis: 1500}); !slices.Equal(s, []string{"cpu.max=150000 100000"}) {
		t.Errorf("CPU: %q", s)
	}
	if s := got(Build{MemoryBytes: 1 << 30, Pids: 100}); !slices.Equal(s, []string{"memory.max=1073741824", "memory.swap.max=0", "pids.max=100"}) {
		t.Errorf("memory: %q", s)
	}
}

// Only what is left of the same install's builds is ended.
func TestLeftover(t *testing.T) {
	b := Build{ID: "ins_a.dep_1.lim_1", Live: []string{"ins_a.dep_1.lim_1", "ins_a.dep_2.lim_2"}}
	for name, want := range map[string]bool{"ins_a.dep_1.lim_1": false, "ins_a.dep_2.lim_2": false, "ins_a.dep_1.lim_0": true, "ins_b.dep_3.lim_3": false, "ins_ab.dep_4.lim_4": false, "other": false} {
		if b.leftover(name) != want {
			t.Errorf("%s: %t", name, !want)
		}
	}
}

// The agent takes ids and processes from the server, and it is root.
func TestBuildsRefuse(t *testing.T) {
	var s Builds
	for _, id := range []string{"", ".", "..", "../system.slice", "a/b", "a\x00", ".a", strings.Repeat("a", 129)} {
		if err := s.Limit(Build{ID: id, PID: 4242}, time.Second); err == nil || !strings.Contains(err.Error(), "is not the id of a build") {
			t.Errorf("limit %q: %v", id, err)
		}
		if err := s.End(id, time.Second); err == nil {
			t.Errorf("end %q", id)
		}
	}
	for _, pid := range []int{-1, 0, 1} {
		if err := s.Limit(Build{ID: "dep_1.lim_2", PID: pid}, time.Second); err == nil || !strings.Contains(err.Error(), "is not a process of a build") {
			t.Errorf("pid %d: %v", pid, err)
		}
	}
}

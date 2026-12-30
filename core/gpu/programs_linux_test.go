package gpu

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// All that a command started is found and ended, and nothing else is.
func TestPrograms(t *testing.T) {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Fatal(err)
	}
	here := map[string]bool{}
	if addCgroups(here, string(data)); len(here) == 0 {
		t.Skip("these programs are in no cgroup, so none of them would be ended")
	}
	other, cmd := exec.Command("sleep", "600"), exec.Command("sh", "-c", "sleep 600 & sleep 600 | cat")
	if err := errors.Join(other.Start(), cmd.Start()); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = other.Process.Kill()
		_ = other.Wait()
	}()
	var p Programs
	end := time.Now().Add(20 * time.Second)
	for len(p) < 4 { // the shell, both sleeps and cat
		if p = ProgramsOf(uint32(cmd.Process.Pid)); time.Now().After(end) { //nolint:gosec // a process's number
			t.Fatalf("of 4 programs %d are found", len(p))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !p.Hang() {
		t.Error("programs that run are not there")
	}
	p.Kill("/kild/k-web") // somebody else's: as if each had its number from a program of that one
	for pid := range p {
		if state := stat("/proc", pid); state == nil || state[0] == "Z" {
			t.Errorf("the program %d is in another cgroup and was ended", pid)
		}
	}
	for cgroup := range here {
		p.Kill(cgroup)
	}
	_ = cmd.Wait()
	for p.Hang() {
		if time.Now().After(end) {
			t.Fatalf("%v did not end", p)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := other.Process.Signal(syscall.Signal(0)); err != nil {
		t.Errorf("a program of somebody else was ended: %v", err)
	}
}

// Only what is in the container's own cgroup is ever ended.
func TestInside(t *testing.T) {
	m := bare(t)
	for pid, c := range []struct {
		file string
		want bool
	}{
		{"0::/kild/k-web\n", true},
		{"0::/kild/k-web/made/by/itself\n", true},
		{"4:memory:/kild/k-web\n0::/\n", true},
		{"0::/kild/k-web-2\n", false},
		{"0::/kild/k-api/kild/k-web\n", false},
		{"0::/kild\n", false},
		{"0::/system.slice/containerd.service\n", false},
		{"0::/\n", false},
	} {
		m.write(fmt.Sprintf("proc/%d/cgroup", pid), c.file)
		if got := inside(m.at("proc"), pid, "/kild/k-web"); got != c.want {
			t.Errorf("a program in %q is in the container's: %v", c.file, got)
		}
		if inside(m.at("proc"), pid, "") {
			t.Errorf("a program in %q is in a cgroup nobody knows", c.file)
		}
	}
	if inside(m.at("proc"), 99, "/kild/k-web") {
		t.Error("a program that ended is in it")
	}
}

// What counts as still there, on a made-up machine: nothing here can make a program that does not end when it is killed.
func TestProgramHangs(t *testing.T) {
	m := bare(t)
	is := func(pid int, state string, parent, threads, began int) {
		m.write(fmt.Sprintf("proc/%d/stat", pid), fmt.Sprintf("%d (sh) S 1 (x) %s %d %s %d 0 %d 0 0\n", pid, state, parent, strings.Repeat("0 ", 14)+"0", threads, began))
	}
	is(10, "S", 1, 1, 500)
	is(11, "D", 10, 1, 510)
	is(12, "S", 11, 1, 520)
	is(13, "D", 1, 1, 530)
	p := programs(m.at("proc"), 10)
	if want := (Programs{10: "500", 11: "510", 12: "520"}); !maps.Equal(p, want) {
		t.Fatalf("it started %v, want %v", p, want)
	}
	for _, c := range []struct {
		what    string
		state   string
		threads int
		began   int
		want    bool
	}{
		{"waits in the kernel", "D", 1, 510, true},
		{"has ended, and nobody asked how", "Z", 1, 510, false},
		{"has ended but for a thread that hangs", "Z", 2, 510, true},
		{"has ended, and its number is another one's", "D", 1, 999, false},
	} {
		is(10, "Z", 1, 1, 500)
		is(12, "Z", 1, 1, 520)
		is(11, c.state, 1, c.threads, c.began)
		if got := p.hang(m.at("proc")); got != c.want {
			t.Errorf("one that %s: still there is %v", c.what, got)
		}
	}
}

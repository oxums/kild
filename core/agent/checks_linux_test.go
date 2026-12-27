package agent

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/fixes"
)

// A check that needs no root has none, though the agent does: no user, no group and no right of root's.
func TestCheckRunsAsNobody(t *testing.T) {
	if !isRoot() {
		t.Skip("only root can run something as nobody: just test-root checks")
	}
	status := fixes.Program{Argv: []string{"cat", "/proc/self/status"}, Keep: "^(uid|gid|groups|capeff):"}
	for root, want := range map[bool]string{
		false: "Uid: 65534 65534 65534 65534 Gid: 65534 65534 65534 65534 Groups: CapEff: 0000000000000000",
		true:  "Uid: 0 0 0 0 Gid: 0 0 0 0 Groups:",
	} {
		r := runPrograms(t.Context(), []fixes.Program{status}, 10*time.Second, 4096, root, findProgram, func() {})
		if got := strings.Join(strings.Fields(string(r.Output)), " "); r.ExitCode != 0 || !strings.HasPrefix(got, want) {
			t.Errorf("a check that needs root %v: exit %d, %s", root, r.ExitCode, got)
		}
	}
}

// Whoever asked is gone: the program ends at once, and so does what it started.
func TestCheckEndsWithItsRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(time.Second, cancel)
	start := time.Now()
	r := runPrograms(ctx, []fixes.Program{{Argv: []string{"sh", "-c", "echo $$; sleep 60 & echo $!; wait"}}}, 30*time.Second, 4096, false, findProgram, func() {})
	pids := strings.Fields(string(r.Output))
	if len(pids) != 2 || time.Since(start) > 10*time.Second {
		t.Fatalf("after %s: %q", time.Since(start), r.Output)
	}
	for _, pid := range pids {
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			stat, err := os.ReadFile("/proc/" + pid + "/stat")
			if err != nil || strings.Contains(string(stat), ") Z ") { // a zombie has ended: nobody collects it in some containers
				break
			}
			if time.Now().After(end) {
				t.Errorf("process %s is still there: %s", pid, stat)
				break
			}
		}
	}
}

package deploy

import (
	"testing"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Right-sizing hears out-of-memory kills through the killed log line: both of
// oomText's forms must read as one.
func TestIsOOMText(t *testing.T) {
	plain := &containerv1.Workload{Spec: &containerv1.WorkloadSpec{Resources: &containerv1.Resources{}}}
	soft := &containerv1.Workload{Spec: &containerv1.WorkloadSpec{Resources: &containerv1.Resources{MemoryBytes: 2 << 30, MemoryHighBytes: 1 << 30}}}
	for _, w := range []*containerv1.Workload{plain, soft} {
		if txt := "Replica 1 was " + lowerFirst(oomText(w, 1<<30)); !IsOOMText(txt) {
			t.Fatalf("%q is not read as an out-of-memory kill", txt)
		}
	}
	if IsOOMText("Replica 1 exited with code 1") {
		t.Fatal("an exit read as an out-of-memory kill")
	}
}

package container

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// The top directory says whether the files were given to a range. It is
// changed last, so a walk that stopped half way is done again.
func TestShiftOwnershipFinishesAnInterruptedWalk(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root to give files away")
	}
	dir := t.TempDir()
	for _, n := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(dir, n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const base, idBase = 1_065_536, 1_000_000
	if err := os.Lchown(filepath.Join(dir, "a"), base+5, base+5); err != nil { // done before the interruption
		t.Fatal(err)
	}
	if err := os.Lchown(filepath.Join(dir, "b"), 5, 5); err != nil {
		t.Fatal(err)
	}
	if err := shiftOwnership(dir, base, idBase); err != nil {
		t.Fatal(err)
	}
	for n, want := range map[string]uint32{".": base, "a": base + 5, "b": base + 5} {
		st, err := os.Lstat(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		if got := st.Sys().(*syscall.Stat_t).Uid; got != want {
			t.Errorf("%s belongs to %d, want %d", n, got, want)
		}
	}
}

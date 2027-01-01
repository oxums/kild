package cgroup

import (
	"os"
	"path/filepath"
	"testing"
)

// What may not go to swap: a service without swap, one that used up its share, and
// a group above them that allows less than they do. One that may use all of it is not counted.
func TestStuck(t *testing.T) {
	root := t.TempDir()
	group := func(dir, most, used, anon string) {
		d := filepath.Join(root, filepath.FromSlash(dir))
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, v := range map[string]string{"memory.swap.max": most, "memory.swap.current": used, "memory.stat": "anon 9000\nfile 9000\nshmem 1\ninactive_anon 1\nactive_anon " + anon + "\nunevictable 8000\n"} {
			if err := os.WriteFile(filepath.Join(d, name), []byte(v+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	is := func(want uint64) {
		t.Helper()
		if got := Stuck(root); got != want {
			t.Errorf("%d are stuck, want %d", got, want)
		}
	}
	is(0)
	group("free", "max", "0", "5000")
	is(0)
	group("none", "0", "0", "100")
	is(101)
	group("none/below", "0", "0", "100") // is in the number above
	is(101)
	group("kild", "max", "0", "9000")
	group("kild/part", "50", "20", "100") // 30 more may go
	is(101 + 71)
	group("kild/full", "50", "60", "100")
	is(101 + 71 + 101)
	group("less", "10", "0", "300")
	group("less/a", "max", "0", "150")
	group("less/b", "0", "0", "20")
	is(101 + 71 + 101 + 291)
	if err := os.MkdirAll(filepath.Join(root, "uncounted", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	is(101 + 71 + 101 + 291)
}

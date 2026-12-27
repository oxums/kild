package kvm

import (
	"os"
	"path/filepath"
	"testing"
)

// A copy as Incus makes it leaves out blocks of 16 MiB that are empty, and
// writes the others in full, however little is in them.
func TestSpace(t *testing.T) {
	name := filepath.Join(t.TempDir(), "root.img")
	f, err := os.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	for _, mib := range []int64{0, 5, 40, 63} { // in the first, the third and the fourth block
		if _, err := f.WriteAt([]byte("data"), mib<<20); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Truncate(200 << 20); err != nil {
		t.Fatal(err)
	}
	var host linuxNet
	if copied, free, ok := host.Space(name); !ok || free == 0 || copied != 48<<20 {
		t.Errorf("%d MiB for a copy, %d bytes free, %v", copied>>20, free, ok)
	}
	if copied, free, ok := host.Space(filepath.Dir(name)); !ok || free == 0 || copied != 0 {
		t.Errorf("a directory: %d, %d, %v", copied, free, ok)
	}
	if _, _, ok := host.Space(name + ".gone"); ok {
		t.Error("there is no such file")
	}
}

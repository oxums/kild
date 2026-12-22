package container

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/plugins/volume/dir"
	imagevol "github.com/lu2000luk/kild/plugins/volume/image"
)

// TestBlockVolume: a VM gets the disk image of a volume that is leased to it,
// from any of the roots. Everything else is refused, and a volume of
// directories says which driver is needed and how the service gets it.
func TestBlockVolume(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	c := Config{VolumeRoot: first, VolumeRoots: []string{"", "relative", second}, RequireLease: true}
	spec := &containerv1.WorkloadSpec{WorkloadId: "w"}
	put := func(root, id string, m dir.Meta, disk func(p string) error) {
		t.Helper()
		m.VolumeID = id
		if err := errors.Join(os.MkdirAll(filepath.Join(root, id), 0o700), dir.WriteMeta(filepath.Join(root, id), &m)); err != nil {
			t.Fatal(err)
		}
		if disk != nil {
			if err := disk(imagevol.DiskPath(root, id)); err != nil {
				t.Skip("this machine cannot make one:", err) // links on Windows
			}
		}
	}
	file := func(p string) error { return os.WriteFile(p, []byte("ext4"), 0o600) }
	mine := dir.Meta{Generation: 3, Lease: &dir.LeaseMeta{WorkloadID: "w", Generation: 3}}
	other := dir.Meta{Generation: 3, Lease: &dir.LeaseMeta{WorkloadID: "x", Generation: 3}}
	closed := mine
	closed.Closed = true
	put(second, "mine", mine, file)
	put(first, "others", other, file)
	put(first, "closed", closed, file)
	put(first, "directory", mine, func(p string) error { return os.Mkdir(p, 0o700) })
	put(first, "files", mine, nil)

	for id, want := range map[string]string{
		"others": "is leased to workload x", "closed": "", "directory": "is not a plain file",
		"files": "bindings.volumeDriver", "missing": "Add v/image in Settings", "../mine": "is not a volume id",
	} {
		if root, err := blockVolume(c, spec, &containerv1.Mount{VolumeId: id, LeaseGeneration: 3}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %q %v", id, root, err)
		}
	}
	if root, err := blockVolume(c, spec, &containerv1.Mount{VolumeId: "mine", LeaseGeneration: 3}); err != nil || root != second {
		t.Errorf("%q %v", root, err)
	}
	if _, err := blockVolume(c, spec, &containerv1.Mount{VolumeId: "mine", LeaseGeneration: 2}); err == nil {
		t.Error("an old lease was taken")
	}
	put(first, "link", mine, func(p string) error { return os.Symlink(imagevol.DiskPath(second, "mine"), p) })
	if _, err := blockVolume(c, spec, &containerv1.Mount{VolumeId: "link", LeaseGeneration: 3}); err == nil || !strings.Contains(err.Error(), "is not a plain file") {
		t.Error(err)
	}
}

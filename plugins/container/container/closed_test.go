package container

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/plugins/volume/dir"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// A volume that moved to another machine, or has not arrived whole, is never
// mounted, whether leases are checked or not and whoever holds one.
func TestAClosedVolumeIsNeverMounted(t *testing.T) {
	root := t.TempDir()
	lease := &dir.LeaseMeta{WorkloadID: "w", Generation: 3}
	for id, m := range map[string]*dir.Meta{
		"open":     {Lease: lease, Fence: 7},
		"moved":    {Lease: lease, Fence: 7, Closed: true},
		"arriving": {Lease: lease, Fence: 7, Closed: true, Arriving: true},
	} {
		if err := os.MkdirAll(dir.DataPath(root, id), 0o755); err != nil {
			t.Fatal(err)
		}
		m.VolumeID = id
		if err := dir.WriteMeta(filepath.Join(root, id), m); err != nil {
			t.Fatal(err)
		}
	}
	for id, meta := range map[string]string{"damaged": "{", "by-hand": ""} {
		if err := os.MkdirAll(dir.DataPath(root, id), 0o755); err != nil {
			t.Fatal(err)
		}
		if meta != "" {
			if err := os.WriteFile(filepath.Join(root, id, "meta.json"), []byte(meta), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	b := &backend{env: &sdk.Env{StateDir: t.TempDir()}}
	for _, requireLease := range []bool{false, true} {
		for id, want := range map[string]string{ // what the error says; "": it is mounted
			"open": "", "moved": "moved to another machine", "arriving": "still arriving", "damaged": "damaged", "by-hand": map[bool]string{true: "leased to nobody"}[requireLease],
		} {
			o := &op{handle: "h", spec: &containerv1.WorkloadSpec{WorkloadId: "w", Mounts: []*containerv1.Mount{{VolumeId: id, Path: "/data", LeaseGeneration: 3}}}}
			binds, err := b.prepareMounts(o, Config{VolumeRoot: root, RequireLease: requireLease}, nil)
			switch {
			case want == "" && err != nil && !errors.Is(err, fs.ErrPermission): // without root the files after the volumes cannot be given away
				t.Errorf("%s, requireLease %v: %v", id, requireLease, err)
			case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
				t.Errorf("%s, requireLease %v: got %v and %v, want an error with %q", id, requireLease, binds, err, want)
			}
		}
	}
}

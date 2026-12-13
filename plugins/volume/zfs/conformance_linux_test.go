package zfs_test

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/plugins/volume/zfs"
	"github.com/lu2000luk/kild/test/conformance"
)

// The volume suite on real ZFS. KILD_TEST_ZFS_PARENT is a dataset to create
// volumes under (created if missing, runs as root), e.g. kild-storage-pool/kild.
func TestConformance(t *testing.T) {
	parent := os.Getenv("KILD_TEST_ZFS_PARENT")
	if parent == "" {
		t.Skip("set KILD_TEST_ZFS_PARENT to a dataset (as root) to run v/zfs conformance")
	}
	cfg, _ := json.Marshal(map[string]any{"root": t.TempDir(), "parentDataset": parent, "createParent": true})
	results, err := conformance.Run(context.Background(), conformance.Options{Kind: "volume", Config: cfg,
		Definition: component.Definition{ID: zfs.ID, Mode: component.ModeInProc, Factory: zfs.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

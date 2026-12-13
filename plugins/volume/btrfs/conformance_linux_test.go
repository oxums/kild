package btrfs_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/plugins/volume/btrfs"
	"github.com/lu2000luk/kild/test/conformance"
)

// The volume suite on a real btrfs filesystem, with quotas off and on.
// KILD_TEST_BTRFS_ROOT is a directory on btrfs (runs as root); see testdata/wsl-conformance.sh.
func TestConformance(t *testing.T) {
	base := os.Getenv("KILD_TEST_BTRFS_ROOT")
	if base == "" {
		t.Skip("set KILD_TEST_BTRFS_ROOT to a directory on a btrfs filesystem (as root) to run v/btrfs conformance")
	}
	for _, quotas := range []bool{false, true} {
		t.Run(fmt.Sprintf("quotas=%v", quotas), func(t *testing.T) {
			root := filepath.Join(base, fmt.Sprintf("conf-%v-%d", quotas, time.Now().UnixNano()))
			cfg, _ := json.Marshal(map[string]any{"root": root, "enableQuotas": quotas})
			results, err := conformance.Run(context.Background(), conformance.Options{Kind: "volume", Config: cfg,
				Definition: component.Definition{ID: btrfs.ID, Mode: component.ModeInProc, Factory: btrfs.New}})
			if err != nil {
				t.Fatal(err)
			}
			conformance.Report(t, results)
		})
	}
}

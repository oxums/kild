package nfs

import (
	"context"
	"encoding/json"
	"runtime"
	"testing"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/test/conformance"
)

// TestConformance runs the volume suite on a directory taken as an existing
// mount (no NFS server here): v/nfs is v/dir's driver on that directory.
func TestConformance(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("existing mode insists on a real mount point on Linux")
	}
	cfg, _ := json.Marshal(map[string]any{"mode": "existing", "mountPoint": t.TempDir(), "minFreeGiB": 0})
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "volume", Definition: component.Definition{ID: ID, Mode: component.ModeInProc, Factory: New}, Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

// Another machine with the same settings has the same volumes only when the
// driver mounts the export itself, with locks that reach the server.
func TestSharedOnlyWhenEveryMachineSeesTheSame(t *testing.T) {
	for cfg, want := range map[string]bool{
		`{"server":"nas","export":"/srv"}`:                                         true,
		`{"mode":"mount","server":"nas","options":"hard,local_lock=none"}`:         true,
		`{"mode":"existing","mountPoint":"/mnt/nfs"}`:                              false,
		`{"mode":"mount","server":"nas","options":"hard, nolock"}`:                 false,
		`{"mode":"mount","server":"nas","version":"3","options":"local_lock=all"}`: false,
		`not json`: false,
	} {
		if got := shared(json.RawMessage(cfg)); got != want {
			t.Errorf("%s: shared %v, want %v", cfg, got, want)
		}
	}
}

package nfs

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"strings"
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

func TestParseMountinfo(t *testing.T) {
	info := "22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw\n" +
		"98 22 0:51 / /var/lib/kild-agent/nfs rw,relatime shared:50 - nfs4 nas.local:/srv/kild rw,vers=4.1,hard\n" +
		"99 22 0:52 / /mnt/with\\040space rw - nfs 10.0.0.2:/x rw\n"
	if fs, src, ok := parseMountinfo(info, "/var/lib/kild-agent/nfs"); !ok || fs != "nfs4" || src != "nas.local:/srv/kild" {
		t.Errorf("got %q %q %v", fs, src, ok)
	}
	if _, src, ok := parseMountinfo(info, "/mnt/with space"); !ok || src != "10.0.0.2:/x" {
		t.Errorf("escaped space: %q %v", src, ok)
	}
	if _, _, ok := parseMountinfo(info, "/srv"); ok {
		t.Error("found a mount that is not there")
	}
}

func TestMountOptions(t *testing.T) {
	if got := mountOptions(Config{Version: "4.2", Options: "hard, vers=3,timeo=600,,noresvport"}); got != "vers=4.2,hard,timeo=600,noresvport" {
		t.Errorf("options = %q", got)
	}
}

func TestExplainMount(t *testing.T) {
	for out, want := range map[string]string{
		"mount.nfs: access denied by server while mounting nas:/srv":                              "/etc/exports",
		"mount.nfs: Protocol not supported":                                                       "4.0 or 3",
		"mount.nfs: No route to host":                                                             "2049",
		"mount: wrong fs type, bad option, bad superblock":                                        "nfs-common",
		"mount.nfs: mounting nas:/nope failed, reason given by server: No such file or directory": "showmount -e",
	} {
		if err := explainMount("nas:/srv", "/mnt", out, errors.New("exit status 32")); !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want it to name %q", out, err, want)
		}
	}
	if err := explainMount("nas:/srv", "/mnt", "", context.DeadlineExceeded); !strings.Contains(err.Error(), "timed out") {
		t.Errorf("timeout: %v", err)
	}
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

func TestRootNeedsAServer(t *testing.T) {
	if _, err := root(context.Background(), json.RawMessage(`{"mode":"mount","mountPoint":"/var/lib/x"}`), ""); err == nil || !strings.Contains(err.Error(), "no NFS server set") {
		t.Errorf("err = %v", err)
	}
}

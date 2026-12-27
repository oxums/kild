package backup

import (
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"
)

// What Incus cannot unpack is a damaged backup and no fault of the component:
// the way out is another backup.
func TestMachineFailed(t *testing.T) {
	for code, want := range map[connect.Code][2]string{
		connect.CodeDataLoss:          {"backup_corrupt", "Restore an older backup"},
		connect.CodeResourceExhausted: {"disk_full", "where the reason says"},
		connect.CodeUnavailable:       {"machine_failed", "journalctl -u incus"},
	} {
		err := machineFailed("restore", connect.NewError(code, errors.New("Incus said so")))
		var p *Problem
		if !errors.As(err, &p) || p.Code != want[0] || p.Why != "Incus said so" || !strings.Contains(p.Fix, want[1]) {
			t.Errorf("%v: %+v", code, err)
		}
	}
}

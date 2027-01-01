package link

import (
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/hostmem"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
)

// TestMemoryThereAndBack: nothing gets lost between a node and the server.
func TestMemoryThereAndBack(t *testing.T) {
	a := hostmem.Answer{
		HostMemory: hostmem.HostMemory{TotalBytes: 16 << 30, AvailableBytes: 9 << 30, ARCBytes: 3 << 30, ARCMinBytes: 1 << 30, SwapTotalBytes: 4 << 30, SwapFreeBytes: 3 << 30, AnonBytes: 5 << 30, PressureSome: 12.5, PressureFull: 1.5, PSI: true},
		Swap: &hostmem.Swap{Zswap: true, Swappiness: 60, RootFS: "ext4", RootFree: 100 << 30, Areas: []hostmem.SwapArea{
			hostmem.NewArea(hostmem.SwapArea{Name: "/swap file", Kind: "file", SizeBytes: 4 << 30, UsedBytes: 1 << 30, Priority: -2, Device: "nvme", Encrypted: true}),
		}},
		Stuck:    7 << 20,
		Programs: []hostmem.Process{{PID: 12, Name: "node", Bytes: 1 << 30, Cgroup: "/kild/x"}},
	}
	got := ReadAnswer(AnswerOf(a))
	if time.Since(got.At) > time.Minute {
		t.Errorf("read at %s", got.At)
	}
	got.At = a.At
	if !reflect.DeepEqual(got, a) {
		t.Errorf("came back as\n%+v, want\n%+v", got, a)
	}
}

// TestHostileMemory: a node can claim anything, and nothing here overflows or shows it as it is.
func TestHostileMemory(t *testing.T) {
	big := uint64(math.MaxUint64)
	m := &nodev1.ReadMemoryResponse{
		Memory: &nodev1.Memory{Total: big, Available: big, Arc: big, SwapTotal: big, SwapFree: big, Anon: big, PressureSome: math.NaN(), PressureFull: math.Inf(1)},
		Swap:   &nodev1.Swap{Swappiness: math.MaxUint32, RootFs: "ext4\x1b[31m", RootFree: big, Container: "$(reboot)"},
	}
	for range 1000 {
		m.Swap.Areas = append(m.Swap.Areas, &nodev1.SwapArea{Name: "/a\nb", Kind: "x", Size: 1 << 20, Used: big, Device: "gold"})
		m.Programs = append(m.Programs, &nodev1.Program{Name: "\u202eevil", Bytes: big})
	}
	a := ReadAnswer(m)
	if a.AvailableBytes+a.ARCBytes+a.SwapFreeBytes+a.AnonBytes < a.TotalBytes || a.PressureSome != 0 || a.PressureFull != 100 {
		t.Errorf("the reading is %+v", a.HostMemory)
	}
	if len(a.Swap.Areas) != mostListed || len(a.Programs) != mostListed || a.Swap.Container != "" || a.Swap.RootFS != "ext4[31m" {
		t.Errorf("%d areas, %d programs, %+v", len(a.Swap.Areas), len(a.Programs), a.Swap)
	}
	if x := a.Swap.Areas[0]; x.Name != "/ab" || x.Kind != "" || x.Device != "" || x.UsedBytes != x.SizeBytes || x.Speed != "slow" || a.Programs[0].Name != "evil" {
		t.Errorf("an area is %+v, a program %+v", x, a.Programs[0])
	}
	if a := ReadAnswer(&nodev1.ReadMemoryResponse{}); a.TotalBytes != 0 || a.Swap != nil {
		t.Errorf("nothing said: %+v", a)
	}
}

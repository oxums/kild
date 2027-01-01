package link

import (
	"math"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/hostmem"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
)

// Memory on the wire (D417), both ways. What comes from a node is a claim, so its numbers
// are made sane here and its words are cleaned.

// MemoryOf is a reading as a node sends it.
func MemoryOf(h hostmem.HostMemory) *nodev1.Memory {
	m := &nodev1.Memory{Total: h.TotalBytes, Available: h.AvailableBytes, Arc: h.ARCBytes, ArcMin: h.ARCMinBytes, SwapTotal: h.SwapTotalBytes, SwapFree: h.SwapFreeBytes,
		Anon: h.AnonBytes, PressureSome: h.PressureSome, PressureFull: h.PressureFull, Psi: h.PSI}
	if h.Waits.KnowsDisk {
		m.DiskWaitMs = proto.Uint64(uint64(h.Waits.Disk.Milliseconds())) //nolint:gosec // not negative
	}
	if h.Waits.KnowsCPU {
		m.CpuWaitMs = proto.Uint64(uint64(h.Waits.CPU.Milliseconds())) //nolint:gosec // not negative
	}
	return m
}

// ReadingOf is that reading here, as of now: the clock of a node says nothing.
func ReadingOf(m *nodev1.Memory) hostmem.HostMemory {
	total, swap := sane(m.GetTotal()), sane(m.GetSwapTotal())
	return hostmem.HostMemory{At: time.Now(), TotalBytes: total, AvailableBytes: min(m.GetAvailable(), total), ARCBytes: min(m.GetArc(), total), ARCMinBytes: min(m.GetArcMin(), total),
		SwapTotalBytes: swap, SwapFreeBytes: min(m.GetSwapFree(), swap), AnonBytes: min(m.GetAnon(), total),
		PressureSome: percent(m.GetPressureSome()), PressureFull: percent(m.GetPressureFull()), PSI: m.GetPsi(),
		Waits: hostmem.Waits{Disk: counted(m.GetDiskWaitMs()), KnowsDisk: m != nil && m.DiskWaitMs != nil, CPU: counted(m.GetCpuWaitMs()), KnowsCPU: m != nil && m.CpuWaitMs != nil}}
}

// AnswerOf is what a node answers.
func AnswerOf(a hostmem.Answer) *nodev1.ReadMemoryResponse {
	out := &nodev1.ReadMemoryResponse{Memory: MemoryOf(a.HostMemory), Stuck: a.Stuck}
	if s := a.Swap; s != nil {
		out.Swap = &nodev1.Swap{Zswap: s.Zswap, Swappiness: uint32(max(0, s.Swappiness)), RootFs: s.RootFS, RootFree: s.RootFree, Container: s.Container} //nolint:gosec // 0..200
		for _, x := range s.Areas {
			out.Swap.Areas = append(out.Swap.Areas, &nodev1.SwapArea{Name: x.Name, Kind: x.Kind, Size: x.SizeBytes, Used: x.UsedBytes, Priority: int32(x.Priority), Device: x.Device, Encrypted: x.Encrypted, Zfs: x.ZFS}) //nolint:gosec // -1..32767
		}
	}
	for _, p := range a.Programs {
		out.Programs = append(out.Programs, &nodev1.Program{Pid: uint32(p.PID), Name: p.Name, Bytes: p.Bytes, Cgroup: p.Cgroup}) //nolint:gosec // not negative
	}
	return out
}

const mostListed = 64 // areas, or programs

// ReadAnswer is that answer here.
func ReadAnswer(m *nodev1.ReadMemoryResponse) hostmem.Answer {
	a := hostmem.Answer{HostMemory: ReadingOf(m.GetMemory()), Stuck: m.GetStuck()}
	if s := m.GetSwap(); s != nil {
		a.Swap = &hostmem.Swap{Areas: []hostmem.SwapArea{}, Zswap: s.Zswap, Swappiness: int(min(s.Swappiness, 200)), RootFS: Clean(s.RootFs, 32), RootFree: sane(s.RootFree), Container: known(s.Container, "lxc", "wsl")}
		for _, x := range s.Areas[:min(len(s.Areas), mostListed)] {
			size := sane(x.Size)
			a.Swap.Areas = append(a.Swap.Areas, hostmem.NewArea(hostmem.SwapArea{Name: Clean(x.Name, 200), Kind: known(x.Kind, "partition", "file", "zram"), SizeBytes: size, UsedBytes: min(x.Used, size), Priority: int(x.Priority),
				Device: known(x.Device, "nvme", "ssd", "hdd", "card", "network", "virtual", "memory"), Encrypted: x.Encrypted, ZFS: x.Zfs}))
		}
	}
	for _, p := range m.GetPrograms()[:min(len(m.GetPrograms()), mostListed)] {
		a.Programs = append(a.Programs, hostmem.Process{PID: int(p.Pid), Name: Clean(p.Name, 64), Bytes: sane(p.Bytes), Cgroup: Clean(p.Cgroup, 400)})
	}
	return a
}

// sane leaves room to add a few of them up.
func sane(n uint64) uint64 { return min(n, math.MaxInt64/64) }

func counted(ms uint64) time.Duration {
	return time.Duration(min(ms, math.MaxInt64/uint64(time.Millisecond))) * time.Millisecond //nolint:gosec // bounded
}

func percent(f float64) float64 {
	if !(f >= 0) { // NaN too
		return 0
	}
	return min(f, 100)
}

func known(s string, words ...string) string {
	if slices.Contains(words, s) {
		return s
	}
	return ""
}

package nodematch

import (
	"fmt"
	"math"
	"slices"
	"sync"
	"time"
)

// Sample is one report of a machine.
type Sample struct {
	At                  time.Time // by this server's clock
	RAMFree, RAMTotal   float64
	SwapFree, SwapTotal float64
	DiskFree, DiskTotal float64
	Cores, Load         float64
	DiskKind            string // ssd, hdd; "": unknown
	Counters                   // zero: an agent from before they were sent
}

// Counters only grow until the machine or its agent starts again. Rates come from two of them, by the
// machine's own clock, so neither a slow connection nor several connections change them.
type Counters struct {
	Clock           time.Duration // since the agent started; 0: there are none
	Disk            time.Duration // how long the disk was busy
	KnowsDisk       bool
	Received, Sent  float64 // bytes
	KnowsNetwork    bool
	Speed           float64 // of the network, bytes per second; 0: unknown
	CPUBusy, CPUAll float64
}

// Meter keeps the reports of one machine for as long as they are averaged. The zero value is ready,
// and a nil one knows nothing.
// An agent that started again counts from zero, and needs a new one.
type Meter struct {
	mu   sync.Mutex
	list []Sample // the oldest first
}

// Reading is what a machine has, for Machine.
type Reading struct {
	RAM, Swap, CPU, Disk, DiskIO, Network Measure
	DiskKind                              string
	Since                                 time.Time // when the oldest report began that is in it; zero: nothing is known
}

// Add takes a report. Those that are not needed for the longest window any more go.
func (m *Meter) Add(s Sample, window time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n := len(m.list); n > 0 && s.Clock > 0 && s.Clock < m.list[n-1].Clock {
		return // two answers crossed on two connections
	}
	m.list = append(m.list, s)
	old := s.At.Add(-window)
	for len(m.list) > 2 && !m.list[1].At.After(old) { // the newest one from before the window is where its rates begin
		m.list = m.list[1:]
	}
}

// Read averages over window, which is at most what Add keeps. stale: reports older than that say nothing about now. speed: the network's, in bytes per
// second, for a machine that does not know its own.
func (m *Meter) Read(now time.Time, window, stale time.Duration, speed float64) Reading {
	var list []Sample
	if m != nil {
		m.mu.Lock()
		list = slices.Clone(m.list)
		m.mu.Unlock()
	}
	none := func(why string) Reading {
		x := Measure{Why: why}
		return Reading{RAM: x, Swap: x, CPU: x, Disk: x, DiskIO: x, Network: x}
	}
	if len(list) == 0 {
		return none("It has not said yet what is free")
	}
	last := list[len(list)-1]
	if age := now.Sub(last.At); age > stale {
		r := none(fmt.Sprintf("What it last said is %s old", age.Round(time.Second)))
		r.DiskKind = last.DiskKind
		// What it has in all does not change, so nobody waits for what it can never have.
		r.RAM.Total, r.Swap.Total, r.CPU.Total, r.Disk.Total = last.RAMTotal, last.SwapTotal, last.Cores, last.DiskTotal
		return r
	}
	from := last.At.Add(-window)
	recent := list[len(list)-1:]
	for len(recent) < len(list) && list[len(list)-len(recent)-1].At.After(from) {
		recent = list[len(list)-len(recent)-1:]
	}
	mean := func(total float64, free func(*Sample) float64) Measure {
		sum := 0.0
		for i := range recent {
			sum += free(&recent[i])
		}
		return Measure{Free: sum / float64(len(recent)), Total: total, Known: true}
	}
	r := Reading{DiskKind: last.DiskKind,
		Swap: mean(last.SwapTotal, func(s *Sample) float64 { return s.SwapFree }),
		CPU:  mean(last.Cores, func(s *Sample) float64 { return max(0, s.Cores-s.Load) })}
	r.RAM, r.Disk = Measure{Why: "It does not say how much memory it has"}, Measure{Why: "It does not say how much disk space it has"}
	if last.RAMTotal > 0 {
		r.RAM = mean(last.RAMTotal, func(s *Sample) float64 { return s.RAMFree })
	}
	if last.DiskTotal > 0 {
		r.Disk = mean(last.DiskTotal, func(s *Sample) float64 { return s.DiskFree })
	}
	if last.Cores <= 0 {
		r.CPU = Measure{Why: "It does not say how many processor cores it has"}
	}
	r.DiskIO = Measure{Why: "It does not say how busy its disk is"}
	r.Network = Measure{Why: "It does not say how busy its network is"}
	first := list[max(0, len(list)-len(recent)-1)] // the last one from before the window
	r.Since = first.At
	took := (last.Clock - first.Clock).Seconds()
	if last.Clock == 0 {
		r.DiskIO.Why += ", because it runs an older version of Kild"
		r.Network.Why = r.DiskIO.Why
		return r
	}
	if first.Clock == 0 || took <= 0 {
		if last.KnowsDisk {
			r.DiskIO.Why = "It only just connected, so how busy its disk is will be known in a moment"
		}
		if last.KnowsNetwork {
			r.Network.Why = "It only just connected, so how busy its network is will be known in a moment"
		}
		return r
	}
	if last.KnowsDisk && first.KnowsDisk && last.Disk >= first.Disk {
		r.DiskIO = Measure{Free: 100 * max(0, 1-(last.Disk-first.Disk).Seconds()/took), Total: 100, Known: true}
	}
	if last.KnowsNetwork && first.KnowsNetwork && last.Received >= first.Received && last.Sent >= first.Sent {
		if last.Speed > 0 {
			speed = last.Speed
		}
		use := max(last.Received-first.Received, last.Sent-first.Sent) / took // each way has the whole speed
		r.Network = Measure{Free: max(0, speed-use), Total: speed, Known: speed > 0}
	}
	if all := last.CPUAll - first.CPUAll; all > 0 && first.CPUAll > 0 && last.CPUBusy >= first.CPUBusy && r.CPU.Known {
		r.CPU.Free = last.Cores * (1 - min(1, (last.CPUBusy-first.CPUBusy)/all))
	}
	return r
}

// finite takes what a machine says for a number, or for nothing.
func finite(f float64) float64 {
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return 0
	}
	return f
}

// Clean makes what a machine said about itself sane.
func (s Sample) Clean() Sample {
	for _, f := range []*float64{&s.RAMFree, &s.RAMTotal, &s.SwapFree, &s.SwapTotal, &s.DiskFree, &s.DiskTotal, &s.Cores, &s.Load, &s.Received, &s.Sent, &s.Speed, &s.CPUBusy, &s.CPUAll} {
		*f = finite(*f)
	}
	s.RAMFree, s.SwapFree, s.DiskFree = min(s.RAMFree, s.RAMTotal), min(s.SwapFree, s.SwapTotal), min(s.DiskFree, s.DiskTotal)
	s.Clock, s.Disk = max(0, s.Clock), max(0, s.Disk)
	if s.DiskKind != "ssd" && s.DiskKind != "hdd" {
		s.DiskKind = ""
	}
	return s
}

package link

import (
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/oxums/kild/core/nodematch"
	"github.com/oxums/kild/core/telemetry"
	nodev1 "github.com/oxums/kild/gen/kild/node/v1"
)

// CountersOf is how much a machine's parts have done, as a node sends it (D514).
func CountersOf(c telemetry.Counters, h telemetry.HostCounters) *nodev1.Counters {
	out := &nodev1.Counters{ClockMs: uint64(c.Clock.Milliseconds()), DiskKind: c.DiskKind, NetworkMbits: c.Mbits} //nolint:gosec // not negative
	if c.KnowsDisk {
		out.DiskBusyMs = proto.Uint64(uint64(c.DiskBusy.Milliseconds())) //nolint:gosec // not negative
	}
	if c.KnowsNetwork {
		out.ReceivedBytes, out.SentBytes = proto.Uint64(c.Net.RxBytes), proto.Uint64(c.Net.TxBytes)
	}
	if h.CPUAll > 0 {
		out.CpuBusy, out.CpuAll = proto.Uint64(h.CPUBusy), proto.Uint64(h.CPUAll)
	}
	return out
}

// ReadCounters is that here. What is not sent stays unknown.
func ReadCounters(c *nodev1.Counters) nodematch.Counters {
	if c == nil {
		return nodematch.Counters{}
	}
	out := nodematch.Counters{Clock: counted(c.ClockMs), Disk: counted(c.GetDiskBusyMs()), KnowsDisk: c.DiskBusyMs != nil,
		Received: float64(c.GetReceivedBytes()), Sent: float64(c.GetSentBytes()), KnowsNetwork: c.ReceivedBytes != nil && c.SentBytes != nil,
		Speed: float64(c.NetworkMbits) * 1e6 / 8}
	if c.CpuBusy != nil && c.CpuAll != nil {
		out.CPUBusy, out.CPUAll = float64(*c.CpuBusy), float64(*c.CpuAll)
	}
	out.Clock = max(out.Clock, time.Millisecond) // zero stands for an agent that sends none
	return out
}

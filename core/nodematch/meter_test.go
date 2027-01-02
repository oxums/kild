package nodematch_test

import (
	"testing"
	"time"

	"github.com/oxums/kild/core/nodematch"
)

// TestReportsThatCross: a node has several connections, and an answer over a slow one comes after a
// newer one. It is not what the machine has now, and no time runs backwards: with it as the last
// report, nothing would be known of the disk and the network.
func TestReportsThatCross(t *testing.T) {
	at := time.Now()
	var m nodematch.Meter
	// Busy for 2 of every 10 seconds, and sending 100 bytes in each.
	report := func(clock, came time.Duration) {
		m.Add(nodematch.Sample{At: at.Add(came), RAMFree: clock.Seconds(), RAMTotal: 1000, Counters: nodematch.Counters{
			Clock: clock, Disk: clock / 5, KnowsDisk: true, Sent: clock.Seconds() * 100, KnowsNetwork: true}}, time.Minute)
	}
	report(10*time.Second, 10*time.Second)
	report(30*time.Second, 30*time.Second)
	report(20*time.Second, 31*time.Second) // late
	r := m.Read(at.Add(32*time.Second), 0, time.Minute, 1000)
	if r.RAM.Free != 30 {
		t.Errorf("30 were free last, and it says %g", r.RAM.Free)
	}
	if got := r.DiskIO.Free; !r.DiskIO.Known || got < 79.9 || got > 80.1 {
		t.Errorf("the disk was busy for a fifth of the time, and %g%% are free (%s)", got, r.DiskIO.Why)
	}
	if got := r.Network.Free; !r.Network.Known || got < 899 || got > 901 {
		t.Errorf("it sent 100 of 1000 bytes per second, and %g are free (%s)", got, r.Network.Why)
	}
}

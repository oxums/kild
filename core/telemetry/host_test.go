package telemetry

import (
	"testing"
	"time"
)

func TestHostRates(t *testing.T) {
	stat := "cpu  100 0 100 700 100 0 0 0 50 0\ncpu0 50 0 50 350 50 0 0 0 25 0\ncpu1 50 0 50 350 50 0 0 0 25 0\nintr 1 2\n"
	a := parseHost(stat, "MemTotal:  8000 kB\nMemFree: 1 kB\nMemAvailable:   2000 kB\n")
	if a.Cores != 2 || a.CPUAll != 1000 || a.CPUBusy != 200 || a.MemTotal != 8000*1024 || a.MemAvailable != 2000*1024 {
		t.Fatalf("%+v", a)
	}
	a.Time = time.Unix(0, 0)
	b := parseHost("cpu  150 0 150 750 150 0 0 0 0 0\ncpu0 1\ncpu1 1 1 1 1\n", "")
	b.Time, b.Cores = time.Unix(2, 0), 2
	b.Net.RxBytes, b.Net.TxBytes = 2000, 1000
	r, ok := b.Rates(a)
	if !ok || r.CPU != 1 || r.NetRx != 1000 || r.NetTx != 500 { // 100 busy of 200 jiffies on 2 cores
		t.Fatalf("%+v %v", r, ok)
	}
	if _, ok := a.Rates(b); ok {
		t.Fatal("counters going backwards must give no rates")
	}
}

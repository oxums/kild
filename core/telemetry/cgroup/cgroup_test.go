package cgroup

import (
	"testing"
	"time"
)

func TestParseAndRates(t *testing.T) {
	t0 := time.Unix(1000, 0)
	a := parse(map[string]string{
		"cpu.stat":       "usage_usec 1000000\nuser_usec 1\nthrottled_usec 50\n",
		"memory.current": "300\n",
		"memory.stat":    "anon 10\ninactive_file 100\n",
		"memory.max":     "max\n",
		"io.stat":        "8:0 rbytes=100 wbytes=200 rios=1 wios=2 dbytes=0 dios=0\n8:16 rbytes=1 wbytes=2\n",
		"pids.current":   "3\n",
		"memory.events":  "low 0\noom 1\noom_kill 2\n",
	}, t0)
	if a.MemoryBytes != 200 || a.MemoryLimitBytes != 0 || a.IOReadBytes != 101 || a.IOWriteBytes != 202 || a.Pids != 3 || a.OOMKills != 2 || a.CPUThrottledUsec != 50 {
		t.Fatalf("parse: %+v", a)
	}
	b := parse(map[string]string{"cpu.stat": "usage_usec 3000000\n", "io.stat": "8:0 rbytes=2101 wbytes=202\n", "memory.max": "1048576"}, t0.Add(2*time.Second))
	if b.MemoryLimitBytes != 1<<20 {
		t.Fatalf("limit %d", b.MemoryLimitBytes)
	}
	r := Rates(a, b)
	if r.CPU != 1 || r.IOReadBps != 1000 || r.IOWriteBps != 0 {
		t.Fatalf("rates: %+v", r)
	}
	if Rates(b, a) != (Rate{}) {
		t.Fatal("backwards time must give zero rates")
	}
}

func TestParseNetDev(t *testing.T) {
	dev := `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo:  999 1 0 0 0 0 0 0  999 1 0 0 0 0 0 0
  eth0: 1500 10 0 0 0 0 0 0 700 5 0 0 0 0 0 0
 veth1: 40 1 0 0 0 0 0 0 30 1 0 0 0 0 0 0
`
	c := parseNetDev(dev, nil)
	if c.RxBytes != 1540 || c.TxBytes != 730 {
		t.Fatalf("%+v", c)
	}
	if c := parseNetDev(dev, func(i string) bool { return i == "eth0" }); c.RxBytes != 1500 || c.TxBytes != 700 {
		t.Fatalf("physical only: %+v", c)
	}
}

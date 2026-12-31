package cgroup

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseAndRates(t *testing.T) {
	t0 := time.Unix(1000, 0)
	a := parse(map[string]string{
		"cpu.stat":            "usage_usec 1000000\nuser_usec 1\nthrottled_usec 50\n",
		"memory.current":      "300\n",
		"memory.stat":         "anon 10\nfile 150\nshmem 30\ninactive_file 100\nworkingset_refault_anon 1\nworkingset_refault_file 2\n",
		"memory.swap.current": "7\n",
		"memory.max":          "max\n",
		"io.stat":             "8:0 rbytes=100 wbytes=200 rios=1 wios=2 dbytes=0 dios=0\n8:16 rbytes=1 wbytes=2\n",
		"pids.current":        "3\n",
		"memory.events":       "low 0\noom 1\noom_kill 2\n",
	}, t0)
	if a.MemoryBytes != 200 || a.MemoryLimitBytes != 0 || a.IOReadBytes != 101 || a.IOWriteBytes != 202 || a.Pids != 3 || a.OOMKills != 2 || a.CPUThrottledUsec != 50 {
		t.Fatalf("parse: %+v", a)
	}
	if a.AnonBytes != 40 || a.FileBytes != 120 || a.SwapBytes != 7 || a.RefaultBytes != 3*uint64(os.Getpagesize()) {
		t.Fatalf("what stopping it frees, its files, its swap and what came back: %+v", a)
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

// What may not go to swap: a service without swap, one that used up its share, and
// a group above them that allows less than they do. One that may use all of it is not counted.
func TestStuck(t *testing.T) {
	root := t.TempDir()
	group := func(dir, most, used, anon string) {
		d := filepath.Join(root, filepath.FromSlash(dir))
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, v := range map[string]string{"memory.swap.max": most, "memory.swap.current": used, "memory.stat": "anon 9000\nfile 9000\nshmem 1\ninactive_anon 1\nactive_anon " + anon + "\nunevictable 8000\n"} {
			if err := os.WriteFile(filepath.Join(d, name), []byte(v+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	is := func(want uint64) {
		t.Helper()
		if got := Stuck(root); got != want {
			t.Errorf("%d are stuck, want %d", got, want)
		}
	}
	is(0)
	group("free", "max", "0", "5000")
	is(0)
	group("none", "0", "0", "100")
	is(101)
	group("none/below", "0", "0", "100") // is in the number above
	is(101)
	group("kild", "max", "0", "9000")
	group("kild/part", "50", "20", "100") // 30 more may go
	is(101 + 71)
	group("kild/full", "50", "60", "100")
	is(101 + 71 + 101)
	group("less", "10", "0", "300")
	group("less/a", "max", "0", "150")
	group("less/b", "0", "0", "20")
	is(101 + 71 + 101 + 291)
	if err := os.MkdirAll(filepath.Join(root, "uncounted", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	is(101 + 71 + 101 + 291)
}

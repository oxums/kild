package netx

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
)

// Listener is a port something takes connections (TCP) or packets (UDP) on.
type Listener struct {
	Port     int
	UDP      bool
	Loopback bool // only on 127.0.0.1 or ::1: nothing outside that network namespace gets to it
}

// Listeners reads what listens in the network namespace of a process, from
// /proc/<pid>/net. Nothing runs in there, so an image without a shell answers
// too, and a frozen process as well.
func Listeners(pid int) ([]Listener, error) {
	if pid <= 0 { // /proc/0 is nobody's, and a negative one is no process
		return nil, fmt.Errorf("no process %d", pid)
	}
	dir := "/proc/" + strconv.Itoa(pid) + "/net/"
	var out []Listener
	for _, t := range []struct {
		name string
		udp  bool
	}{{"tcp", false}, {"udp", true}} {
		v4, err := os.ReadFile(dir + t.name)
		if err != nil {
			return nil, err
		}
		v6, err := os.ReadFile(dir + t.name + "6")
		if err != nil && !os.IsNotExist(err) { // a kernel without IPv6 has no such table
			return nil, err
		}
		out = append(out, ParseListeners(string(v4)+"\n"+string(v6), t.udp)...)
	}
	return out, nil
}

const (
	stateListen = "0A" // TCP_LISTEN
	stateClose  = "07" // TCP_CLOSE: a UDP socket without a peer, which takes packets from anybody
	dockerDNS   = "0B00007F"
)

// ParseListeners reads the text of /proc/net/tcp and tcp6, or udp and udp6:
// one row a port, sorted, Loopback when every socket on it is. Docker's own
// name server (127.0.0.11, in every container on a network of its) is left out.
// shortcut: reads addresses as little-endian (x86, arm64, riscv64); a big-endian host would misreport Loopback.
func ParseListeners(s string, udp bool) []Listener {
	want := stateListen
	if udp {
		want = stateClose
	}
	lo := map[int]bool{}
	for line := range strings.SplitSeq(s, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[3] != want {
			continue
		}
		addr, ph, ok := strings.Cut(f[1], ":")
		p, err := strconv.ParseUint(ph, 16, 16)
		if addr = strings.ToUpper(addr); !ok || err != nil || p == 0 || addr == dockerDNS {
			continue
		}
		prev, seen := lo[int(p)]
		lo[int(p)] = loopbackHex(addr) && (prev || !seen)
	}
	out := make([]Listener, 0, len(lo))
	for p, l := range lo {
		out = append(out, Listener{Port: p, UDP: udp, Loopback: l})
	}
	slices.SortFunc(out, func(a, b Listener) int { return a.Port - b.Port })
	return out
}

func loopbackHex(a string) bool {
	switch len(a) {
	case 8: // 127.0.0.0/8: the first byte is last
		return strings.HasSuffix(a, "7F")
	case 32: // ::1, or ::ffff:127.x.y.z
		return a == "00000000000000000000000001000000" || strings.HasPrefix(a, "0000000000000000FFFF0000") && strings.HasSuffix(a, "7F")
	}
	return false
}

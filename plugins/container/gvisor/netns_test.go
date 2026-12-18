package gvisor

import (
	"strings"
	"testing"
)

// What iproute2 prints for a namespace net/bridge made (one IPv4 address, one
// IPv6, a default route each), and for the same namespace after `runsc start`.
const (
	addrsJSON = `[{"ifindex":1,"ifname":"lo","flags":["LOOPBACK","UP","LOWER_UP"],"mtu":65536,"addr_info":[{"family":"inet","local":"127.0.0.1","prefixlen":8,"scope":"host","label":"lo"},{"family":"inet6","local":"::1","prefixlen":128,"scope":"host"}]},
{"ifindex":7,"link_index":8,"ifname":"eth0","flags":["BROADCAST","MULTICAST","UP","LOWER_UP"],"mtu":1500,"operstate":"UP","addr_info":[
 {"family":"inet","local":"10.89.0.2","prefixlen":24,"broadcast":"10.89.0.255","scope":"global","label":"eth0","valid_life_time":4294967295},
 {"family":"inet6","local":"fd00:89::2","prefixlen":64,"scope":"global","nodad":true},
 {"family":"inet6","local":"fe80::8c1a:22ff:fe33:4455","prefixlen":64,"scope":"link"}]}]`
	routes4JSON  = `[{"dst":"default","gateway":"10.89.0.1","dev":"eth0","flags":[]},{"dst":"10.89.0.0/24","dev":"eth0","protocol":"kernel","scope":"link","prefsrc":"10.89.0.2","flags":[]},{"dst":"10.99.0.0/16","gateway":"10.89.0.254","dev":"eth0","protocol":"static","flags":[]}]`
	routes6JSON  = `[{"dst":"fd00:89::/64","dev":"eth0","protocol":"kernel","metric":256,"flags":[]},{"dst":"fe80::/64","dev":"eth0","protocol":"kernel","metric":256,"flags":[]},{"dst":"default","gateway":"fd00:89::1","dev":"eth0","metric":1024,"flags":[]},{"dst":"default","dev":"lo","flags":[]}]`
	strippedJSON = `[{"ifindex":1,"ifname":"lo","flags":["LOOPBACK","UP","LOWER_UP"],"addr_info":[{"family":"inet","local":"127.0.0.1","prefixlen":8,"scope":"host"}]},{"ifindex":7,"ifname":"eth0","flags":["BROADCAST","MULTICAST","UP","LOWER_UP"],"addr_info":[]}]`
)

func TestParseNetns(t *testing.T) {
	st, err := parseNetns([]byte(addrsJSON), []byte(routes4JSON), []byte(routes6JSON))
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Addrs) != 3 || st.Addrs[0] != (nsAddr{Dev: "eth0", Local: "10.89.0.2/24", Scope: "global"}) || st.Addrs[2].Scope != "link" {
		t.Errorf("addresses = %+v (loopback's must be left out)", st.Addrs)
	}
	// The kernel's own routes return with the address; the loopback's are not this workload's.
	want := []nsRoute{{Dst: "default", Via: "10.89.0.1", Dev: "eth0"}, {Dst: "10.99.0.0/16", Via: "10.89.0.254", Dev: "eth0"}, {Dst: "default", Via: "fd00:89::1", Dev: "eth0", V6: true}}
	if len(st.Routes) != len(want) {
		t.Fatalf("routes = %+v", st.Routes)
	}
	for i := range want {
		if st.Routes[i] != want[i] {
			t.Errorf("route %d = %+v, want %+v", i, st.Routes[i], want[i])
		}
	}
	if !st.addressed() || st.summary() != "10.89.0.2/24 on eth0, fd00:89::2/64 on eth0, default route via 10.89.0.1, default route via fd00:89::1" {
		t.Errorf("addressed %v, summary %q", st.addressed(), st.summary())
	}
	if _, err := parseNetns([]byte("ip: unknown option -j"), nil, nil); err == nil || !strings.Contains(err.Error(), "ip -j addr show") {
		t.Errorf("an ip without JSON output: %v", err)
	}
}

func TestKeepNetns(t *testing.T) {
	full, _ := parseNetns([]byte(addrsJSON), []byte(routes4JSON), []byte(routes6JSON))
	stripped, err := parseNetns([]byte(strippedJSON), []byte(`[]`), []byte(`[]`))
	if err != nil || stripped.addressed() {
		t.Fatalf("stripped namespace: %+v, %v", stripped, err)
	}
	const path = "/run/netns/kildw1a"

	// First start: the namespace is addressed, so it is remembered and left alone.
	remember, cmds := keepNetns(path, full, nil)
	if remember == nil || remember.Path != path || len(remember.Addrs) != 3 || cmds != nil {
		t.Fatalf("first start: remember %+v, commands %v", remember, cmds)
	}
	// A retry, a resume or a restore in the same namespace after runsc took the addresses: they go back, addresses before routes.
	again, cmds := keepNetns(path, stripped, remember)
	if again != nil {
		t.Error("a stripped namespace replaced what was remembered")
	}
	var got []string
	for _, c := range cmds {
		got = append(got, strings.Join(c, " "))
	}
	want := []string{
		"addr replace 10.89.0.2/24 dev eth0",
		"-6 addr replace fd00:89::2/64 dev eth0 nodad",
		"-6 addr replace fe80::8c1a:22ff:fe33:4455/64 dev eth0 scope link nodad",
		"route replace default via 10.89.0.1 dev eth0",
		"route replace 10.99.0.0/16 via 10.89.0.254 dev eth0",
		"-6 route replace default via fd00:89::1 dev eth0",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("restore commands:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// A new attachment (addressed again) wins over what was remembered.
	moved := full
	moved.Addrs = []nsAddr{{Dev: "eth0", Local: "10.89.0.9/24", Scope: "global"}}
	if r, c := keepNetns(path, moved, remember); r == nil || r.Addrs[0].Local != "10.89.0.9/24" || c != nil {
		t.Errorf("re-attached namespace: %+v, %v", r, c)
	}
	// What was remembered for another namespace, or nothing at all, is never applied.
	if r, c := keepNetns("/run/netns/other", stripped, remember); r != nil || c != nil {
		t.Errorf("another namespace got this one's addresses: %v", c)
	}
	if r, c := keepNetns(path, stripped, nil); r != nil || c != nil {
		t.Errorf("nothing remembered: %v", c)
	}
}

func TestKeepNetworkOnlyForSandboxNetworking(t *testing.T) {
	h := &hooks{}
	for _, s := range []*setup{
		nil,
		{stateDir: t.TempDir(), network: "sandbox", keepNet: false},
		{stateDir: t.TempDir(), network: "host", keepNet: true}, // the host's stack leaves the addresses where they are
		{stateDir: t.TempDir(), network: "none", keepNet: true},
		{network: "sandbox", keepNet: true}, // no state directory to remember in
	} {
		h.s.Store(s)
		if lines := h.keepNetwork("k-sb1", "/run/netns/kildw1a"); lines != nil {
			t.Errorf("%+v: %q", s, lines)
		}
	}
	h.s.Store(&setup{stateDir: t.TempDir(), network: "sandbox", keepNet: true})
	if lines := h.keepNetwork("k-sb1", ""); lines != nil {
		t.Errorf("a workload without a namespace: %q", lines)
	}
}

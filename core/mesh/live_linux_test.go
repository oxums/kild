package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/nodes"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
)

// Real packets: every machine is a network namespace with its own net/bridge
// process, kernel WireGuard and nftables, on one Ethernet, and this package's
// Service runs them. `just test-root mesh` does it, as root:
//
//	KILD_TEST_MESH=/path/to/net-bridge go test ./core/mesh -run Live
//
// A workload is this test binary again, started inside its own namespace.

const (
	liveBig  = 50 << 20
	liveDead = 10 * time.Second // mesh.handshake.dead_after: its least
)

func TestMain(m *testing.M) {
	if do := os.Getenv("KILD_TEST_MESH_DO"); do != "" {
		if err := inside(strings.Fields(do)); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type zeros struct{}

func (zeros) Read(b []byte) (int, error) { clear(b); return len(b), nil }

// inside is what runs in a namespace: "serve PORT", or "get URL [SOURCE]".
func inside(do []string) error {
	if do[0] == "serve" {
		http.HandleFunc("/big", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.CopyN(w, zeros{}, liveBig) })
		http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "saw "+r.RemoteAddr) })
		return http.ListenAndServe(":"+do[1], nil) //nolint:gosec // a test
	}
	d := net.Dialer{Timeout: 3 * time.Second}
	if len(do) > 2 {
		d.LocalAddr = &net.TCPAddr{IP: net.ParseIP(do[2])}
	}
	c := http.Client{Timeout: time.Minute, Transport: &http.Transport{DialContext: d.DialContext}}
	res, err := c.Get(do[1]) //nolint:noctx // a test
	if err != nil {
		return err
	}
	b, err := io.ReadAll(res.Body)
	if len(b) > 1000 {
		b = []byte(strconv.Itoa(len(b)))
	}
	fmt.Print(string(b))
	return err
}

type kernel struct {
	t     *testing.T
	lab   *lab // the server's side: database, settings, clock
	hosts map[string]*component.Host
	ids   map[string]string
	ns    map[string]string
	order []string
	lan   string                          // what their addresses there begin with
	tweak func(*networkv1.SetMeshRequest) // stands in for what the core has no switch for
	carry func(node string, own, its uint16) (here, there netip.AddrPort)
	stop  context.CancelFunc
}

func sh(script string) (string, error) {
	out, err := exec.Command("sh", "-euc", script).CombinedOutput() //nolint:gosec,noctx // a test
	if err != nil {
		err = fmt.Errorf("%s: %w: %s", script, err, out)
	}
	return string(out), err
}

func (k *kernel) sh(format string, a ...any) string {
	k.t.Helper()
	out, err := sh(fmt.Sprintf(format, a...))
	if err != nil {
		k.t.Fatal(err)
	}
	return out
}

func newKernel(t *testing.T, machines int) *kernel {
	t.Helper()
	bin := os.Getenv("KILD_TEST_MESH")
	if bin == "" {
		t.Skip("set KILD_TEST_MESH to a built net-bridge and run as root, or run: just test-root mesh")
	}
	k := &kernel{t: t, lan: "192.168.77.", lab: newLab(t), hosts: map[string]*component.Host{}, ids: map[string]string{}, ns: map[string]string{}}
	clean := func() { _, _ = sh("sh ../../plugins/network/bridge/hosttest/cleanup.sh kild-tm") }
	clean()
	t.Cleanup(clean) // after the components are gone
	k.sh("ip netns add kild-tmlan; ip -n kild-tmlan link add lan type bridge; ip -n kild-tmlan link set lan up")
	k.lab.set("mesh.check.interval", 500)
	k.lab.set("mesh.refresh.interval", 1000)
	k.lab.set("mesh.keepalive", 1000)
	k.lab.set("mesh.endpoint.try", 1000)
	k.lab.set("mesh.handshake.dead_after", int(liveDead.Milliseconds()))
	k.lab.set("mesh.start.grace", 20_000)
	for i := range machines {
		k.join(i)
	}
	k.start()
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		for id, h := range k.hosts {
			out, _ := sh(fmt.Sprintf("N='ip netns exec %s'; $N ip -br addr; $N ip route; $N wg show; $N nft list ruleset", k.ns[id]))
			t.Logf("---- %s\n%s", id, out)
			logs, _ := h.Logs(k.ids[id])
			for _, l := range logs[max(0, len(logs)-40):] {
				t.Logf("%s: %+v", id, l)
			}
		}
		b, _ := json.MarshalIndent(k.lab.s.Overview(""), "", " ")
		t.Logf("%s", b)
	})
	return k
}

// join adds a machine: 192.168.77.<i+1> on the shared Ethernet.
func (k *kernel) join(i int) {
	k.t.Helper()
	id := nodes.ServerID
	if i > 0 {
		id = "nd_" + strconv.Itoa(i)
	}
	ns := fmt.Sprintf("kild-tm%d", i)
	k.sh(`ip netns add %[1]s; ip -n %[1]s link set lo up
ip link add v%[2]d netns kild-tmlan type veth peer name eth0 netns %[1]s
ip -n kild-tmlan link set v%[2]d master lan up; ip -n %[1]s addr add 192.168.77.%[3]d/24 dev eth0; ip -n %[1]s link set eth0 up`, ns, i, i+1)
	h := component.New(component.Options{Config: k.lab.cfg, Logger: slog.New(slog.DiscardHandler), StateDir: k.t.TempDir()})
	// Only the network is the machine's own: a namespace made there is seen here.
	h.Register(component.Definition{ID: "net/bridge", Mode: component.ModeProcess, Binary: "nsenter", Args: []string{"--net=/run/netns/" + ns, os.Getenv("KILD_TEST_MESH")}})
	ctx := context.Background()
	must(k.t, h.Start(ctx))
	k.t.Cleanup(func() {
		c, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		_ = h.Close(c)
	})
	info, err := h.Describe(ctx, "net/bridge")
	must(k.t, err)
	cfg := map[string]any{}
	must(k.t, json.Unmarshal(info.Defaults, &cfg))
	cfg["namePrefix"], cfg["minIntervalMillis"] = fmt.Sprintf("kild-tm%c-", 'a'+i), 50
	raw, _ := json.Marshal(cfg)
	snap, err := h.Create(ctx, component.CreateRequest{Component: "net/bridge", Name: "bridge", Config: raw})
	must(k.t, err)
	k.hosts[id], k.ids[id], k.ns[id] = h, snap.ID, ns
	k.until("the network component of "+id+" serves", 30*time.Second, func() bool {
		c, err := k.client(id)
		if err != nil {
			return false
		}
		_, err = c.ListNetworks(ctx, connect.NewRequest(&networkv1.ListNetworksRequest{}))
		return err == nil
	})
	k.lab.mu.Lock()
	k.order = append(k.order, id)
	k.lab.mu.Unlock()
}

type tweaked struct {
	networkv1connect.NetworkServiceClient
	k *kernel
}

func (c tweaked) SetMesh(ctx context.Context, req *connect.Request[networkv1.SetMeshRequest]) (*connect.Response[networkv1.SetMeshResponse], error) {
	c.k.lab.mu.Lock()
	tweak := c.k.tweak
	c.k.lab.mu.Unlock()
	if tweak != nil {
		tweak(req.Msg)
	}
	return c.NetworkServiceClient.SetMesh(ctx, req)
}

func (k *kernel) client(id string) (networkv1connect.NetworkServiceClient, error) {
	conn, err := k.hosts[id].Conn(k.ids[id])
	if err != nil {
		return nil, err
	}
	return tweaked{networkv1connect.NewNetworkServiceClient(conn.HTTPClient, conn.BaseURL), k}, nil
}

// start runs a server's side on the machines; again after k.stop, as a restarted server does.
func (k *kernel) start() {
	k.t.Helper()
	l := k.lab
	l.s = New(Options{Store: l.st, Config: l.cfg, Logger: slog.New(slog.DiscardHandler),
		Machines: func() ([]nodes.Machine, bool) {
			l.mu.Lock()
			defer l.mu.Unlock()
			var out []nodes.Machine
			for i, id := range k.order[1:] {
				ip := k.lan + strconv.Itoa(i+2)
				out = append(out, nodes.Machine{ID: id, Name: id, Address: ip, Addresses: []string{ip}, Via: "tcp", Connected: true})
			}
			return out, true
		},
		Instance:   func(_ context.Context, m string) string { return m },
		Network:    func(id string) (networkv1connect.NetworkServiceClient, error) { return k.client(id) },
		BridgePool: func(context.Context) string { return "10.89.0.0/16" },
		Addresses:  func(context.Context) []string { l.mu.Lock(); defer l.mu.Unlock(); return []string{k.lan + "1"} },
		Taken:      func() []netip.Prefix { return nil },
		Gone:       func(context.Context, string) (bool, error) { return false, nil },
		Install:    func(context.Context, string) string { return "" },
		Serve:      func(netip.Addr) int { return 5100 }, Visit: func(context.Context, string) {},
		Carry: func(node string, own, its uint16) (here, there netip.AddrPort) {
			l.mu.Lock()
			carry := k.carry
			l.mu.Unlock()
			if carry == nil {
				return netip.AddrPort{}, netip.AddrPort{}
			}
			return carry(node, own, its)
		},
		Now: time.Now,
	})
	ctx, cancel := context.WithCancel(context.Background())
	k.stop = cancel
	k.t.Cleanup(cancel)
	must(k.t, l.s.Start(ctx))
}

func (k *kernel) until(what string, d time.Duration, ok func() bool) {
	k.t.Helper()
	for end := time.Now().Add(d); !ok(); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(end) {
			k.t.Fatalf("after %s still not: %s", d, what)
		}
	}
}

func (k *kernel) state(a, b string, want string) {
	k.t.Helper()
	k.until(fmt.Sprintf("%s and %s are %s", a, b, want), 40*time.Second, func() bool {
		for _, p := range k.lab.s.Overview("").Paths {
			if p.ID == pairOf(a, b).String() {
				return p.State == want
			}
		}
		return false
	})
}

type workload struct{ ns, ip string }

// workload starts a program in an environment on a machine; it answers on port 80.
func (k *kernel) workload(machine, env, name string, aliases ...string) workload {
	k.t.Helper()
	c, err := k.client(machine)
	must(k.t, err)
	node := machine
	if node == nodes.ServerID {
		node = ""
	}
	c = k.lab.s.Network(machine, node, c)
	ctx := context.Background()
	_, err = c.EnsureNetwork(ctx, connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: &networkv1.NetworkSpec{Id: env, EnvironmentId: env, Ipv4: true}}))
	must(k.t, err)
	res, err := c.Attach(ctx, connect.NewRequest(&networkv1.AttachRequest{NetworkId: env, WorkloadId: name, Aliases: aliases, Kind: networkv1.AttachmentKind_ATTACHMENT_KIND_NETNS}))
	must(k.t, err)
	w := workload{filepath.Base(res.Msg.Attachment.NetnsPath), res.Msg.Attachment.Ipv4}
	cmd := k.in(w.ns, "serve 80")
	must(k.t, cmd.Start())
	k.t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	k.until(name+" listens", 10*time.Second, func() bool { _, err := k.get(w.ns, "http://"+w.ip+"/", ""); return err == nil })
	return w
}

// in runs this binary in a namespace, which brings its own resolv.conf.
func (k *kernel) in(ns, do string) *exec.Cmd {
	cmd := exec.Command("ip", "netns", "exec", ns, os.Args[0]) //nolint:gosec,noctx // a test
	cmd.Env = append(os.Environ(), "KILD_TEST_MESH_DO="+do)
	return cmd
}

func (k *kernel) get(ns, url, source string) (string, error) {
	out, err := k.in(ns, strings.TrimSpace("get "+url+" "+source)).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s from %s: %w: %s", url, ns, err, out)
	}
	return string(out), nil
}

func (k *kernel) opens(ns, url, want string) {
	k.t.Helper()
	k.until(ns+" opens "+url, 20*time.Second, func() bool {
		got, err := k.get(ns, url, "")
		if err != nil {
			k.t.Log(err)
		}
		return err == nil && strings.HasPrefix(got, want)
	})
}

func (k *kernel) refused(id string) uint64 {
	k.t.Helper()
	c, err := k.client(id)
	must(k.t, err)
	res, err := c.SetMesh(context.Background(), connect.NewRequest(&networkv1.SetMeshRequest{}))
	must(k.t, err)
	return res.Msg.Status.RefusedPackets
}

// 17 with a kernel: a server alone gets no interface, no port and no rule of it; and all of it goes with the last node.
func TestLiveAlone(t *testing.T) {
	k := newKernel(t, 1)
	a := k.workload(nodes.ServerID, "env_a", "w1", "api")
	quiet := func() string {
		return k.sh("ip netns exec kild-tm0 sh -c 'ip -o link show type wireguard; ss -lunH | grep -v :53 || true; nft list ruleset | grep ms_ || true'")
	}
	time.Sleep(3 * time.Second)
	if got := quiet(); got != "" {
		t.Fatalf("one machine, and there is a network between nodes: %s", got)
	}
	k.join(1)
	k.state(nodes.ServerID, "nd_1", Direct)
	if b := k.workload("nd_1", "env_a", "w2", "web"); b.ip == a.ip {
		t.Fatalf("both are %s", a.ip)
	}
	k.opens(a.ns, "http://web.internal/", "saw "+a.ip)
	k.lab.mu.Lock()
	k.order = k.order[:1]
	k.lab.mu.Unlock()
	k.lab.s.Kick()
	k.until("the server has no network between nodes again", 20*time.Second, func() bool { return quiet() == "" })
	if got := k.workload(nodes.ServerID, "env_a", "w3"); netip.MustParsePrefix(got.ip+"/24").Masked() != netip.MustParsePrefix(a.ip+"/24").Masked() {
		t.Errorf("the environment moved from %s to %s", a.ip, got.ip)
	}
}

// The next workload gets the address of one that ended, and is reached at once: by the machine (Kild, the ingress), and by a
// neighbour that talked to the one before. The gateway's card stays the same as well (mac in net/bridge).
func TestLiveAddressGivenAgain(t *testing.T) {
	k := newKernel(t, 1)
	ctx := context.Background()
	c, err := k.client(nodes.ServerID)
	must(t, err)
	end := func(name string) {
		t.Helper()
		all, err := c.ListAttachments(ctx, connect.NewRequest(&networkv1.ListAttachmentsRequest{}))
		must(t, err)
		for _, a := range all.Msg.Attachments {
			if a.WorkloadId == name {
				_, err := c.Detach(ctx, connect.NewRequest(&networkv1.DetachRequest{AttachmentId: a.Id}))
				must(t, err)
			}
		}
	}
	gateway := func() string {
		return k.sh("ip -n kild-tm0 -o link show type bridge | grep -o 'link/ether [^ ]*'")
	}
	near, old := k.workload(nodes.ServerID, "env_a", "near"), k.workload(nodes.ServerID, "env_a", "old")
	from, url, card := []string{"kild-tm0", near.ns}, "http://"+old.ip+"/", gateway()
	for _, ns := range from {
		k.opens(ns, url, "saw")
	}
	end("old")
	if next := k.workload(nodes.ServerID, "env_a", "next"); next.ip != old.ip {
		t.Fatalf("it has %s, not %s: this test needs the same address twice", next.ip, old.ip)
	}
	for _, ns := range from {
		if _, err := k.get(ns, url, ""); err != nil {
			t.Errorf("not reached at once: %v", err)
		}
	}
	end("near")
	end("next")
	if now := gateway(); now != card {
		t.Errorf("the gateway's card was %s and is %s: workloads that knew it lose their gateway", strings.TrimSpace(card), strings.TrimSpace(now))
	}
}

// 8, and the package's exit check: a program on node one opens http://api.internal on node two and gets 50 MB,
// directly and through the relay, also where the Ethernet is narrower and says so to nobody.
func TestLargeResponseOverMesh(t *testing.T) {
	k := newKernel(t, 3)
	k.state("nd_1", "nd_2", Direct)
	web := k.workload("nd_1", "env_a", "w1", "web")
	api := k.workload("nd_2", "env_a", "w2", "api", "1.api")
	k.opens(web.ns, "http://api.internal/", "saw "+web.ip) // its own address, not a node's
	big := func(how string) {
		t.Helper()
		began := time.Now()
		got, err := k.get(web.ns, "http://api.internal/big", "")
		if err != nil || got != strconv.Itoa(liveBig) {
			t.Fatalf("%s: %q, %v", how, got, err)
		}
		t.Logf("%s: 50 MB in %s", how, time.Since(began).Round(time.Millisecond))
	}
	big("direct")
	session := func() string { // when nd_1 and the server last made one
		key := strings.TrimSpace(k.sh("ip netns exec kild-tm0 wg show kild-tma-m0 public-key"))
		for line := range strings.Lines(k.sh("ip netns exec kild-tm1 wg show kild-tmb-m0 latest-handshakes")) {
			if at, ok := strings.CutPrefix(line, key); ok {
				return strings.TrimSpace(at)
			}
		}
		return "none"
	}
	k.until("nd_1 has a session with the server", 40*time.Second, func() bool { s := session(); return s != "none" && s != "0" })
	before := session()

	// Killed half way through, the component comes back and nobody notices.
	done := make(chan error, 1)
	go func() {
		got, err := k.get(web.ns, "http://"+api.ip+"/big", "")
		if err == nil && got != strconv.Itoa(liveBig) {
			err = errors.New("cut off after " + got)
		}
		done <- err
	}()
	must(t, k.hosts["nd_2"].Kill(context.Background(), k.ids["nd_2"]))
	if err := <-done; err != nil {
		t.Errorf("while the component restarted: %v", err)
	}
	k.until("nd_2's component is back", 30*time.Second, func() bool {
		c, err := k.client("nd_2")
		if err != nil {
			return false
		}
		r, err := c.SetMesh(context.Background(), connect.NewRequest(&networkv1.SetMeshRequest{}))
		return err == nil && r.Msg.Status.PublicKey != ""
	})

	k.sh(`ip -n kild-tm2 link set eth0 mtu 1380
ip netns exec kild-tm2 nft 'add table inet t; add chain inet t o { type filter hook output priority 0; }; add rule inet t o icmp type destination-unreachable drop'`)
	// A connection that is open while the tunnel narrows learns it from ICMP, which is just what is blocked here.
	k.until("nd_2's tunnel fits its Ethernet", 20*time.Second, func() bool {
		return strings.Contains(k.sh("ip -n kild-tm2 link show kild-tmc-m0"), "mtu 1300 ")
	})
	big("a narrower Ethernet that keeps quiet")
	if _, err := k.lab.s.Prefer(context.Background(), "nd_1", "nd_2", true); err != nil {
		t.Fatal(err)
	}
	k.state("nd_1", "nd_2", Relayed)
	big("relayed")
	if after := session(); after != before {
		t.Errorf("a change of one path ended nd_1's session with the server, and for up to 5 seconds nothing passes then: made at %s, now %s", before, after)
	}
	k.opens(api.ns, "http://web.internal/", "saw "+api.ip)
}

// F58: inside Tailscale the way is 1280 wide, and WireGuard adds 60 to 80 bytes to the 1280 that IPv6 needs. Their
// kernels split those packets, and full ones get through, over the tailnet's IPv4 and its IPv6. What tailscaled does
// with the pieces is not in this test: its filter lets them pass (net/packet and wgengine/filter in tailscale/tailscale).
func TestLiveInsideTailscale(t *testing.T) {
	k := newKernel(t, 2)
	k.state(nodes.ServerID, "nd_1", Direct)
	home, one := k.workload(nodes.ServerID, "env_a", "h1", "home"), k.workload("nd_1", "env_a", "a1", "one")
	for i := range 2 {
		k.sh("ip -n kild-tm%[1]d link set eth0 mtu 1280; ip -n kild-tm%[1]d addr add fd77::%[2]d/64 dev eth0 nodad", i, i+1)
	}
	split := func(what string) int {
		n, err := strconv.Atoi(strings.TrimSpace(k.sh("ip netns exec kild-tm0 nstat -asz %[1]s | awk '$1 == \"%[1]s\" {print $2}'", what)))
		must(t, err)
		return n
	}
	for _, c := range []struct{ how, lan, peer, counter string }{
		{"IPv4", "192.168.77.", "192.168.77.2:", "IpFragCreates"},
		{"IPv6", "fd77::", "[fd77::2]:", "Ip6FragCreates"},
	} {
		k.lab.mu.Lock()
		k.lan = c.lan
		k.lab.mu.Unlock()
		if c.how == "IPv6" {
			k.sh("for i in 0 1; do ip -n kild-tm$i -4 addr flush dev eth0; done")
		}
		k.until("the tunnel fits, over "+c.how, 60*time.Second, func() bool {
			return strings.Contains(k.sh("ip netns exec kild-tm0 wg show kild-tma-m0 endpoints"), c.peer) && strings.Contains(k.sh("ip -n kild-tm0 link show kild-tma-m0"), "mtu 1280 ")
		})
		k.state(nodes.ServerID, "nd_1", Direct)
		k.opens(one.ns, "http://home.internal/", "saw "+one.ip)
		before := split(c.counter)
		if got, err := k.get(one.ns, "http://home.internal/big", ""); err != nil || got != strconv.Itoa(liveBig) {
			t.Fatalf("over %s: %q %v", c.how, got, err)
		}
		if n := split(c.counter) - before; n < 1000 {
			t.Errorf("over %s only %d packets were split: this proves nothing", c.how, n)
		}
		k.opens(home.ns, "http://one.internal/", "saw "+home.ip)
	}
}

// 6: a packet of one environment for another, sent by a node that threw its own rules away.
func TestCrossEnvironmentDropped(t *testing.T) {
	k := newKernel(t, 3)
	k.state("nd_1", "nd_2", Direct)
	a1, b1 := k.workload("nd_1", "env_a", "a1"), k.workload("nd_1", "env_b", "b1")
	a2, b2 := k.workload("nd_2", "env_a", "a2"), k.workload("nd_2", "env_b", "b2")
	k.opens(a1.ns, "http://"+a2.ip+"/", "saw "+a1.ip)
	k.opens(b1.ns, "http://"+b2.ip+"/", "saw "+b1.ip)
	if got, err := k.get(b1.ns, "http://"+a2.ip+"/", ""); err == nil {
		t.Fatalf("env_b reaches env_a: %s", got)
	}
	k.lawless(1)
	for _, path := range []string{Direct, Relayed} {
		if path == Relayed {
			if _, err := k.lab.s.Prefer(context.Background(), "nd_1", "nd_2", true); err != nil {
				t.Fatal(err)
			}
			k.state("nd_1", "nd_2", Relayed)
			k.lawless(1)
		}
		at := "nd_2"
		if path == Relayed {
			at = nodes.ServerID // it stops there already
		}
		was := k.refused(at)
		if got, err := k.get(b1.ns, "http://"+a2.ip+"/", ""); err == nil {
			t.Fatalf("%s: env_b reaches env_a: %s", path, got)
		}
		if now := k.refused(at); now <= was {
			t.Errorf("%s: %s did not count what it refused: %d, then %d", path, at, was, now)
		}
		// Its own environment goes on: only the crossing is refused.
		k.opens(b1.ns, "http://"+b2.ip+"/", "saw "+b1.ip)
	}
	// Nor a service of the other machine itself; the registry's port is for machines, not for containers.
	for ns, port := range map[string]string{"kild-tm2": "8080", "kild-tm0": "5100"} {
		cmd := k.in(ns, "serve "+port)
		must(t, cmd.Start())
		defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
		k.opens(ns, "http://127.0.0.1:"+port+"/", "saw ")
	}
	registry := "http://" + k.lab.s.Address(nodes.ServerID).String() + ":5100/"
	k.opens("kild-tm1", registry, "saw ")
	for _, to := range []string{"http://" + k.lab.s.Address("nd_2").String() + ":8080/", registry} {
		if got, err := k.get(b1.ns, to, ""); err == nil {
			t.Errorf("a container on nd_1 reaches %s: %s", to, got)
		}
	}
	if got, err := k.get("kild-tm1", "http://"+k.lab.s.Address("nd_2").String()+":8080/", ""); err == nil {
		t.Errorf("a node reaches another's own services: %s", got)
	}
	// Something flushes the firewall of nd_2, as a restart of nftables does.
	k.sh("ip netns exec kild-tm2 nft flush ruleset")
	k.until("nd_2 has its rules again", 10*time.Second, func() bool {
		_, err := sh("ip netns exec kild-tm2 nft list ruleset | grep -q 'jump ms_fwd'")
		return err == nil
	})
	if got, err := k.get(b1.ns, "http://"+a2.ip+"/", ""); err == nil {
		t.Errorf("after the flush env_b reaches env_a: %s", got)
	}
	k.opens(b1.ns, "http://"+b2.ip+"/", "saw "+b1.ip)
	// Around the tunnel: Linux answers for any address it has, whichever way a packet comes.
	k.sh("ip -n kild-tm1 route replace %s/32 via 192.168.77.1 dev eth0", k.lab.s.Address(nodes.ServerID))
	if got, err := k.get("kild-tm1", registry, "192.168.77.2"); err == nil {
		t.Errorf("the registry answers a neighbour on the LAN: %s", got)
	}
}

// lawless is a machine whose owner is not our friend: Kild's rules on it are gone.
func (k *kernel) lawless(i int) {
	k.t.Helper()
	k.sh(`ip netns exec kild-tm%[1]d sh -ec 'nft list tables | while read -r _ f t; do for c in $(nft list table $f $t | sed -n "s/^.chain \([^ ]*\) {/\1/p"); do nft flush chain $f $t $c; done; done'`, i)
}

// 7: a node takes addresses that are not its own: another environment's on another node, the router's.
func TestSpoofedSourceRefused(t *testing.T) {
	k := newKernel(t, 3)
	k.state("nd_1", "nd_2", Direct)
	k.state(nodes.ServerID, "nd_1", Direct)
	a0 := k.workload(nodes.ServerID, "env_a", "a0")
	a2 := k.workload("nd_2", "env_a", "a2")
	b1 := k.workload("nd_1", "env_b", "b1")
	router := k.lab.s.Address(nodes.ServerID).String()
	// The router is on the server and reaches every one of them.
	for _, w := range []workload{a0, a2, b1} {
		k.opens("kild-tm0", "http://"+w.ip+"/", "saw ")
	}
	k.lawless(1)
	mine := k.lab.s.Address("nd_1").String()
	k.sh(`for a in %s %s %s; do ip -n kild-tm1 addr add $a/32 dev lo; done`, router, a0.ip, b1.ip)
	attack := func() {
		k.sh(`N="ip netns exec kild-tm1"; $N ip route replace %s/32 dev kild-tmb-m0
$N wg set kild-tmb-m0 peer "$(ip netns exec kild-tm2 wg show kild-tmc-m0 public-key)" allowed-ips 0.0.0.0/0`, a2.ip)
	}
	// WireGuard on nd_2 throws away what is not nd_1's, and also env_b's range there: nd_2 has nothing of env_b, so
	// it was never told that range. The firewall stops nd_1's own address, which has no business in env_a.
	stopped := func() (wireguard, firewall uint64) {
		var links []struct {
			Stats struct {
				RX struct {
					Errors uint64 `json:"errors"`
				} `json:"rx"`
			} `json:"stats64"`
		}
		must(t, json.Unmarshal([]byte(k.sh("ip -n kild-tm2 -s -j link show dev kild-tmc-m0")), &links))
		return links[0].Stats.RX.Errors, k.refused("nd_2")
	}
	for _, c := range []struct {
		who, src  string
		wireguard bool
	}{{"the router", router, true}, {"a container of env_a on the server", a0.ip, true}, {"itself", mine, false}, {"its own container", b1.ip, true}} {
		wg, fw := stopped()
		wg2, fw2 := wg, fw
		for try := 0; try < 5 && (c.wireguard && wg2 <= wg || !c.wireguard && fw2 <= fw); try++ { // nd_1's own Kild may put its paths back in between
			attack()
			if got, err := k.get("kild-tm1", "http://"+a2.ip+"/", c.src); err == nil {
				t.Errorf("nd_1 as %s (%s) reached env_a on nd_2: %s", c.who, c.src, got)
			}
			wg2, fw2 = stopped()
		}
		if c.wireguard && wg2 <= wg || !c.wireguard && fw2 <= fw {
			t.Errorf("nd_1 as %s (%s): nothing arrived at nd_2 and was refused there, so this proves nothing (WireGuard %d to %d, firewall %d to %d)", c.who, c.src, wg, wg2, fw, fw2)
		}
	}
	// A connection that fails and an answer that goes astray look the same to the sender. So look at the container.
	if out := k.sh("ip netns exec %s ss -tnH state syn-recv", a2.ns); strings.TrimSpace(out) != "" {
		t.Errorf("packets arrived at the container: %s", out)
	}
}

// 4 with real firewalls: nd_2 drops what nd_1 sends, so UDP goes one way only.
func TestLiveAsymmetricUdp(t *testing.T) {
	k := newKernel(t, 3)
	k.state("nd_1", "nd_2", Direct)
	a, b := k.workload("nd_1", "env_a", "a1", "one"), k.workload("nd_2", "env_a", "a2", "two")
	k.opens(a.ns, "http://two.internal/", "saw "+a.ip)
	k.sh(`ip netns exec kild-tm2 nft 'add table inet t; add chain inet t i { type filter hook input priority 10; }; add rule inet t i ip saddr 192.168.77.2 udp dport 51871 drop; add rule inet t i ip saddr 192.168.77.2 udp sport 51871 drop'`)
	k.state("nd_1", "nd_2", Relayed)
	k.opens(a.ns, "http://two.internal/", "saw "+a.ip)
	k.opens(b.ns, "http://one.internal/", "saw "+b.ip)
	k.until("the line names nd_2's firewall", 20*time.Second, func() bool {
		p, err := k.lab.s.Test(context.Background(), "nd_1", "nd_2")
		return err == nil && p.On == "nd_2" && p.Command != ""
	})
	k.sh("ip netns exec kild-tm2 nft delete table inet t")
	k.state("nd_1", "nd_2", Direct)
	k.opens(a.ns, "http://two.internal/", "saw "+a.ip)
}

// 9: the server is down. Names and direct paths go on, and a node that dies then stops being answered.
func TestLiveNamesWithoutServer(t *testing.T) {
	k := newKernel(t, 3)
	k.state("nd_1", "nd_2", Direct)
	a, b := k.workload("nd_1", "env_a", "a1", "one", "api"), k.workload("nd_2", "env_a", "a2", "two", "api")
	k.opens(a.ns, "http://two.internal/", "saw "+a.ip)
	k.opens(b.ns, "http://one.internal/", "saw "+b.ip)
	k.stop()
	k.sh("ip -n kild-tm0 link set eth0 down") // the whole machine, relay and all
	time.Sleep(liveDead + 3*time.Second)
	k.opens(a.ns, "http://two.internal/", "saw "+a.ip)
	k.sh("ip -n kild-tm2 link set eth0 down")
	k.until("two.internal is no longer answered on nd_1", liveDead+20*time.Second, func() bool {
		_, err := k.get(a.ns, "http://two.internal/", "")
		return err != nil && strings.Contains(err.Error(), "no such host")
	})
	k.opens(a.ns, "http://api.internal/", "saw ") // the replica at home
	// The server is back and knows nothing by heart: the paths and names are as before.
	k.sh("ip -n kild-tm0 link set eth0 up; ip -n kild-tm2 link set eth0 up")
	k.start()
	k.state("nd_1", "nd_2", Direct)
	k.opens(a.ns, "http://two.internal/", "saw "+a.ip)
}

// 11: an environment others may open connections into, over the mesh; not the other way, and nobody else.
func TestReachableAcrossNodes(t *testing.T) {
	k := newKernel(t, 3)
	k.lab.mu.Lock()
	k.tweak = func(req *networkv1.SetMeshRequest) {
		for _, n := range req.Networks {
			if n.NetworkId == "env_prod" {
				n.ReachableFrom = []string{"env_staging"}
			}
		}
	}
	k.lab.mu.Unlock()
	k.state("nd_1", "nd_2", Direct)
	for _, m := range []string{"nd_1", "nd_2"} { // so that both know the ranges of both
		k.workload(m, "env_prod", "p-"+m)
	}
	staging := k.workload("nd_1", "env_staging", "s1")
	k.workload("nd_2", "env_staging", "s2")
	fork := k.workload("nd_1", "env_fork", "f1")
	k.workload("nd_2", "env_fork", "f2")
	prod := k.workload("nd_2", "env_prod", "p2")
	k.opens(staging.ns, "http://"+prod.ip+"/", "saw "+staging.ip)
	if got, err := k.get(prod.ns, "http://"+staging.ip+"/", ""); err == nil {
		t.Errorf("the other way: %s", got)
	}
	if got, err := k.get(fork.ns, "http://"+prod.ip+"/", ""); err == nil {
		t.Errorf("a fork reaches it: %s", got)
	}
}

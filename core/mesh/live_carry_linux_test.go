package mesh

import (
	"context"
	"net"
	"net/netip"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/nodes/link"
)

// The way without UDP with real kernels (D427): the carriers have their sockets
// in the machines' own namespaces, and the connection between them goes where the
// machines' firewalls do not reach.

// tether is a node's connection for packets.
type tether struct {
	k            *kernel
	server, node *link.Carrier
	mu           sync.Mutex
	cut          func()
}

// inside a namespace f opens its sockets, which stay there.
func (k *kernel) at(id string, f func() error) {
	k.t.Helper()
	done := make(chan error, 1)
	go func() {
		runtime.LockOSThread() // and never unlocked: the thread ends with this goroutine
		fd, err := unix.Open("/run/netns/"+k.ns[id], unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err == nil {
			err = unix.Setns(fd, unix.CLONE_NEWNET)
		}
		if err == nil {
			err = f()
		}
		done <- err
	}()
	must(k.t, <-done)
}

func (k *kernel) tether(id string) *tether {
	k.t.Helper()
	x := &tether{k: k}
	o := link.CarrierOptions{Delay: func() time.Duration { return 100 * time.Millisecond }, Window: func() int { return 4 << 20 }}
	k.at(nodes.ServerID, func() (err error) { x.server, err = link.NewCarrier(o); return err })
	o.Told = true
	k.at(id, func() (err error) { x.node, err = link.NewCarrier(o); return err })
	k.t.Cleanup(func() { x.server.Close(); x.node.Close() })
	x.connect()
	return x
}

// connect makes a new connection, as the agent does after a proxy cut the one before.
func (x *tether) connect() {
	x.k.t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(x.k.t, err)
	defer func() { _ = ln.Close() }()
	a, err := net.Dial("tcp", ln.Addr().String())
	must(x.k.t, err)
	b, err := ln.Accept()
	must(x.k.t, err)
	go func() { _ = x.server.Run(x.k.t.Context(), a, 10*time.Second) }()
	go func() { _ = x.node.Run(x.k.t.Context(), b, 10*time.Second) }()
	x.mu.Lock()
	defer x.mu.Unlock()
	x.cut = func() { _ = a.Close(); _ = b.Close() }
}

// blocks drops packets that come to a machine from outside, "" lets all in again.
func (k *kernel) blocks(id, match string) {
	k.t.Helper()
	k.sh(`ip netns exec %[1]s nft 'add table inet t; delete table inet t'`, k.ns[id])
	if match != "" {
		k.sh(`ip netns exec %[1]s nft 'add table inet t; add chain inet t i { type filter hook input priority -10; }; add rule inet t i iifname eth0 %[2]s drop'`, k.ns[id], match)
	}
}

// asked asks a service again and again and says how long it was without an answer.
type asked struct {
	mu      sync.Mutex
	last    time.Time
	longest time.Duration
	answers int
}

func (k *kernel) asking(ns, url string) *asked {
	x := &asked{last: time.Now()}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() {
		for ctx.Err() == nil {
			_, err := k.get(ns, url, "")
			x.mu.Lock()
			if now := time.Now(); err == nil {
				x.longest, x.last, x.answers = max(x.longest, now.Sub(x.last)), now, x.answers+1
			}
			x.mu.Unlock()
		}
	})
	k.t.Cleanup(func() { cancel(); wg.Wait() })
	return x
}

// gap is the longest time without an answer since it was last called.
func (x *asked) gap() time.Duration {
	x.mu.Lock()
	defer x.mu.Unlock()
	d := max(x.longest, time.Since(x.last))
	x.longest = 0
	return d
}

func newKernelWithLinks(t *testing.T, machines int) (*kernel, map[string]*tether) {
	k := newKernel(t, machines)
	k.lab.set("mesh.carry.after", 2000)
	k.lab.set("mesh.carry.retry", 5000)
	k.lab.set("mesh.carry.retry_max", 5000)
	all := map[string]*tether{}
	for i := range machines - 1 {
		id := "nd_" + strconv.Itoa(i+1)
		all[id] = k.tether(id)
	}
	k.lab.mu.Lock()
	k.carry = func(node string, own, its uint16) (here, there netip.AddrPort) {
		x := all[node]
		x.server.SetPort(own)
		x.server.SetFarPort(its)
		return x.server.Addr(), x.node.Addr()
	}
	k.lab.mu.Unlock()
	return k, all
}

const udp = "meta l4proto udp"

// UDP works, stops and works again while services on two nodes and on the server
// answer each other all the time.
func TestLiveWithoutUDP(t *testing.T) {
	k, tethers := newKernelWithLinks(t, 3)
	k.state(nodes.ServerID, "nd_1", Direct)
	k.state(nodes.ServerID, "nd_2", Direct)
	k.state("nd_1", "nd_2", Direct)
	home := k.workload(nodes.ServerID, "env_a", "h1", "home")
	one, two := k.workload("nd_1", "env_a", "a1", "one"), k.workload("nd_2", "env_a", "a2", "two")
	urls := []string{"http://home.internal/", "http://two.internal/"}
	for _, u := range urls {
		k.opens(one.ns, u, "saw "+one.ip)
	}
	near, far := k.asking(one.ns, urls[0]), k.asking(one.ns, urls[1])
	time.Sleep(3 * time.Second)
	t.Logf("directly: at most %s and %s without an answer", near.gap(), far.gap())

	for id := range k.ns {
		k.blocks(id, udp)
	}
	k.state(nodes.ServerID, "nd_1", Carried)
	k.state(nodes.ServerID, "nd_2", Carried)
	k.state("nd_1", "nd_2", Relayed)
	for _, u := range urls {
		k.opens(one.ns, u, "saw "+one.ip) // each still sees who calls
	}
	if a, b := near.gap(), far.gap(); a > 12*time.Second || b > 25*time.Second {
		t.Errorf("UDP stopped, and there was no answer for %s from the server and %s from the other node", a, b)
	} else {
		t.Logf("UDP stopped: %s without an answer from the server, %s from the other node", a, b)
	}
	for _, p := range k.lab.s.Overview("").Paths {
		t.Logf("%s and %s: %s. %s. %s", p.AName, p.BName, p.State, p.Reason, p.Fix)
	}

	big := func(from workload, url, how string) {
		t.Helper()
		began := time.Now()
		if got, err := k.get(from.ns, url, ""); err != nil || got != strconv.Itoa(liveBig) {
			t.Fatalf("%s: %q, %v", how, got, err)
		}
		t.Logf("%s: 50 MB in %s", how, time.Since(began).Round(time.Millisecond))
	}
	big(one, "http://home.internal/big", "from the server without UDP")
	big(home, "http://two.internal/big", "to the server without UDP")
	big(one, "http://two.internal/big", "between two nodes that both have no UDP")
	near.gap()
	time.Sleep(12 * time.Second) // more than one try of the direct way
	if d := near.gap(); d > 3*time.Second {
		t.Errorf("while UDP is tried again there was no answer for %s", d)
	}

	// The proxy cuts the connection in the middle of a transfer.
	done := make(chan error, 1)
	go func() {
		_, err := k.get(one.ns, "http://home.internal/big", "")
		done <- err
	}()
	time.Sleep(200 * time.Millisecond)
	tethers["nd_1"].cut()
	time.Sleep(500 * time.Millisecond)
	tethers["nd_1"].connect()
	must(t, <-done)

	near.gap()
	for id := range k.ns {
		k.blocks(id, "")
	}
	k.state(nodes.ServerID, "nd_1", Direct)
	k.state(nodes.ServerID, "nd_2", Direct)
	k.state("nd_1", "nd_2", Direct)
	if d := near.gap(); d > 5*time.Second {
		t.Errorf("going back to UDP took %s without an answer", d)
	} else {
		t.Logf("UDP works again: at most %s without an answer", d)
	}
	for _, x := range tethers { // nothing needs them now
		x.cut()
	}
	k.opens(one.ns, urls[0], "saw "+one.ip)
	k.opens(two.ns, "http://one.internal/", "saw "+two.ip)
	if near.answers < 50 || far.answers < 50 {
		t.Errorf("only %d and %d answers: nothing was measured", near.answers, far.answers)
	}
}

// Small packets get through by UDP and full ones do not, as behind a line with a
// smaller MTU that tells nobody. Every transfer would hang. A machine that joins
// where UDP never worked does not wait for it either.
func TestLiveLargePacketsLost(t *testing.T) {
	k, _ := newKernelWithLinks(t, 2)
	k.state(nodes.ServerID, "nd_1", Direct)
	home, one := k.workload(nodes.ServerID, "env_a", "h1", "home"), k.workload("nd_1", "env_a", "a1", "one")
	k.opens(one.ns, "http://home.internal/", "saw "+one.ip)
	k.blocks("nd_1", udp+" udp length > 1400")
	k.blocks(nodes.ServerID, udp+" udp length > 1400")
	k.state(nodes.ServerID, "nd_1", Carried)
	if got, err := k.get(one.ns, "http://home.internal/big", ""); err != nil || got != strconv.Itoa(liveBig) {
		t.Fatalf("%q %v", got, err)
	}
	k.until("the line says why", 30*time.Second, func() bool {
		p := k.lab.s.Overview("").Paths[0]
		return strings.Contains(p.Reason, "only small UDP packets get through") && p.Command == "kild config set mesh.mtu 1280"
	})
	k.lab.set("mesh.mtu", 1280) // what it says
	k.state(nodes.ServerID, "nd_1", Direct)
	if got, err := k.get(home.ns, "http://one.internal/big", ""); err != nil || got != strconv.Itoa(liveBig) {
		t.Fatalf("%q %v", got, err)
	}
}

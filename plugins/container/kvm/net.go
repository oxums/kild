package kvm

import (
	"context"
	"errors"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/plugins/container/vmnet"
)

// A machine's network. The network component made a namespace with an
// interface, an address and routes, and expects a workload to use them. Incus
// makes a tap for the machine's card, in this server's own namespace. That tap
// moves into the workload's namespace, where every frame goes from it to the
// interface and back (package vmnet), and what leaves the machine must carry
// its own address. So names, rules and limits work as for a container.
//
// Until the tap is there, a rule in the server's own namespace (Guard) drops
// everything it sends.
//
// The tap is new after every start of QEMU, also when that was a restart from
// inside the machine: Incus' events say so, and a look at all machines from
// time to time finds what an event did not.

// hostNet is the part that needs Linux; tests replace it.
type hostNet interface {
	// Check says why this server cannot run machines at all.
	Check() error
	Guard(ctx context.Context) error
	// Look reads the interface in a namespace.
	Look(ctx context.Context, netns string) (*link, error)
	// Join moves the tap into a namespace, unless it is there, and answers the
	// machine's DHCP requests. from is the namespace it may be in from before.
	Join(ctx context.Context, netns, from, tap string, l *link, d *dhcp) (_ wire, fresh bool, _ error)
	// Counters are the tap's: rx is what the machine sent.
	Counters(netns, tap string) (rx, tx uint64, ok bool)
	// Usage is the processor time and memory of a machine's QEMU.
	Usage(pid int64) (cpu time.Duration, memory uint64, ok bool)
	// Space is what a copy of a disk's file takes, as Incus makes one, and what
	// is left where it is for whoever is not root. A directory counts as nothing.
	Space(path string) (copied, free uint64, ok bool)
	// Drop removes a tap that Incus left behind.
	Drop(ctx context.Context, netns, tap string)
}

// wire is a tap in its place.
type wire interface {
	Alive() bool // the tap is there, and no newer one of its name waits in this server's own namespace
	Asked() bool // the machine asked for its address, or used it
	Close()      // stops answering; the tap stays
}

// errNoTap: the machine's card is nowhere. It went with a namespace that was deleted.
var errNoTap = errors.New("the machine's network card is gone: the network it was in was deleted while it ran. Restart the machine, which makes it again")

// link is the interface whose address a machine gets.
type link struct {
	vmnet.Link
	Gateway netip.Addr
}

// address is the one the machine is given.
//
// shortcut: IPv4 only, as the environments' networks are; with IPv6 there it takes router advertisements or DHCPv6.
func (l *link) address() netip.Prefix {
	for _, a := range l.Addresses {
		if a.Addr().Is4() && !a.Addr().IsLinkLocalUnicast() {
			return a
		}
	}
	return netip.Prefix{}
}

// joined is a machine's wire and what is known of it.
type joined struct {
	wire
	netns string
	at    time.Time
	fresh bool // since the machine started: only then does silence mean something
}

func (b *backend) wire(handle string) *joined {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.wires[handle]
}

// unwire stops answering a machine that is off, and removes what is left of its card.
func (b *backend) unwire(ctx context.Context, handle, netns string) {
	b.mu.Lock()
	w := b.wires[handle]
	delete(b.wires, handle)
	delete(b.notes, handle)
	b.mu.Unlock()
	if w != nil {
		w.Close()
		netns = w.netns
	}
	b.net.Drop(ctx, netns, tapOf(handle))
}

// join puts a running machine into its network, if it is not there. What goes
// wrong is noted on the machine: it runs, and its console works. from is the
// namespace that it was in before, if that changed.
func (b *backend) join(ctx context.Context, m *machine, from string) error {
	if m.Net == nil {
		return nil
	}
	if w := b.wire(m.Handle); w != nil {
		if w.netns == m.Net.Netns && w.Alive() {
			return nil
		}
		w.Close()
		if from == "" {
			from = w.netns
		}
	}
	err := func() error {
		l, err := b.net.Look(ctx, m.Net.Netns)
		if err != nil {
			return err
		}
		a := l.address()
		if !a.IsValid() {
			return errors.New("the environment's network gave the machine no IPv4 address. Deploy it again")
		}
		c := b.cfg.Get()
		d := &dhcp{MAC: macOf(m.Handle), Address: a, Gateway: l.Gateway, MTU: l.MTU, Host: m.Net.Hostname, Lease: mins(c.LeaseMinutes), Silent: m.Static}
		for _, s := range m.Net.DNS {
			if ip, err := netip.ParseAddr(s); err == nil && ip.Is4() {
				d.DNS = append(d.DNS, ip)
			}
		}
		l.MAC = d.MAC
		w, fresh, err := b.net.Join(ctx, m.Net.Netns, from, tapOf(m.Handle), l, d)
		if err != nil {
			return err
		}
		b.mu.Lock()
		b.wires[m.Handle] = &joined{wire: w, netns: m.Net.Netns, at: time.Now(), fresh: fresh}
		b.mu.Unlock()
		if fresh {
			b.log(m.Handle, "Its network card is in the environment's network, with the address "+a.Addr().String())
		}
		return nil
	}()
	note := ""
	if err != nil {
		note = "It has no network: " + err.Error()
	}
	b.mu.Lock()
	old := b.notes[m.Handle]
	if note == "" {
		delete(b.notes, m.Handle)
		if w := b.wires[m.Handle]; w != nil && w.fresh && old != "" {
			b.seen[m.Handle] = "" // tell the page
		}
	} else {
		b.notes[m.Handle] = note
		delete(b.wires, m.Handle)
	}
	b.mu.Unlock()
	if note != "" && note != old {
		b.log(m.Handle, note)
	}
	return err
}

// trouble is what is wrong with a running machine, for its page.
func (b *backend) trouble(m *machine) string {
	b.mu.Lock()
	note, w := b.notes[m.Handle], b.wires[m.Handle]
	b.mu.Unlock()
	wait := secs(b.cfg.Get().AddressWait)
	if note != "" || w == nil || !w.fresh || time.Since(w.at) < wait || w.Asked() {
		return note
	}
	if m.Static {
		return "The system has not used its address since it started. Look on the console: `ip a` shows its network card, and `cloud-init status --long` whether the address was written into it. " + guide + "#it-has-no-address"
	}
	return "The system has not asked for an address (DHCP) since it started, so nothing reaches it over the network. Look on the console: `ip a` shows its network card. " +
		"A system that never asks can have the address written into it: turn on Static address when you add the machine. " + guide + "#it-has-no-address"
}

// netDev finds a device's received and sent bytes in /proc/net/dev.
func netDev(s, dev string) (rx, tx uint64, ok bool) {
	for line := range strings.Lines(s) {
		name, rest, found := strings.Cut(line, ":")
		if f := strings.Fields(rest); found && strings.TrimSpace(name) == dev && len(f) >= 9 {
			rx, _ = strconv.ParseUint(f[0], 10, 64)
			tx, _ = strconv.ParseUint(f[8], 10, 64)
			return rx, tx, true
		}
	}
	return 0, 0, false
}

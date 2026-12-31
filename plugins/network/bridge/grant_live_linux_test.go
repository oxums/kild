package bridge

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/sys/unix"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// Real packets for the names that a person grants (D386): this machine is a
// network namespace with this component, nftables and one way out, to a second
// namespace that is the world: a public server, a private one, and the name
// server that says which of them repo.example.com is. As root:
//
//	KILD_TEST_NET=1 go test ./plugins/network/bridge -run TestGrantLive
func TestGrantLive(t *testing.T) {
	const machine, world, public, private = "kildgl-machine", "kildgl-world", "93.184.215.14", "10.66.0.1"
	switch os.Getenv("KILD_TEST_NET") {
	case "":
		t.Skip("needs root on Linux: just test-root net")
	case machine:
	default: // again, inside
		ip := func(args string) error {
			out, err := exec.Command("ip", strings.Fields(args)...).CombinedOutput() //nolint:gosec,noctx // a test
			if err != nil {
				return fmt.Errorf("ip %s: %w: %s", args, err, out)
			}
			return nil
		}
		clean := func() {
			_ = ip("netns del " + machine)
			_ = ip("netns del " + world)
			_ = exec.Command("sh", "hosttest/cleanup.sh", "kild-gl-").Run() //nolint:noctx // a test
		}
		clean()
		t.Cleanup(clean)
		for _, args := range []string{
			"netns add " + machine, "netns add " + world,
			"link add wan0 netns " + machine + " type veth peer name wan0 netns " + world,
			"-n " + machine + " addr add 10.97.0.1/30 dev wan0", "-n " + world + " addr add 10.97.0.2/30 dev wan0",
			"-n " + world + " addr add " + public + "/32 dev lo", "-n " + world + " addr add " + private + "/32 dev lo",
			"-n " + machine + " link set lo up", "-n " + world + " link set lo up",
			"-n " + machine + " link set wan0 up", "-n " + world + " link set wan0 up",
			"-n " + machine + " route add default via 10.97.0.2",
		} {
			if err := ip(args); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("nsenter", "--net=/run/netns/"+machine, os.Args[0], "-test.run=^TestGrantLive$", "-test.v") //nolint:gosec,noctx // a test
		cmd.Env = append(os.Environ(), "KILD_TEST_NET="+machine)
		out, err := cmd.CombinedOutput()
		t.Logf("%s", out)
		if err != nil {
			t.Fatal(err)
		}
		return
	}

	// in runs f on a thread of its own in a network namespace. Its sockets stay there, the thread ends with it.
	in := func(ns string, f func()) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			runtime.LockOSThread()
			fd, err := unix.Open(ns, unix.O_RDONLY|unix.O_CLOEXEC, 0)
			if err == nil {
				err = unix.Setns(fd, unix.CLONE_NEWNET)
				_ = unix.Close(fd)
			}
			if err != nil {
				t.Errorf("enter %s: %v", ns, err)
				return
			}
			f()
		}()
		<-done
		if t.Failed() {
			t.FailNow()
		}
	}

	var answer atomic.Value
	answer.Store(public)
	in("/run/netns/"+world, func() {
		l, err := net.Listen("tcp4", ":80") //nolint:gosec,noctx // a test
		if err != nil {
			t.Error(err)
			return
		}
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
			}
		}()
		names, err := net.ListenPacket("udp4", public+":53") //nolint:noctx // a test
		if err != nil {
			t.Error(err)
			return
		}
		go func() {
			buf := make([]byte, 1500)
			for {
				n, from, err := names.ReadFrom(buf)
				if err != nil {
					return
				}
				var m dnsmessage.Message
				if m.Unpack(buf[:n]) != nil || len(m.Questions) != 1 {
					continue
				}
				m.Response, m.Additionals = true, nil
				m.Answers = []dnsmessage.Resource{{Header: dnsmessage.ResourceHeader{Name: m.Questions[0].Name, Class: dnsmessage.ClassINET, TTL: 1},
					Body: &dnsmessage.AResource{A: netip.MustParseAddr(answer.Load().(string)).As4()}}}
				if out, err := m.Pack(); err == nil {
					_, _ = names.WriteTo(out, from)
				}
			}
		}()
	})

	ctx := context.Background()
	n, err := newNetwork(&sdk.Env{Logger: sdk.NewLogger(os.Stderr, "warn"), StateDir: t.TempDir()}, newDataplane())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.close)
	if err := n.configure(ctx, hostConfig(map[string]any{"namePrefix": "kild-gl-", "dnsUpstreams": []string{public + ":53"}, "dnsTimeoutMillis": 2000,
		"commandTimeoutMillis": 15000, "manageSysctls": true, "firewallPriority": -10, "limitBurstMillis": 100, "egressDnsMinTtlSeconds": 60, "egressDnsMaxTtlSeconds": 3600})); err != nil {
		t.Fatal(err)
	}
	nw, err := n.EnsureNetwork(ctx, connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: &networkv1.NetworkSpec{Id: "env-a", EnvironmentId: "env-a", Ipv4: true}}))
	if err != nil {
		t.Fatal(err)
	}
	join := func(workload string, grants ...string) *networkv1.Attachment {
		t.Helper()
		res, err := n.Attach(ctx, connect.NewRequest(&networkv1.AttachRequest{NetworkId: "env-a", WorkloadId: workload, Kind: networkv1.AttachmentKind_ATTACHMENT_KIND_NETNS,
			Egress: &networkv1.EgressPolicy{Allowlist: true, AllowDomains: []string{"registry.example.com"}, GrantDomains: grants}}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.Attachment
	}
	attach := func(grants ...string) string { t.Helper(); return join("sbx-1", grants...).NetnsPath }
	echo := func(c net.Conn) error {
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := c.Write([]byte("hi")); err != nil {
			return err
		}
		_, err := io.ReadFull(c, make([]byte, 2))
		return err
	}
	// open asks for the name and connects to what it says, as a program in the sandbox does.
	open := func(ns, name string) (c net.Conn, err error) {
		t.Helper()
		in(ns, func() {
			m := query(t, nw.Msg.Network.GatewayIpv4+":53", name+".", dnsmessage.TypeA)
			if len(m.Answers) != 1 {
				t.Errorf("%s: %+v", name, m)
				return
			}
			to := netip.AddrFrom4(m.Answers[0].Body.(*dnsmessage.AResource).A).String()
			if to != answer.Load() {
				t.Errorf("%s is %s, want %s", name, to, answer.Load())
			}
			if c, err = net.DialTimeout("tcp4", to+":80", 2*time.Second); err == nil { //nolint:noctx // a test
				err = echo(c)
			}
		})
		return c, err
	}

	// known connects to an address from before, without asking for a name.
	known := func(ns string) (err error) {
		in(ns, func() {
			var c net.Conn
			if c, err = net.DialTimeout("tcp4", public+":80", 2*time.Second); err == nil { //nolint:noctx // a test
				err = echo(c)
				_ = c.Close()
			}
		})
		return err
	}

	const granted = "repo.example.com"
	ns := attach()
	if _, err := open(ns, granted); err == nil {
		t.Fatal("it opened before anybody said yes")
	}
	start := time.Now()
	attach(granted)
	c, err := open(ns, granted)
	if err != nil {
		t.Fatalf("a granted name is shut: %v", err)
	}
	t.Logf("open %s after the yes", time.Since(start).Round(time.Millisecond))

	attach(granted, "cdn.example.com")
	if err := echo(c); err != nil {
		t.Errorf("a second grant ended a connection: %v", err)
	}

	answer.Store(private)
	if near, err := net.DialTimeout("tcp4", private+":80", 2*time.Second); err != nil || echo(near) != nil { //nolint:noctx // a test
		t.Fatalf("the machine itself does not reach the private server, so this proves nothing: %v", err)
	}
	if _, err := open(ns, granted); err == nil {
		t.Error("a granted name that moved to a private address is open")
	}

	answer.Store(public)
	if err := known(ns); err != nil {
		t.Errorf("an address that the name had a moment ago is shut: %v", err)
	}
	attach()
	if known(ns) == nil {
		t.Error("the address is still open after the grant was taken back")
	}
	if _, err := open(ns, granted); err == nil {
		t.Error("a grant that was taken back is still open")
	}
	if err := echo(c); err == nil {
		t.Error("a connection outlived the grant that was taken back")
	}

	first := join("sbx-1", granted)
	if _, err := open(ns, granted); err != nil {
		t.Errorf("a grant that was given again is shut: %v", err)
	}
	if _, err := n.Detach(ctx, connect.NewRequest(&networkv1.DetachRequest{AttachmentId: first.Id})); err != nil {
		t.Fatal(err)
	}
	next := join("sbx-2")
	if next.Ipv4 != first.Ipv4 {
		t.Fatalf("the next sandbox has %s and not %s, so this proves nothing", next.Ipv4, first.Ipv4)
	}
	if known(next.NetnsPath) == nil {
		t.Error("the next sandbox inherits what was granted to the one before")
	}
	if _, err := n.DeleteNetwork(ctx, connect.NewRequest(&networkv1.DeleteNetworkRequest{Id: "env-a", Force: true})); err != nil {
		t.Error(err)
	}
}

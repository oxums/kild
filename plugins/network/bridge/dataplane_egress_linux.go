//go:build linux

package bridge

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/plugins/network/internal/mesh"
	"golang.org/x/sys/unix"
)

// ensurePath brings up one WireGuard egress path (D89), the way wg-quick
// does for a full tunnel, but scoped to a mark: a device, a routing table
// whose default route is the device, and an ip rule sending marked packets
// there, and one for sockets of the node bound to the device. A family the
// tunnel has no address for gets an unreachable default in that table, so
// marked traffic of that family fails instead of leaking out of the main table.
func (l *linux) ensurePath(ctx context.Context, p pathSpec) error {
	if _, err := exec.LookPath("wg"); err != nil {
		return fmt.Errorf("WireGuard egress paths need the `wg` command, which is not installed. %s", hostreq.WireGuard.Fix())
	}
	wg := p.WG
	addr, err := netip.ParsePrefix(wg.Address)
	if err != nil {
		return fmt.Errorf("wireguard address %q: %w", wg.Address, err)
	}
	if !l.linkExists(ctx, p.Dev) {
		if _, err := l.run(ctx, "", "ip", "link", "add", "dev", p.Dev, "type", "wireguard"); err != nil {
			if strings.Contains(err.Error(), "Unknown device type") || strings.Contains(err.Error(), "not supported") {
				return fmt.Errorf("%w. The kernel has no WireGuard module: run `modprobe wireguard` (Linux 5.6+ has it built in; on older kernels install wireguard-dkms)", err)
			}
			return err
		}
	}
	// Keys go through stdin so they never show in the process list.
	if _, err := l.run(ctx, mesh.Clamped(wg.PrivateKey)+"\n", "wg", "set", p.Dev, "private-key", "/dev/stdin"); err != nil {
		return err
	}
	peer := []string{"set", p.Dev, "peer", wg.PeerPublicKey, "endpoint", wg.Endpoint, "allowed-ips", "0.0.0.0/0,::/0"}
	if wg.KeepaliveSeconds > 0 {
		peer = append(peer, "persistent-keepalive", strconv.Itoa(int(wg.KeepaliveSeconds)))
	}
	if _, err := l.run(ctx, "", "wg", peer...); err != nil {
		if s := err.Error(); strings.Contains(s, "name resolution") || strings.Contains(s, "not known") || strings.Contains(s, "timed out") { // wg(8) retries a lookup for a while
			host, _, _ := net.SplitHostPort(wg.Endpoint)
			return fmt.Errorf("%w. This node may not be able to resolve the gateway's name: check `getent hosts %s`, or set \"Gateway address\" to an IP address (Settings → Components → the e/gateway instance)", err, host)
		}
		return err
	}
	if wg.PresharedKey != "" {
		if _, err := l.run(ctx, wg.PresharedKey+"\n", "wg", "set", p.Dev, "peer", wg.PeerPublicKey, "preshared-key", "/dev/stdin"); err != nil {
			return err
		}
	}
	mtu := "1420" // wg-quick's default for an IPv4 endpoint
	if wg.Mtu > 0 {
		mtu = strconv.Itoa(int(wg.Mtu))
	}
	table := strconv.Itoa(int(p.Table))
	steps := [][]string{
		{"address", "replace", addr.String(), "dev", p.Dev},
		{"link", "set", "dev", p.Dev, "mtu", mtu, "up"},
	}
	for _, fam := range []string{"-4", "-6"} {
		if (fam == "-4") == addr.Addr().Is4() {
			steps = append(steps, []string{fam, "route", "replace", "default", "dev", p.Dev, "table", table})
		} else {
			steps = append(steps, []string{fam, "route", "replace", "unreachable", "default", "table", table})
		}
		steps = append(steps, pathRules(p, fam)...)
	}
	for _, s := range steps {
		if s[2] == "del" {
			l.drain(ctx, s)
		} else if _, err := l.run(ctx, "", "ip", s...); err != nil {
			return err
		}
	}
	// Replies come in on the tunnel from addresses the main table routes
	// elsewhere: strict reverse-path filtering would drop them.
	rp := filepath.Join("/proc/sys/net/ipv4/conf", p.Dev, "rp_filter")
	if err := os.WriteFile(rp, []byte("2"), 0o644); err != nil {
		return fmt.Errorf("set loose reverse-path filtering on %s: %w. Run `sysctl -w net.ipv4.conf.%s.rp_filter=2`", p.Dev, err, p.Dev)
	}
	return nil
}

// drain repeats a `rule del`, which removes the first match only, until it finds none.
func (l *linux) drain(ctx context.Context, del []string) {
	for {
		if _, err := l.run(ctx, "", "ip", del...); err != nil {
			return
		}
	}
}

func (l *linux) deletePath(ctx context.Context, p pathSpec) error {
	for _, fam := range []string{"-4", "-6"} {
		for _, s := range pathRules(p, fam) {
			if s[2] == "del" {
				l.drain(ctx, s)
			}
		}
		_, _ = l.run(ctx, "", "ip", fam, "route", "flush", "table", strconv.Itoa(int(p.Table)))
	}
	return l.deleteLink(ctx, p.Dev)
}

func (l *linux) allowLearned(ctx context.Context, table string, els []learned) error {
	_, err := l.run(ctx, learnedScript(table, els), "nft", "-f", "-")
	return err
}

func (l *linux) forgetLearned(ctx context.Context, table string, workloads []netip.Addr, keep map[netip.Addr]bool) error {
	for _, f := range families {
		listed, err := l.run(ctx, "", "nft", "-j", "list", "set", "inet", table, "egdns"+f.suffix)
		if err != nil {
			if notFound(err) {
				continue // no rules yet
			}
			return err
		}
		script, err := forgetScript(table, []byte(listed), workloads, keep)
		if err != nil {
			return err
		}
		if script == "" {
			continue
		}
		if _, err := l.run(ctx, script, "nft", "-f", "-"); err != nil {
			return err
		}
	}
	return nil
}

// probe fetches url from inside a namespace. Every socket is opened by a
// goroutine locked to a thread that entered the namespace; that thread is
// never unlocked, so Go discards it instead of reusing it elsewhere (the
// containernetworking ns package documents why).
func (l *linux) probe(ctx context.Context, ns string, gw netip.Addr, url string, timeout time.Duration, max int) (int, string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	dial := dialIn(filepath.Join(netnsDir, ns))
	res := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dial(ctx, network, netip.AddrPortFrom(gw, 53).String())
	}}
	tr := &http.Transport{
		DisableKeepAlives: true,
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := res.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			var last error
			for _, ip := range ips {
				c, err := dial(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
				if err == nil {
					return c, nil
				}
				last = err
			}
			return nil, last
		},
	}
	defer tr.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("User-Agent", "kild-egress-check")
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(max)))
	return resp.StatusCode, string(body), err
}

// dialIn returns a dialer whose sockets live in the namespace at path. The
// address must be a literal, so nothing resolves on another thread.
func dialIn(path string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		type result struct {
			c   net.Conn
			err error
		}
		ch := make(chan result, 1)
		go func() {
			runtime.LockOSThread() // never unlocked: see probe
			f, err := os.Open(path)
			if err != nil {
				ch <- result{nil, err}
				return
			}
			defer func() { _ = f.Close() }()
			if err := unix.Setns(int(f.Fd()), unix.CLONE_NEWNET); err != nil {
				ch <- result{nil, fmt.Errorf("enter network namespace %s: %w", path, err)}
				return
			}
			c, err := (&net.Dialer{FallbackDelay: -1}).DialContext(ctx, network, addr)
			ch <- result{c, err}
		}()
		r := <-ch
		return r.c, r.err
	}
}

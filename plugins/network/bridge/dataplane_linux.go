//go:build linux

package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/sdk/go/require"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const netnsDir = "/run/netns" // where `ip netns` keeps named namespaces

type linux struct {
	timeout atomic.Int64 // per command, ns
	bridged atomic.Bool  // br_netfilter passes bridged traffic to nftables
	linkOf  sync.Map     // local address → index of the interface that had it (linkMTU)
}

func newDataplane() dataplane {
	l := &linux{}
	l.timeout.Store(int64(15 * time.Second))
	return l
}

// run executes one host command. Its error names the command, quotes the
// tool's own message and, when known, the fix.
func (l *linux) run(ctx context.Context, stdin string, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(l.timeout.Load()))
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if ctx.Err() == context.DeadlineExceeded {
			msg = fmt.Sprintf("timed out after %s (raise commandTimeoutMillis if the host is very slow)", time.Duration(l.timeout.Load()))
		}
		return out.String(), &cmdError{cmd: name + " " + strings.Join(args, " "), msg: msg, err: err}
	}
	return out.String(), nil
}

type cmdError struct {
	cmd, msg string
	err      error
}

func (e *cmdError) Error() string {
	s := fmt.Sprintf("`%s` failed: %s", e.cmd, firstLines(e.msg, 6))
	if strings.Contains(e.msg, "Operation not permitted") {
		s += ". Kild needs root (CAP_NET_ADMIN) for this: run it as root, as the systemd unit does"
	}
	return s
}

func (e *cmdError) Unwrap() error { return e.err }

func firstLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = append(lines[:n], fmt.Sprintf("… (%d more lines)", len(lines)-n))
	}
	return strings.Join(lines, "\n")
}

func notFound(err error) bool {
	var ce *cmdError
	return errors.As(err, &ce) && (strings.Contains(ce.msg, "Cannot find device") || strings.Contains(ce.msg, "No such file") ||
		strings.Contains(ce.msg, "does not exist"))
}

func (l *linux) preflight(ctx context.Context, c *Config) error {
	if c.CommandTimeoutMs > 0 {
		l.timeout.Store(int64(time.Duration(c.CommandTimeoutMs) * time.Millisecond))
	}
	if os.Geteuid() != 0 {
		return errors.New("net/bridge needs root to create bridges, namespaces and firewall rules, and Kild runs as an ordinary user: run Kild as root (the systemd unit from scripts/install.sh does), or start this component on a host where it can")
	}
	for _, r := range []require.Requirement{hostreq.IPRoute, hostreq.NFTables} {
		if _, err := exec.LookPath(r.Binaries[0]); err != nil {
			return fmt.Errorf("net/bridge needs the %q command, which is not installed. %s", r.Binaries[0], r.Fix())
		}
	}
	if _, err := l.run(ctx, "", "nft", "list", "tables"); err != nil {
		return fmt.Errorf("nftables does not work on this host (%w). The kernel needs CONFIG_NF_TABLES and CONFIG_NF_TABLES_INET; on a container host, give Kild CAP_NET_ADMIN", err)
	}
	if c.Egress {
		if v, _ := os.ReadFile("/proc/sys/net/ipv4/ip_forward"); strings.TrimSpace(string(v)) != "1" {
			if !c.ManageSysctls {
				return errors.New("IPv4 forwarding is off, so workloads cannot reach the internet: run `sysctl -w net.ipv4.ip_forward=1` (and add it to /etc/sysctl.d/), or turn on \"Turn on IP forwarding\" in the net/bridge settings")
			}
			if err := os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1"), 0o644); err != nil {
				return fmt.Errorf("turn on IPv4 forwarding: %w. Run `sysctl -w net.ipv4.ip_forward=1` by hand", err)
			}
		}
	}
	v, _ := os.ReadFile("/proc/sys/net/bridge/bridge-nf-call-iptables")
	l.bridged.Store(strings.TrimSpace(string(v)) == "1")
	return nil
}

func (l *linux) countsBridgedTraffic() bool { return l.bridged.Load() }

func (l *linux) resolverAddr(gw netip.Addr) string { return netip.AddrPortFrom(gw, 53).String() }

func (l *linux) hostPrefixes(ctx context.Context, prefix string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	addrs, err := l.run(ctx, "", "ip", "-j", "addr", "show")
	if err != nil {
		return nil, err
	}
	var ifs []struct {
		Name string `json:"ifname"`
		Addr []struct {
			Local     string `json:"local"`
			PrefixLen int    `json:"prefixlen"`
		} `json:"addr_info"`
	}
	if err := json.Unmarshal([]byte(addrs), &ifs); err != nil {
		return nil, fmt.Errorf("read `ip -j addr show`: %w", err)
	}
	for _, i := range ifs {
		if i.Name == "lo" || strings.HasPrefix(i.Name, prefix) {
			continue
		}
		for _, a := range i.Addr {
			if ip, err := netip.ParseAddr(a.Local); err == nil && !ip.IsLinkLocalUnicast() {
				out = append(out, netip.PrefixFrom(ip, a.PrefixLen).Masked())
			}
		}
	}
	for _, fam := range []string{"-4", "-6"} {
		routes, err := l.run(ctx, "", "ip", "-j", fam, "route", "show")
		if err != nil {
			return nil, err
		}
		var rs []struct {
			Dst string `json:"dst"`
			Dev string `json:"dev"`
		}
		if err := json.Unmarshal([]byte(routes), &rs); err != nil {
			return nil, fmt.Errorf("read `ip -j route show`: %w", err)
		}
		for _, r := range rs {
			if r.Dst == "default" || strings.HasPrefix(r.Dev, prefix) {
				continue
			}
			if p, err := netip.ParsePrefix(r.Dst); err == nil {
				out = append(out, p.Masked())
			} else if a, err := netip.ParseAddr(r.Dst); err == nil && !a.IsLinkLocalUnicast() {
				out = append(out, netip.PrefixFrom(a, a.BitLen()))
			}
		}
	}
	return out, nil
}

func (l *linux) linkExists(ctx context.Context, name string) bool {
	_, err := l.run(ctx, "", "ip", "link", "show", "dev", name)
	return err == nil
}

// mac is the hardware address of the card that has this IPv4 address: always the same one. The kernel makes up a new one
// for each card, but who talked to a workload goes on sending to its card for up to a minute (ARP), and the address of one
// that ended is given again at once: to the next deployment, or to the same service when it wakes. Nothing reached those
// until then. The bridge gets one as well: without it the kernel takes the lowest of its workloads', and all the others lose
// their gateway when that one ends.
//
// shortcut: a machine of c/kvm brings a card of its own, so its address is found at once only when it speaks first, as
// systems do when they start; to flush the entry in Attach is the way if that is not enough.
func mac(ip netip.Addr) string {
	b := ip.As16()
	return fmt.Sprintf("02:4b:%02x:%02x:%02x:%02x", b[12], b[13], b[14], b[15])
}

func (l *linux) ensureBridge(ctx context.Context, name string, gws []netip.Prefix, mtu int) error {
	if !l.linkExists(ctx, name) { // never on one that is in use: its workloads know the card it has
		if _, err := l.run(ctx, "", "ip", "link", "add", name, "address", mac(gws[0].Addr()), "type", "bridge"); err != nil {
			return err
		}
	}
	steps := [][]string{{"link", "set", "dev", name, "mtu", fmt.Sprint(mtu), "up"}}
	for _, gw := range gws {
		if gw.Addr().Is4() {
			steps = append(steps, []string{"addr", "replace", gw.String(), "dev", name})
		} else {
			steps = append(steps, []string{"-6", "addr", "replace", gw.String(), "dev", name, "nodad"})
		}
	}
	for _, s := range steps {
		if _, err := l.run(ctx, "", "ip", s...); err != nil {
			return err
		}
	}
	return nil
}

func (l *linux) deleteLink(ctx context.Context, name string) error {
	if _, err := l.run(ctx, "", "ip", "link", "del", name); err != nil && !notFound(err) {
		return err
	}
	return nil
}

func (l *linux) ensureWorkload(ctx context.Context, w workloadSpec) (string, error) {
	path := filepath.Join(netnsDir, w.NS)
	if _, err := os.Stat(path); err != nil {
		if _, err := l.run(ctx, "", "ip", "netns", "add", w.NS); err != nil {
			return "", err
		}
	}
	mtu := fmt.Sprint(w.MTU)
	if !l.linkExists(ctx, w.Veth) {
		if _, err := l.run(ctx, "", "ip", "link", "add", w.Veth, "mtu", mtu, "type", "veth",
			"peer", "name", "eth0", "address", mac(w.IP4.Addr()), "mtu", mtu, "netns", w.NS); err != nil {
			return "", err
		}
	}
	steps := [][]string{
		{"link", "set", "dev", w.Veth, "master", w.Bridge, "up"},
		{"-n", w.NS, "link", "set", "lo", "up"},
		{"-n", w.NS, "link", "set", "eth0", "up"},
	}
	if w.IP4.IsValid() {
		steps = append(steps, []string{"-n", w.NS, "addr", "replace", w.IP4.String(), "dev", "eth0"},
			[]string{"-n", w.NS, "route", "replace", "default", "via", w.GW4.String()})
	}
	if w.IP6.IsValid() {
		to := "default"
		if w.Reach6.IsValid() { // names on the internet then fail over to IPv4 at once
			to = w.Reach6.String()
		}
		steps = append(steps, []string{"-n", w.NS, "-6", "addr", "replace", w.IP6.String(), "dev", "eth0", "nodad"},
			[]string{"-n", w.NS, "-6", "route", "replace", to, "via", w.GW6.String()})
	}
	for _, s := range steps {
		if _, err := l.run(ctx, "", "ip", s...); err != nil {
			return "", err
		}
	}
	if w.UnprivPortStart >= 0 { // the workload's user namespace has no capabilities over this host-owned netns
		if _, err := l.run(ctx, "", "ip", "netns", "exec", w.NS, "sysctl", "-qw", fmt.Sprintf("net.ipv4.ip_unprivileged_port_start=%d", w.UnprivPortStart)); err != nil {
			return "", fmt.Errorf("let workloads listen on low ports (unprivilegedPortStart): %w. Install procps (apt-get install procps) or set unprivilegedPortStart to -1 in the net/bridge settings", err)
		}
	}
	// `ip netns exec` and runtimes that honour /etc/netns mount this over /etc/resolv.conf.
	var rc strings.Builder
	for _, gw := range []netip.Addr{w.GW4, w.GW6} {
		if gw.IsValid() {
			fmt.Fprintf(&rc, "nameserver %s\n", gw)
		}
	}
	dir := filepath.Join("/etc/netns", w.NS)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("write the workload's resolv.conf: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "resolv.conf"), []byte(rc.String()), 0o644); err != nil {
		return "", fmt.Errorf("write the workload's resolv.conf: %w", err)
	}
	return path, nil
}

func (l *linux) deleteWorkload(ctx context.Context, ns, veth string) error {
	if err := l.deleteLink(ctx, veth); err != nil {
		return err
	}
	if _, err := l.run(ctx, "", "ip", "netns", "del", ns); err != nil && !notFound(err) {
		return err
	}
	if err := os.RemoveAll(filepath.Join("/etc/netns", ns)); err != nil {
		return fmt.Errorf("remove /etc/netns/%s: %w", ns, err)
	}
	return nil
}

func (l *linux) applyRules(ctx context.Context, table, script string) error {
	_, err := l.run(ctx, script, "nft", "-f", "-")
	if err != nil && strings.Contains(err.Error(), "exists") {
		// A counter set changed shape (counterSetSize): rebuild the table, which resets the counters.
		// In one step: with the table gone and the new one refused, nothing would be between the environments.
		_, err = l.run(ctx, fmt.Sprintf("add table inet %s\ndelete table inet %s\n%s", table, table, script), "nft", "-f", "-")
	}
	if err != nil {
		return fmt.Errorf("load the firewall rules into nftables table inet %s: %w", table, err)
	}
	return nil
}

func (l *linux) readCounters(ctx context.Context, table string) (counters, error) {
	out, err := l.run(ctx, "", "nft", "-j", "list", "table", "inet", table)
	if err != nil {
		if notFound(err) {
			return counters{}, nil
		}
		return counters{}, err
	}
	return parseCounters([]byte(out))
}

func (l *linux) forgetCounters(ctx context.Context, table string, addrs []netip.Addr) error {
	if len(addrs) == 0 {
		return nil
	}
	got, err := l.readCounters(ctx, table)
	if err != nil {
		return err
	}
	drop := map[netip.Addr]bool{}
	for _, a := range addrs {
		drop[a] = true
	}
	fam := func(a netip.Addr) string {
		if a.Is4() {
			return "4"
		}
		return "6"
	}
	var b strings.Builder
	for k := range got.flows {
		if drop[k[0]] || drop[k[1]] {
			fmt.Fprintf(&b, "delete element inet %s flows%s { %s . %s }\n", table, fam(k[0]), k[0], k[1])
		}
	}
	for _, set := range []struct {
		name string
		m    map[netip.Addr]uint64
	}{{"tx", got.tx}, {"rx", got.rx}, {"egtx", got.egTx}, {"egrx", got.egRx}} {
		for a := range set.m {
			if drop[a] {
				fmt.Fprintf(&b, "delete element inet %s %s%s { %s }\n", table, set.name, fam(a), a)
			}
		}
	}
	if b.Len() == 0 {
		return nil
	}
	_, err = l.run(ctx, b.String(), "nft", "-f", "-")
	return err
}

func (l *linux) sweep(ctx context.Context, prefix string, keepLinks, keepNS map[string]bool) error {
	mine := regexp.MustCompile(`^` + regexp.QuoteMeta(prefix) + `[bvwgcm][0-9a-z]+$`) // g: egress path devices (D89), c: kild connect tunnels (D211), m: the network between nodes (D353)
	out, err := l.run(ctx, "", "ip", "-j", "link", "show")
	if err != nil {
		return err
	}
	var links []struct {
		Name string `json:"ifname"`
	}
	if err := json.Unmarshal([]byte(out), &links); err != nil {
		return fmt.Errorf("read `ip -j link show`: %w", err)
	}
	for _, k := range links {
		if mine.MatchString(k.Name) && !keepLinks[k.Name] {
			if err := l.deleteLink(ctx, k.Name); err != nil {
				return fmt.Errorf("remove the stale interface %s: %w", k.Name, err)
			}
		}
	}
	for _, dir := range []string{netnsDir, "/etc/netns"} {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if !mine.MatchString(e.Name()) || keepNS[e.Name()] {
				continue
			}
			if dir == netnsDir {
				if _, err := l.run(ctx, "", "ip", "netns", "del", e.Name()); err != nil && !notFound(err) {
					return fmt.Errorf("remove the stale namespace %s: %w", e.Name(), err)
				}
			} else if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

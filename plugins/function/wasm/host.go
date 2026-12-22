package wasm

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/helpers"
	"github.com/lu2000luk/kild/plugins/egress/direct"
	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/sdk/go/require"
)

// ---- the binary ----

func exeName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// findBinary is where f-wasm is. The default name is looked for next to the
// kild program (a release unpacked there), on PATH and in ~/.local/bin, then
// among Kild's helpers.
func findBinary(name string) (string, error) {
	def := hostreq.FWasm.Name
	if name != "" && name != def {
		p, err := exec.LookPath(name)
		if err != nil {
			return "", fmt.Errorf("the runner binary %s was not found (%w): correct the path in Settings → Components → %s (binary), or set it back to %s", name, err, ID, def)
		}
		return filepath.Abs(p)
	}
	if exe, err := os.Executable(); err == nil {
		if p, err := exec.LookPath(filepath.Join(filepath.Dir(exe), exeName(def))); err == nil {
			return p, nil
		}
	}
	if p, err := hostreq.FWasm.Find(); err == nil {
		return filepath.Abs(p)
	}
	dir := filepath.Join(helpers.Default().Dir(), def)
	found, _ := filepath.Glob(filepath.Join(dir, "*", runtime.GOOS+"-"+runtime.GOARCH, exeName(def)))
	if len(found) > 0 {
		version := func(p string) string { return filepath.Base(filepath.Dir(filepath.Dir(p))) }
		return filepath.Abs(slices.MaxFunc(found, func(a, b string) int { return require.Compare(version(a), version(b)) }))
	}
	return "", fmt.Errorf("f-wasm, the program that runs WebAssembly functions, was not found (looked next to kild, on PATH and in %s). Download it for this system from %s and put it next to kild, or build it: cargo build --release in tools/f-wasm of Kild's source. %s. "+
		"If it is somewhere else, set its path in Settings → Components → %s (binary)", dir, hostreq.FWasm.DocsURL, hostreq.FWasm.Fix(), ID)
}

// binary is one f-wasm on disk.
type binary struct {
	path string
	info os.FileInfo
}

func statBinary(name string) (binary, error) {
	p, err := findBinary(name)
	if err != nil {
		return binary{}, err
	}
	st, err := os.Stat(p)
	if err != nil {
		return binary{}, fmt.Errorf("the runner binary %s cannot be read: %w. Check its permissions, or set another path in Settings → Components → %s (binary)", p, err, ID)
	}
	return binary{p, st}, nil
}

func (b binary) same(o binary) bool {
	return b.path == o.path && b.info != nil && o.info != nil && os.SameFile(b.info, o.info) &&
		b.info.Size() == o.info.Size() && b.info.ModTime().Equal(o.info.ModTime())
}

// askVersion runs f-wasm --version.
func askVersion(path string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version") //nolint:gosec // the configured runner binary
	cmd.Env = processEnv()
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s does not run (%w): it may be for another system or processor, or half downloaded. Get the one for %s/%s from %s, or build tools/f-wasm on this server",
			path, err, runtime.GOOS, runtime.GOARCH, hostreq.FWasm.DocsURL)
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return strings.TrimSpace(line), nil
}

// ---- memory ----

// fallbackMemory is maxMemoryTotal where the server's memory cannot be read.
const fallbackMemory = 2 << 30

// halfMemory is half of this server's memory (Linux: MemTotal of /proc/meminfo).
func halfMemory(meminfo string) uint64 {
	f, err := os.Open(meminfo)
	if err != nil {
		return fallbackMemory
	}
	defer func() { _ = f.Close() }()
	for sc := bufio.NewScanner(f); sc.Scan(); {
		if fields := strings.Fields(sc.Text()); len(fields) >= 2 && fields[0] == "MemTotal:" {
			if kb, err := strconv.ParseUint(fields[1], 10, 64); err == nil && kb > 0 {
				return kb * 1024 / 2
			}
		}
	}
	return fallbackMemory
}

// ---- the network ----

var interfaceAddrs = net.InterfaceAddrs // tests change this server's addresses

// azureWireServer is Azure's metadata service, at a public address.
const azureWireServer = "168.63.129.16/32"

// node is the network rules every function gets: net/bridge's, and azureWireServer.
type node struct {
	Deny      []string `json:"deny"`
	Allow     []string `json:"allow"`
	Host      []string `json:"host"`
	HostPorts []uint16 `json:"hostPorts"`
}

func nodeRules(cfg *Config) (node, error) {
	addrs, err := interfaceAddrs()
	if err != nil {
		return node{}, fmt.Errorf("this server's own addresses cannot be read (%w), so functions could reach them: check that Kild's user may list the network interfaces", err)
	}
	n := node{Deny: slices.Concat(direct.DefaultDeny4, direct.DefaultDeny6, []string{azureWireServer}), Allow: []string{}, Host: []string{}, HostPorts: append([]uint16{}, cfg.HostPorts...)}
	for _, l := range []struct {
		to   *[]string
		from []string
	}{{&n.Deny, cfg.DenyCidrs}, {&n.Allow, cfg.AllowCidrs}} {
		for _, s := range l.from {
			p, err := prefix(s)
			if err != nil {
				return node{}, err
			}
			*l.to = append(*l.to, p.String())
		}
	}
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip, ok := netip.AddrFromSlice(ipn.IP)
		ip = ip.Unmap()
		if !ok || ip.IsLoopback() || ip.IsLinkLocalUnicast() { // the deny list has those
			continue
		}
		n.Host = append(n.Host, netip.PrefixFrom(ip, ip.BitLen()).String())
		if ones, _ := ipn.Mask.Size(); ones > 0 { // a /0 on a VPN interface is a route, not this server's network
			n.Host = append(n.Host, netip.PrefixFrom(ip, ones).Masked().String())
		}
	}
	slices.Sort(n.Host)
	n.Host = slices.Compact(n.Host)
	return n, nil
}

// dnsFiles are what the sandbox lets name resolution read (DNS_FILES in
// tools/f-wasm/src/sandbox/linux.rs): it holds the files themselves, so one
// that is replaced needs a new process.
var dnsFiles = func() []string {
	if runtime.GOOS != "linux" {
		return nil
	}
	return []string{"/etc/resolv.conf", "/etc/hosts", "/etc/nsswitch.conf", "/etc/host.conf", "/etc/gai.conf"}
}()

func statAll(paths []string) []os.FileInfo {
	out := make([]os.FileInfo, len(paths))
	for i, p := range paths {
		if st, err := os.Stat(p); err == nil {
			out[i] = st
		}
	}
	return out
}

func sameFiles(a, b []os.FileInfo) bool {
	return slices.EqualFunc(a, b, func(x, y os.FileInfo) bool {
		return (x == nil) == (y == nil) && (x == nil || os.SameFile(x, y))
	})
}

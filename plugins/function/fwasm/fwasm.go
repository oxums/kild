// Package fwasm is what a server has for components written as WebAssembly
// (core/component, mode wasm): the program that runs them, the same one that
// runs WebAssembly functions, and the network rules of this machine.
//
// shortcut: Find and Rules are those of plugins/function/wasm (host.go), which
// has settings of its own around them. When either changes, let that package
// call these.
package fwasm

import (
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/component/wasmhost"
	"github.com/lu2000luk/kild/core/helpers"
	"github.com/lu2000luk/kild/plugins/egress/direct"
	"github.com/lu2000luk/kild/plugins/function/internal/isolate"
	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/sdk/go/require"
)

// Runner is component.Options.Wasm for this server.
func Runner() *component.WasmRunner {
	return &component.WasmRunner{Find: Find, Env: Env, Rules: Rules}
}

// Find is where f-wasm is: next to the kild program, on PATH, in ~/.local/bin, then the newest among Kild's helpers.
func Find() (string, error) {
	name := hostreq.FWasm.Name
	file := name
	if runtime.GOOS == "windows" {
		file += ".exe"
	}
	if exe, err := os.Executable(); err == nil {
		if p, err := exec.LookPath(filepath.Join(filepath.Dir(exe), file)); err == nil {
			return p, nil
		}
	}
	if p, err := hostreq.FWasm.Find(); err == nil {
		return filepath.Abs(p)
	}
	dir := filepath.Join(helpers.Default().Dir(), name)
	if found, _ := filepath.Glob(filepath.Join(dir, "*", runtime.GOOS+"-"+runtime.GOARCH, file)); len(found) > 0 {
		version := func(p string) string { return filepath.Base(filepath.Dir(filepath.Dir(p))) }
		return filepath.Abs(slices.MaxFunc(found, func(a, b string) int { return require.Compare(version(a), version(b)) }))
	}
	return "", fmt.Errorf("f-wasm, the program that runs components in WebAssembly, was not found (looked next to kild, on PATH and in %s). Download it for this system from %s and put it next to kild, or build it: cargo build --release in tools/f-wasm of Kild's source. %s",
		dir, hostreq.FWasm.DocsURL, hostreq.FWasm.Fix())
}

// Env is everything the program finds in its environment: never the server's own variables, which hold secrets.
func Env() []string {
	env := isolate.BaseEnv()
	for _, k := range []string{"SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if v, ok := os.LookupEnv(k); ok {
			env[k] = v
		}
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	slices.Sort(out)
	return out
}

var interfaceAddrs = net.InterfaceAddrs // tests change this server's addresses

// azureWireServer is Azure's metadata service, at a public address.
const azureWireServer = "168.63.129.16/32"

// Rules are the addresses no component reaches: private, metadata and special-purpose ones, and this server's own.
func Rules() (wasmhost.Node, error) {
	addrs, err := interfaceAddrs()
	if err != nil {
		return wasmhost.Node{}, fmt.Errorf("this server's own addresses cannot be read (%w), so a component could reach them: check that Kild's user may list the network interfaces", err)
	}
	n := wasmhost.Node{Deny: slices.Concat(direct.DefaultDeny4, direct.DefaultDeny6, []string{azureWireServer}), Allow: []string{}, Host: []string{}}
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

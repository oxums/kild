// Package fwasm is what a server has for components written as WebAssembly
// (core/component, mode wasm): the program that runs them, the same one that
// runs WebAssembly functions, and the network rules of this machine.
//
// shortcut: Rules are those of plugins/function/wasm (host.go), which has
// settings of its own around them. When they change, let that package call these.
package fwasm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sync"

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
	return &component.WasmRunner{Find: Get, Env: Env, Rules: Rules}
}

var name = hostreq.FWasm.Name

func fileName() string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// own is an f-wasm that somebody put on this server: next to the kild program, on PATH or in ~/.local/bin.
func own() (string, bool) {
	if exe, err := os.Executable(); err == nil {
		if p, err := exec.LookPath(filepath.Join(filepath.Dir(exe), fileName())); err == nil {
			return p, true
		}
	}
	p, err := hostreq.FWasm.Find()
	if err == nil {
		p, err = filepath.Abs(p)
	}
	return p, err == nil
}

// Downloads reports whether Kild gets f-wasm for this system by itself.
func Downloads() bool {
	return helpers.Default().Supports(name)
}

// getting is the one download at a time, and how the last one ended.
var getting struct {
	sync.Mutex
	done chan struct{}
	err  error
}

func download() <-chan struct{} {
	getting.Lock()
	defer getting.Unlock()
	if getting.done != nil {
		return getting.done
	}
	done := make(chan struct{})
	getting.done = done
	go func() {
		defer close(done)
		_, err := helpers.Default().Ensure(context.Background(), name)
		getting.Lock()
		getting.done, getting.err = nil, err
		getting.Unlock()
		if err != nil {
			slog.Warn("f-wasm, the program that runs WebAssembly, could not be downloaded", "err", err)
		}
	}()
	return done
}

// Get is Find, once the release that this version of Kild names is here. When
// ctx ends first the download goes on, and what is here already is used. After
// a download that failed nobody waits for the next one while another is here.
func Get(ctx context.Context) (string, error) {
	if _, ok := own(); !ok && Downloads() {
		done := download()
		if _, err := Find(); err != nil || lastError() == nil {
			select {
			case <-done:
			case <-ctx.Done():
			}
		}
	}
	return Find()
}

func lastError() error {
	getting.Lock()
	defer getting.Unlock()
	return getting.err
}

// Find is where f-wasm is now: one that somebody put here, else the release
// that this version of Kild (or a setting) names, else the newest one it
// downloaded before.
func Find() (string, error) {
	if p, ok := own(); ok {
		return p, nil
	}
	m := helpers.Default()
	if st := m.Status(name); st.Cached {
		return filepath.Abs(st.Path)
	}
	if found := m.Installed(name); len(found) > 0 {
		return filepath.Abs(slices.MaxFunc(found, func(a, b helpers.Installed) int { return require.Compare(a.Version, b.Version) }).Path)
	}
	dir := filepath.Join(m.Dir(), name)
	if Downloads() {
		if err := lastError(); err != nil {
			return "", fmt.Errorf("f-wasm, the program that runs WebAssembly, is not on this server and could not be downloaded: %w. For a server without internet: run `kild helpers fetch f-wasm --os %s --arch %s --data ./usb` on another machine, and copy usb/helpers/f-wasm into %s", err, runtime.GOOS, runtime.GOARCH, filepath.Dir(dir))
		}
		return "", errors.New("f-wasm, the program that runs WebAssembly, is not on this server yet. Kild downloads it by itself the first time it is needed: try again in a moment")
	}
	return "", fmt.Errorf("f-wasm, the program that runs WebAssembly, was not found (looked next to kild, on PATH and in %s). Download it for this system from %s and put it next to kild, or build it: cargo build --release in tools/f-wasm of Kild's source. %s",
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

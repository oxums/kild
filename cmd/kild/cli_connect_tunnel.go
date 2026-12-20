package main

// kild connect --mode tunnel: a WireGuard interface into one environment's
// network (D211, D264), brought up with wg-quick so the laptop runs the
// reference tools rather than a driver of Kild's own. The private key is
// made here and never sent; the config file is private to the user; split
// DNS sends only .internal names to the environment's resolver.

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/crypto/curve25519"
)

type connectTunnelCfg struct {
	Peer       connectPeer `json:"peer"`
	Address    string      `json:"address"`
	PublicKey  string      `json:"publicKey"`
	Endpoint   string      `json:"endpoint"`
	AllowedIPs []string    `json:"allowedIps"`
	DNS        string      `json:"dns"`
	Domain     string      `json:"domain"`
	connectClientCfg
}

// cmdRunner runs a host command and returns its combined output.
type cmdRunner func(ctx context.Context, name string, args ...string) (string, error)

func hostRunner(ctx context.Context, name string, args ...string) (string, error) {
	if os.Geteuid() > 0 && runtime.GOOS != "windows" && (name == "wg-quick" || name == "wg") { // -1 on Windows
		args, name = append([]string{name}, args...), "sudo"
	}
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput() //nolint:gosec // fixed tool names; arguments are ours
	if err != nil {
		return string(out), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// tunnelSupported refuses systems without wg-quick, with the reason and what to use instead.
func tunnelSupported(goos string, look func(string) (string, error)) error {
	if goos == "windows" {
		return &cliError{What: "Tunnel mode is not available on Windows yet",
			Why: "It needs the WireGuard driver (Wintun) and admin rights, which kild does not set up on Windows.",
			Fix: "Ports mode reaches the same services without admin rights:", Cmd: "kild connect <environment>", Code: "tunnel_unsupported"}
	}
	if goos != "linux" && goos != "darwin" {
		return &cliError{What: "Tunnel mode needs Linux or macOS", Why: "This is " + goos + ".", Fix: "Use ports mode:", Cmd: "kild connect <environment>", Code: "tunnel_unsupported"}
	}
	for _, tool := range []string{"wg-quick", "wg"} {
		if _, err := look(tool); err != nil {
			fix := "sudo apt install wireguard-tools   (Fedora: sudo dnf install wireguard-tools; Arch: sudo pacman -S wireguard-tools)"
			if goos == "darwin" {
				fix = "brew install wireguard-tools"
			}
			return &cliError{What: "Tunnel mode needs " + tool, Why: tool + " is not on your PATH. kild brings the tunnel up with WireGuard's own tools.",
				Fix: "Install them, or use ports mode (kild connect <environment>), which needs nothing:", Cmd: fix, Code: "tunnel_requirements"}
		}
	}
	return nil
}

// newWGKey makes a WireGuard key pair (base64), clamped as wg genkey does.
func newWGKey() (private, public string, err error) {
	var k [32]byte
	if _, err := rand.Read(k[:]); err != nil {
		return "", "", err
	}
	k[0] &= 248
	k[31] = (k[31] & 127) | 64
	pub, err := curve25519.X25519(k[:], curve25519.Basepoint)
	if err != nil {
		return "", "", err
	}
	return base64.StdEncoding.EncodeToString(k[:]), base64.StdEncoding.EncodeToString(pub), nil
}

// localNets lists this computer's own networks by interface.
func localNets() map[string][]netip.Prefix {
	out := map[string][]netip.Prefix{}
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok {
				if p, ok := netip.AddrFromSlice(n.IP); ok {
					bits, _ := n.Mask.Size()
					out[i.Name] = append(out[i.Name], netip.PrefixFrom(p.Unmap(), bits).Masked())
				}
			}
		}
	}
	return out
}

// subnetOverlap finds a local network that overlaps what the tunnel routes,
// before any route is added (traffic would go to the wrong place).
func subnetOverlap(local map[string][]netip.Prefix, routed []string) error {
	for _, r := range routed {
		rp, err := netip.ParsePrefix(r)
		if err != nil {
			continue
		}
		for iface, ps := range local {
			for _, p := range ps {
				if p.Addr().IsLoopback() || !p.Overlaps(rp) {
					continue
				}
				return &cliError{What: "This computer's network overlaps the environment's",
					Why:  fmt.Sprintf("%s on %s overlaps %s, which the tunnel would route, so traffic would go to the wrong place. Nothing was changed.", p, iface, rp),
					Fix:  "Use ports mode, which routes nothing (kild connect <environment>), or ask an admin to move the range: connect.pool.base for tunnel addresses, the network component's IPv4 pool for environment networks.",
					Code: "subnet_overlap"}
			}
		}
	}
	return nil
}

// ifaceName is a wg-quick interface name: at most 15 characters.
func ifaceName(envID string) string {
	id := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, strings.ToLower(strings.TrimPrefix(envID, "env_")))
	if len(id) > 10 {
		id = id[len(id)-10:]
	}
	return "kild" + id
}

// wgQuickConf is the interface's wg-quick file. Split DNS: only .internal
// goes to the environment's resolver (resolvectl on Linux, /etc/resolver on macOS).
func wgQuickConf(goos, priv string, t *connectTunnelCfg, haveResolvectl bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# kild connect: %s (%s). Remove with: kild connect --cleanup\n[Interface]\nPrivateKey = %s\nAddress = %s\n", t.Peer.Device, t.Peer.ID, priv, t.Address)
	if t.DNS != "" {
		dom := t.Domain
		if dom == "" {
			dom = "internal"
		}
		switch {
		case goos == "darwin":
			fmt.Fprintf(&b, "PostUp = mkdir -p /etc/resolver && printf 'nameserver %s\\n' > /etc/resolver/%s\nPostDown = rm -f /etc/resolver/%s\n", t.DNS, dom, dom)
		case haveResolvectl:
			fmt.Fprintf(&b, "PostUp = resolvectl dns %%i %s && resolvectl domain %%i ~%s\n", t.DNS, dom)
		}
	}
	fmt.Fprintf(&b, "\n[Peer]\nPublicKey = %s\nEndpoint = %s\nAllowedIPs = %s\nPersistentKeepalive = 25\n", t.PublicKey, t.Endpoint, strings.Join(t.AllowedIPs, ", "))
	return b.String()
}

func tunnelDown(ctx context.Context, run cmdRunner, conf string) error {
	_, err := run(ctx, "wg-quick", "down", conf)
	return err
}

// waitHandshake polls the interface until the node answered, or timeout.
func waitHandshake(ctx context.Context, run cmdRunner, iface string, timeout, every time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		out, err := run(ctx, "wg", "show", iface, "latest-handshakes")
		if err == nil {
			for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
				f := strings.Fields(line)
				if len(f) == 2 && f[1] != "0" {
					return nil
				}
			}
		}
		if time.Now().After(deadline) {
			return errHandshake
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(every):
		}
	}
}

var errHandshake = errors.New("no handshake")

func handshakeError(endpoint, env string, timeout time.Duration) error {
	return &cliError{What: "The tunnel got no answer", Why: fmt.Sprintf("No WireGuard handshake with %s within %s. UDP is probably blocked on this network (or the node's firewall does not let that port in).", endpoint, timeout),
		Fix: "Ports mode works over the SSH gateway's TCP port instead:", Cmd: "kild connect " + env, Code: "handshake_timeout"}
}

func connectTunnel(ctx context.Context, sc *scope, e apiEnv, device string) error {
	return runTunnel(ctx, sc.c, e, device, hostRunner, exec.LookPath, localNets())
}

func runTunnel(ctx context.Context, c *apiClient, e apiEnv, device string, run cmdRunner, look func(string) (string, error), local map[string][]netip.Prefix) error {
	if err := tunnelSupported(runtime.GOOS, look); err != nil {
		return err
	}
	priv, pub, err := newWGKey()
	if err != nil {
		return err
	}
	var t connectTunnelCfg
	body := map[string]any{"device": deviceName(device), "system": runtime.GOOS + "/" + runtime.GOARCH, "publicKey": pub}
	if err := c.do(ctx, http.MethodPost, envPath(e.ID, "/connect/peers"), nil, body, &t); err != nil {
		return err
	}
	revoke := func() {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = c.do(dctx, http.MethodDelete, "/v1/connect/peers/"+url.PathEscape(t.Peer.ID), url.Values{"confirm": {"true"}}, nil, nil)
	}
	pool, err := netip.ParsePrefix(t.Address)
	if err != nil {
		revoke()
		return &cliError{What: "The server sent no usable tunnel address", Why: t.Address, Code: "bad_response"}
	}
	if err := subnetOverlap(local, append([]string{pool.String()}, t.AllowedIPs...)); err != nil {
		revoke()
		return err
	}
	iface := ifaceName(e.ID)
	conf := filepath.Join(connectDir(), iface+".conf")
	_, rerr := look("resolvectl")
	if err := os.MkdirAll(connectDir(), 0o700); err != nil {
		revoke()
		return err
	}
	if err := os.WriteFile(conf, []byte(wgQuickConf(runtime.GOOS, priv, &t, rerr == nil)), 0o600); err != nil {
		revoke()
		return err
	}
	saveConnectState(t.Peer.ID, connectState{Server: c.base.String(), PeerID: t.Peer.ID, Mode: "tunnel", Conf: conf, Iface: iface})
	end := func() { // also on Ctrl-C mid-handshake: nothing stays behind
		_ = tunnelDown(context.WithoutCancel(ctx), run, conf)
		revoke()
		_ = os.Remove(conf)
		_ = os.Remove(filepath.Join(connectDir(), t.Peer.ID+".json"))
	}
	if t.DNS == "" || (runtime.GOOS == "linux" && rerr != nil) {
		stderr.step("connect", gWarn, ".internal names won't resolve here (no resolvectl, or the network has no resolver); use addresses.")
	}
	if _, err := run(ctx, "wg-quick", "up", conf); err != nil {
		end()
		if ctx.Err() != nil {
			return nil
		}
		return &cliError{What: "wg-quick could not bring the tunnel up", Why: err.Error(), Fix: "Run it again as root, or use ports mode:", Cmd: "kild connect " + e.Name, Code: "tunnel_failed"}
	}
	timeout := time.Duration(max(t.HandshakeSeconds, 1)) * time.Second
	sp := stderr.spin("connect", "Waiting for the node to answer")
	if err := waitHandshake(ctx, run, iface, timeout, 500*time.Millisecond); err != nil {
		sp.end(gFail, "")
		end()
		if errors.Is(err, errHandshake) {
			return handshakeError(t.Endpoint, e.Name, timeout)
		}
		return nil // Ctrl-C
	}
	sp.end(gOK, "Tunnel up")
	if !flagJSON {
		stdout.step("connect", gActive, e.Name+stdout.dot()+"tunnel "+iface+stdout.dot()+t.Address+" via "+t.Endpoint)
		stdout.step("", gInfo, "Reachable: "+strings.Join(t.AllowedIPs, ", ")+" and *.internal. Nothing else goes through the tunnel.")
		stdout.note("", "Ctrl-C disconnects.")
	} else {
		_ = printJSON(t)
	}
	every := time.Duration(max(t.HeartbeatSeconds, 5)) * time.Second
	for {
		select {
		case <-ctx.Done():
			end()
			stderr.step("connect", gDone, "Disconnected; the tunnel is down.")
			return nil
		case <-time.After(every):
		}
		err := c.do(ctx, http.MethodPost, "/v1/connect/peers/"+url.PathEscape(t.Peer.ID)+"/heartbeat", nil, map[string]any{}, nil)
		var ce *cliError
		if errors.As(err, &ce) && strings.HasPrefix(ce.Code, "peer_") {
			_ = tunnelDown(context.WithoutCancel(ctx), run, conf)
			_ = os.Remove(conf)
			_ = os.Remove(filepath.Join(connectDir(), t.Peer.ID+".json"))
			return ce
		}
	}
}

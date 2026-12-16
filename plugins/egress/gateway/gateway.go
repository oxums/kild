// Package gateway is e/gateway: egress through a WireGuard tunnel to a small
// machine the user owns (a VPS), so a project's traffic leaves from that
// machine's address (docs/06-networking.md "Egress", D89).
//
// The component itself touches no network: it keeps the tunnel's keys and
// hands the network component an l3 path, which brings up the WireGuard
// device next to the workloads and routes only marked (opted-in) traffic
// through it. The far end is set up once with the script GetStatus returns:
// it installs WireGuard, makes its own key (which never leaves the VPS),
// forwards and masquerades the tunnel's traffic, and prints the public key
// to paste back into the instance settings.
//
// All projects using one instance share one tunnel: they leave from the same
// address anyway. shortcut: one peer per instance assumes one node (P3); with
// multi-node (P4) each node needs its own peer and Ensure learns the node.
package gateway

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strconv"
	"sync"
	"text/template"

	"connectrpc.com/connect"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	egressv1 "github.com/lu2000luk/kild/gen/kild/egress/v1"
	"github.com/lu2000luk/kild/gen/kild/egress/v1/egressv1connect"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/plugins/internal/state"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "e/gateway"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	Endpoint       string `json:"endpoint"`
	PeerPublicKey  string `json:"peerPublicKey"`
	PublicAddress  string `json:"publicAddress"`
	TunnelAddress  string `json:"tunnelAddress"`
	GatewayAddress string `json:"gatewayAddress"`
	MTU            int    `json:"mtu"`
	Keepalive      int    `json:"keepaliveSeconds"`
	Interface      string `json:"interfaceName"`
}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Gateway egress",
  "properties": {
    "endpoint": {"type": "string", "default": "", "title": "Gateway address",
      "description": "Where the VPS listens for WireGuard, as host:port, like 203.0.113.9:51820 or gw.example.com:51820. Open that UDP port in the VPS firewall.",
      "x-ui": {"group": "Gateway", "order": 1, "placeholder": "203.0.113.9:51820"}},
    "peerPublicKey": {"type": "string", "default": "", "title": "Gateway public key",
      "description": "Printed by the setup script on the VPS (Settings → Components → this instance → Setup). Leave empty until you have run it.",
      "x-ui": {"group": "Gateway", "order": 2}},
    "publicAddress": {"type": "string", "default": "", "title": "Expected public address",
      "description": "The address the outside sees. Empty: the gateway address's IP. \"Check address\" in Project → Egress compares against it.",
      "x-ui": {"group": "Gateway", "order": 3, "advanced": true}},
    "tunnelAddress": {"type": "string", "default": "10.73.0.2/32", "title": "This side's tunnel address",
      "x-ui": {"group": "Tunnel", "order": 10, "advanced": true}},
    "gatewayAddress": {"type": "string", "default": "10.73.0.1/24", "title": "The VPS's tunnel address",
      "description": "Its network must contain this side's tunnel address.", "x-ui": {"group": "Tunnel", "order": 11, "advanced": true}},
    "mtu": {"type": "integer", "default": 1420, "minimum": 1280, "maximum": 9000, "title": "Tunnel MTU",
      "description": "1420 suits an IPv4 path; use 1400 or less if the VPS is reached over IPv6 or PPPoE.", "x-ui": {"group": "Tunnel", "order": 12, "advanced": true}},
    "keepaliveSeconds": {"type": "integer", "default": 25, "minimum": 0, "maximum": 3600, "title": "Keepalive",
      "description": "Keeps NAT mappings open between this host and the VPS; 0 turns it off.", "x-ui": {"group": "Tunnel", "order": 13, "unit": "s", "advanced": true}},
    "interfaceName": {"type": "string", "default": "kild", "pattern": "^[a-z0-9_-]{1,11}$", "title": "Interface name on the VPS",
      "description": "The setup script creates /etc/wireguard/<name>.conf and the wg-quick@<name> service.", "x-ui": {"group": "Tunnel", "order": 14, "advanced": true}}
  }
}`)

type persisted struct {
	PrivateKey   string          `json:"privateKey"`
	PresharedKey string          `json:"presharedKey"`
	Projects     map[string]bool `json:"projects"`
}

type gateway struct {
	egressv1connect.UnimplementedEgressServiceHandler
	env  *sdk.Env
	cfg  sdk.Config[Config]
	file state.File

	mu sync.Mutex
	st persisted
}

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	g := &gateway{env: env, file: state.New(env.StateDir, "gateway.json")}
	if err := g.file.Load(&g.st); err != nil {
		return nil, err
	}
	if g.st.Projects == nil {
		g.st.Projects = map[string]bool{}
	}
	if g.st.PrivateKey == "" { // first start: this side's keys, kept for good
		k, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		psk := make([]byte, 32)
		_, _ = rand.Read(psk)
		g.st.PrivateKey, g.st.PresharedKey = b64(k.Bytes()), b64(psk)
		if err := g.file.Save(&g.st); err != nil {
			return nil, fmt.Errorf("save the tunnel keys: %w", err)
		}
	}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "egress", Version: "0.1.0", DisplayName: "Gateway (WireGuard)", Icon: "shield-check",
			Description:    "Sends a project's outbound traffic through a WireGuard tunnel to a small VPS you own, so it leaves from that VPS's address.",
			Contracts:      map[string][]string{"egress": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
			Provides: []string{"egress.l3", "egress.stable-ip"},
		},
		Configure: func(_ context.Context, raw json.RawMessage) error { _, err := g.cfg.Set(raw); return err },
		Validate:  func(_ context.Context, raw json.RawMessage, _ bool) *componentv1.Diagnostics { return validate(raw) },
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(egressv1connect.NewEgressServiceHandler(g, opts...))
		},
	}, nil
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func validate(raw json.RawMessage) *componentv1.Diagnostics {
	var c Config
	d := &componentv1.Diagnostics{}
	if err := json.Unmarshal(raw, &c); err != nil {
		return d
	}
	bad := func(path, msg string) {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: path, Code: "invalid", Message: msg})
	}
	if c.Endpoint != "" {
		if _, port, err := net.SplitHostPort(c.Endpoint); err != nil || port == "" {
			bad("/endpoint", fmt.Sprintf("%q is not host:port: add the WireGuard port, like %s:51820", c.Endpoint, c.Endpoint))
		}
	}
	if c.PeerPublicKey != "" {
		if k, err := base64.StdEncoding.DecodeString(c.PeerPublicKey); err != nil || len(k) != 32 {
			bad("/peerPublicKey", "not a WireGuard public key (44 characters of base64, ending in =): copy the line the setup script printed")
		}
	}
	if c.PublicAddress != "" {
		if _, err := netip.ParseAddr(c.PublicAddress); err != nil {
			bad("/publicAddress", fmt.Sprintf("%q is not an IP address", c.PublicAddress))
		}
	}
	tun, err1 := netip.ParsePrefix(c.TunnelAddress)
	gw, err2 := netip.ParsePrefix(c.GatewayAddress)
	switch {
	case c.TunnelAddress != "" && err1 != nil:
		bad("/tunnelAddress", fmt.Sprintf("%q is not an address with its prefix, like 10.73.0.2/32", c.TunnelAddress))
	case c.GatewayAddress != "" && err2 != nil:
		bad("/gatewayAddress", fmt.Sprintf("%q is not an address with its prefix, like 10.73.0.1/24", c.GatewayAddress))
	case err1 == nil && err2 == nil && !gw.Masked().Contains(tun.Addr()):
		bad("/tunnelAddress", fmt.Sprintf("%s is outside the VPS's tunnel network %s: pick an address inside it", tun.Addr(), gw.Masked()))
	}
	return d
}

func (g *gateway) pathID() string { return "gw-" + g.env.InstanceID }

// ready reports why paths cannot be used yet, with the fix.
func (g *gateway) ready() error {
	c := g.cfg.Get()
	switch {
	case c.Endpoint == "":
		return errors.New("the gateway is not set up: set \"Gateway address\" in Settings → Components → this e/gateway instance, run the setup script it shows on your VPS, and paste the key it prints into \"Gateway public key\"")
	case c.PeerPublicKey == "":
		return errors.New("the gateway's public key is missing: run the setup script (Settings → Components → this e/gateway instance → Setup) on your VPS as root and paste the key it prints into \"Gateway public key\"")
	}
	return nil
}

func (g *gateway) publicAddress() string {
	c := g.cfg.Get()
	if c.PublicAddress != "" {
		return c.PublicAddress
	}
	host, _, _ := net.SplitHostPort(c.Endpoint)
	if a, err := netip.ParseAddr(host); err == nil {
		return a.String()
	}
	return "" // a name: the core's check then reports the address without comparing
}

func (g *gateway) path() *networkv1.EgressPath {
	c := g.cfg.Get()
	return &networkv1.EgressPath{Id: g.pathID(), Wireguard: &networkv1.WireGuardPath{
		PrivateKey: g.st.PrivateKey, PresharedKey: g.st.PresharedKey, Address: c.TunnelAddress,
		PeerPublicKey: c.PeerPublicKey, Endpoint: c.Endpoint, Mtu: uint32(c.MTU), KeepaliveSeconds: uint32(c.Keepalive)}}
}

func (g *gateway) GetCapabilities(context.Context, *connect.Request[egressv1.GetCapabilitiesRequest]) (*connect.Response[egressv1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&egressv1.GetCapabilitiesResponse{Capabilities: &egressv1.Capabilities{
		Kinds: []egressv1.PathKind{egressv1.PathKind_PATH_KIND_L3}, StableIp: true}}), nil
}

func (g *gateway) Ensure(_ context.Context, req *connect.Request[egressv1.EnsureRequest]) (*connect.Response[egressv1.EnsureResponse], error) {
	p := req.Msg.ProjectId
	if p == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("/projectId: required"))
	}
	if err := g.ready(); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.st.Projects[p] {
		g.st.Projects[p] = true
		if err := g.file.Save(&g.st); err != nil {
			delete(g.st.Projects, p)
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	return connect.NewResponse(&egressv1.EnsureResponse{Path: g.path(), PublicAddress: g.publicAddress()}), nil
}

func (g *gateway) Release(_ context.Context, req *connect.Request[egressv1.ReleaseRequest]) (*connect.Response[egressv1.ReleaseResponse], error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.st.Projects[req.Msg.ProjectId] {
		delete(g.st.Projects, req.Msg.ProjectId)
		if err := g.file.Save(&g.st); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	return connect.NewResponse(&egressv1.ReleaseResponse{}), nil
}

func (g *gateway) GetStatus(context.Context, *connect.Request[egressv1.GetStatusRequest]) (*connect.Response[egressv1.GetStatusResponse], error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := &egressv1.GetStatusResponse{SetupHelp: "Run this once as root on the VPS (Debian, Ubuntu, Fedora or RHEL). " +
		"It prints the gateway's public key: paste it into \"Gateway public key\". Rerunning it is safe and keeps the key."}
	script, err := g.setupScript()
	if err != nil {
		out.SetupHelp = err.Error()
	}
	out.SetupScript = script
	why := ""
	if err := g.ready(); err != nil {
		why = err.Error()
	}
	for p := range g.st.Projects {
		out.Paths = append(out.Paths, &egressv1.PathStatus{ProjectId: p, PathId: g.pathID(), Ready: why == "", PublicAddress: g.publicAddress(), Message: why})
	}
	sort.Slice(out.Paths, func(i, j int) bool { return out.Paths[i].ProjectId < out.Paths[j].ProjectId })
	return connect.NewResponse(out), nil
}

// The VPS side, after wg-quick(8): the private key stays on the VPS
// (PostUp sets it from a file, the man page's own pattern), the tunnel's
// traffic is forwarded and masqueraded out of the default interface.
var setupTmpl = template.Must(template.New("setup").Parse(`#!/bin/sh
# Kild e/gateway: run once as root on the gateway VPS. Safe to rerun.
set -eu
[ "$(id -u)" = 0 ] || { echo "Run this as root: sudo sh $0" >&2; exit 1; }
if ! command -v wg >/dev/null 2>&1 || ! command -v nft >/dev/null 2>&1; then
  if command -v apt-get >/dev/null 2>&1; then apt-get update -q && apt-get install -yq wireguard-tools nftables
  elif command -v dnf >/dev/null 2>&1; then dnf install -yq wireguard-tools nftables
  else echo "Install wireguard-tools and nftables with your package manager, then rerun this script." >&2; exit 1; fi
fi
OUT=$(ip -4 route show default | awk '{for (i = 1; i < NF; i++) if ($i == "dev") { print $(i + 1); exit }}')
[ -n "$OUT" ] || { echo "This machine has no default IPv4 route, so it cannot be an internet gateway." >&2; exit 1; }
umask 077
mkdir -p /etc/wireguard
[ -s /etc/wireguard/{{.Name}}.key ] || wg genkey > /etc/wireguard/{{.Name}}.key
cat > /etc/wireguard/{{.Name}}.conf <<KILD
[Interface]
Address = {{.GatewayAddress}}
ListenPort = {{.Port}}
PostUp = wg set %i private-key /etc/wireguard/{{.Name}}.key
PostUp = sysctl -qw net.ipv4.ip_forward=1
PostUp = nft -f - <<'NFT'
table ip kild_{{.Name}} {
  chain post { type nat hook postrouting priority 100; policy accept; ip saddr {{.Network}} oifname "$OUT" masquerade; }
  chain fwd { type filter hook forward priority 0; policy accept; iifname "%i" oifname "$OUT" accept; iifname "$OUT" oifname "%i" ct state established,related accept; }
}
NFT
PostDown = nft delete table ip kild_{{.Name}}

[Peer]
# this Kild host
PublicKey = {{.ClientPublicKey}}
PresharedKey = {{.PresharedKey}}
AllowedIPs = {{.ClientAddress}}
KILD
systemctl enable wg-quick@{{.Name}} >/dev/null 2>&1 || true
systemctl restart wg-quick@{{.Name}}
echo
echo "Done. Open UDP port {{.Port}} in this VPS's firewall (for ufw: ufw allow {{.Port}}/udp)."
echo "Paste this into \"Gateway public key\" in Kild:"
echo
wg pubkey < /etc/wireguard/{{.Name}}.key
`))

func (g *gateway) setupScript() (string, error) {
	c := g.cfg.Get()
	priv, err := base64.StdEncoding.DecodeString(g.st.PrivateKey)
	if err != nil {
		return "", err
	}
	k, err := ecdh.X25519().NewPrivateKey(priv)
	if err != nil {
		return "", err
	}
	port := 51820
	if _, p, err := net.SplitHostPort(c.Endpoint); err == nil {
		if n, err := strconv.Atoi(p); err == nil {
			port = n
		}
	}
	gw, err := netip.ParsePrefix(c.GatewayAddress)
	if err != nil {
		return "", fmt.Errorf("the VPS's tunnel address %q is not a prefix: fix it in the instance settings", c.GatewayAddress)
	}
	tun, err := netip.ParsePrefix(c.TunnelAddress)
	if err != nil {
		return "", fmt.Errorf("this side's tunnel address %q is not a prefix: fix it in the instance settings", c.TunnelAddress)
	}
	var b bytes.Buffer
	err = setupTmpl.Execute(&b, map[string]any{"Name": c.Interface, "GatewayAddress": gw.String(), "Network": gw.Masked().String(), "Port": port,
		"ClientPublicKey": b64(k.PublicKey().Bytes()), "PresharedKey": g.st.PresharedKey, "ClientAddress": netip.PrefixFrom(tun.Addr(), tun.Addr().BitLen()).String()})
	return b.String(), err
}

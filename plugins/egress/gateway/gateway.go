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
// All projects using one instance share one tunnel per machine: they leave from
// the same address anyway. Never one tunnel on two machines: WireGuard answers
// a key wherever its last packet came from, so they would take each other's
// answers. The server's own machine keeps the first key and tunnelAddress. A
// node gets a key and address of its own when a project first needs the gateway
// there (D353). The VPS has to be told that key, which only its admin can do:
// the setup script holds every node's, and Ensure refuses a node until its key
// is in nodeKeys. Taking the key out again forgets the node's tunnel.
package gateway

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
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
	Endpoint       string   `json:"endpoint"`
	PeerPublicKey  string   `json:"peerPublicKey"`
	NodeKeys       []string `json:"nodeKeys"` // "nd_x <public key>" or the key alone
	PublicAddress  string   `json:"publicAddress"`
	TunnelAddress  string   `json:"tunnelAddress"`
	GatewayAddress string   `json:"gatewayAddress"`
	MTU            int      `json:"mtu"`
	Keepalive      int      `json:"keepaliveSeconds"`
	Interface      string   `json:"interfaceName"`
}

// keyOf is the public key in a line of nodeKeys: its last word.
func keyOf(line string) string {
	f := strings.Fields(line)
	if len(f) == 0 {
		return ""
	}
	return f[len(f)-1]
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
    "nodeKeys": {"type": "array", "items": {"type": "string"}, "default": [], "title": "Nodes on the gateway",
      "description": "Only with more than one machine: the lines the setup script prints for nodes, one per node. Each node has a tunnel of its own, and work that uses this gateway starts there once its line is here. Take a line out to forget a node you removed from Kild, then run the script again: until then that machine can still use the gateway.",
      "x-ui": {"group": "Gateway", "order": 4, "widget": "tags"}},
    "publicAddress": {"type": "string", "default": "", "title": "Expected public address",
      "description": "The address the outside sees. Empty: the gateway address's IP. \"Check address\" in Project → Egress compares against it.",
      "x-ui": {"group": "Gateway", "order": 3, "advanced": true}},
    "tunnelAddress": {"type": "string", "default": "10.73.0.2/32", "title": "This side's tunnel address",
      "description": "The server's own machine. Other nodes get the next free addresses of the VPS's tunnel network.",
      "x-ui": {"group": "Tunnel", "order": 10, "advanced": true}},
    "gatewayAddress": {"type": "string", "default": "10.73.0.1/24", "title": "The VPS's tunnel address",
      "description": "Its network must contain this side's tunnel address and one address for every other node.", "x-ui": {"group": "Tunnel", "order": 11, "advanced": true}},
    "mtu": {"type": "integer", "default": 1420, "minimum": 1280, "maximum": 9000, "title": "Tunnel MTU",
      "description": "1420 suits an IPv4 path; use 1400 or less if the VPS is reached over IPv6 or PPPoE.", "x-ui": {"group": "Tunnel", "order": 12, "advanced": true}},
    "keepaliveSeconds": {"type": "integer", "default": 25, "minimum": 0, "maximum": 3600, "title": "Keepalive",
      "description": "Keeps NAT mappings open between this host and the VPS; 0 turns it off.", "x-ui": {"group": "Tunnel", "order": 13, "unit": "s", "advanced": true}},
    "interfaceName": {"type": "string", "default": "kild", "pattern": "^[a-z0-9_-]{1,11}$", "title": "Interface name on the VPS",
      "description": "The setup script creates /etc/wireguard/<name>.conf and the wg-quick@<name> service.", "x-ui": {"group": "Tunnel", "order": 14, "advanced": true}}
  }
}`)

// tunnel is one machine's end.
type tunnel struct {
	PrivateKey   string          `json:"privateKey"`
	PresharedKey string          `json:"presharedKey"`
	Projects     map[string]bool `json:"projects"`
	Slot         int             `json:"slot,omitempty"`  // a node's address: the Slot-th free one (nodeAddress)
	Added        bool            `json:"added,omitempty"` // a node's key is in nodeKeys
}

type persisted struct {
	tunnel                    // the server's own machine's, where it was before there were nodes
	Nodes  map[string]*tunnel `json:"nodes,omitempty"` // by node id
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
	if g.st.Nodes == nil {
		g.st.Nodes = map[string]*tunnel{}
	}
	if g.st.PrivateKey == "" { // first start: this side's keys, kept for good
		if err := g.st.newKeys(); err != nil {
			return nil, err
		}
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
		Configure: g.configure,
		Validate:  func(_ context.Context, raw json.RawMessage, _ bool) *componentv1.Diagnostics { return validate(raw) },
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(egressv1connect.NewEgressServiceHandler(g, opts...))
		},
	}, nil
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func (t *tunnel) newKeys() error {
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	psk := make([]byte, 32)
	_, _ = rand.Read(psk)
	t.PrivateKey, t.PresharedKey = b64(k.Bytes()), b64(psk)
	return nil
}

func (t *tunnel) publicKey() (string, error) {
	priv, err := base64.StdEncoding.DecodeString(t.PrivateKey)
	if err != nil {
		return "", err
	}
	k, err := ecdh.X25519().NewPrivateKey(priv)
	if err != nil {
		return "", err
	}
	return b64(k.PublicKey().Bytes()), nil
}

// configure also notes which nodes the admin has put on the gateway, and
// forgets the tunnel of one that was taken off again.
func (g *gateway) configure(_ context.Context, raw json.RawMessage) error {
	c, err := g.cfg.Set(raw)
	if err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	changed := false
	for node, t := range g.st.Nodes {
		pub, err := t.publicKey()
		if err != nil {
			return fmt.Errorf("read the saved tunnel key of node %s: %w", node, err)
		}
		on := slices.ContainsFunc(c.NodeKeys, func(line string) bool { return keyOf(line) == pub })
		if t.Added && !on {
			delete(g.st.Nodes, node)
		}
		changed = changed || on != t.Added
		t.Added = on
	}
	if !changed {
		return nil
	}
	if err := g.file.Save(&g.st); err != nil {
		return fmt.Errorf("save which nodes are on the gateway: %w", err)
	}
	return nil
}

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
	isKey := func(s string) bool { k, err := base64.StdEncoding.DecodeString(s); return err == nil && len(k) == 32 }
	if c.PeerPublicKey != "" && !isKey(c.PeerPublicKey) {
		bad("/peerPublicKey", "not a WireGuard public key (44 characters of base64, ending in =): copy the line the setup script printed")
	}
	for i, line := range c.NodeKeys {
		if !isKey(keyOf(line)) {
			bad(fmt.Sprintf("/nodeKeys/%d", i), fmt.Sprintf("%q does not end in a WireGuard public key (44 characters of base64, ending in =): copy the whole line the setup script printed for the node", line))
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

// pathID differs per node because GetStatus lists a project's paths side by
// side. No machine sees two of them, unless it was removed and joined again as
// a new node: then its old tunnel does not mix with the new one.
func (g *gateway) pathID(node string) string {
	if node == "" {
		return "gw-" + g.env.InstanceID
	}
	return "gw-" + g.env.InstanceID + "-" + node
}

// machines are "" for the server's own, then the nodes that have a tunnel. Callers hold g.mu.
func (g *gateway) machines() []string {
	return append([]string{""}, slices.Sorted(maps.Keys(g.st.Nodes))...)
}

// tunnel is a machine's, nil when it has none. Callers hold g.mu.
func (g *gateway) tunnel(node string) *tunnel {
	if node == "" {
		return &g.st.tunnel
	}
	return g.st.Nodes[node]
}

// nodeAddress is the slot-th address of the tunnel network that neither end uses.
func nodeAddress(c *Config, slot int) (netip.Addr, error) {
	gw, err := netip.ParsePrefix(c.GatewayAddress)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("the VPS's tunnel address %q is not a prefix: fix it in the instance settings", c.GatewayAddress)
	}
	tun, err := netip.ParsePrefix(c.TunnelAddress)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("this side's tunnel address %q is not a prefix: fix it in the instance settings", c.TunnelAddress)
	}
	network := gw.Masked()
	for a := network.Addr().Next(); network.Contains(a.Next()); a = a.Next() { // the last one is for broadcasts
		if a == gw.Addr() || a == tun.Addr() {
			continue
		}
		if slot--; slot == 0 {
			return a, nil
		}
	}
	return netip.Addr{}, fmt.Errorf("the tunnel network %s has no address left for another node: set \"The VPS's tunnel address\" to one in a larger network, like 10.73.0.1/24, in Settings → Components → this e/gateway instance, then run the setup script on the VPS again", network)
}

// address is a machine's tunnel address with its prefix. Callers hold g.mu.
func (g *gateway) address(node string) (string, error) {
	c := g.cfg.Get()
	if node == "" {
		return c.TunnelAddress, nil
	}
	a, err := nodeAddress(c, g.st.Nodes[node].Slot)
	if err != nil {
		return "", err
	}
	return netip.PrefixFrom(a, a.BitLen()).String(), nil
}

// about names a node's end for the admin of the VPS. Callers hold g.mu.
func (g *gateway) about(node string) string {
	pub, _ := g.st.Nodes[node].publicKey()
	addr, _ := g.address(node)
	return fmt.Sprintf("node %s (public key %s, address %s)", node, pub, addr)
}

// waiting is what is left to do before the VPS lets a machine in; "": nothing. Callers hold g.mu.
func (g *gateway) waiting(node string) string {
	if node == "" || g.st.Nodes[node].Added {
		return ""
	}
	return g.about(node) + " is not on the gateway yet: every machine has a tunnel of its own, and the VPS refuses one it was not told about. " +
		"Run the setup script on the VPS again as root (Project → Egress → this gateway's menu → Set up the gateway; the node is in it now), then add the line it prints for the node to \"Nodes on the gateway\" in Settings → Components → this e/gateway instance. " +
		"Until then, run this on the server's own machine (node \"server\")"
}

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

func (g *gateway) GetCapabilities(context.Context, *connect.Request[egressv1.GetCapabilitiesRequest]) (*connect.Response[egressv1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&egressv1.GetCapabilitiesResponse{Capabilities: &egressv1.Capabilities{
		Kinds: []egressv1.PathKind{egressv1.PathKind_PATH_KIND_L3}, StableIp: true}}), nil
}

var nodeName = regexp.MustCompile(`^[A-Za-z0-9._-]{0,64}$`) // it is written into the setup script

func (g *gateway) Ensure(_ context.Context, req *connect.Request[egressv1.EnsureRequest]) (*connect.Response[egressv1.EnsureResponse], error) {
	p, node := req.Msg.ProjectId, req.Msg.NodeId
	if p == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("/projectId: required"))
	}
	if !nodeName.MatchString(node) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("/nodeId: %q is not a node id: use up to 64 letters, digits, dots, dashes and underscores", node))
	}
	if err := g.ready(); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.join(p, node); err != nil {
		return nil, err
	}
	if why := g.waiting(node); why != "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New(why))
	}
	addr, err := g.address(node)
	if err != nil {
		return nil, connect.NewError(connect.CodeResourceExhausted, err)
	}
	c, t := g.cfg.Get(), g.tunnel(node)
	return connect.NewResponse(&egressv1.EnsureResponse{PublicAddress: g.publicAddress(), Path: &networkv1.EgressPath{Id: g.pathID(node), Wireguard: &networkv1.WireGuardPath{
		PrivateKey: t.PrivateKey, PresharedKey: t.PresharedKey, Address: addr,
		PeerPublicKey: c.PeerPublicKey, Endpoint: c.Endpoint, Mtu: uint32(c.MTU), KeepaliveSeconds: uint32(c.Keepalive)}}}), nil
}

// join puts a project on a machine's tunnel, which is made for a node's first
// one, and saves it before anyone is told its key. Callers hold g.mu.
func (g *gateway) join(project, node string) error {
	t := g.tunnel(node)
	fresh := t == nil
	if fresh {
		used := map[int]bool{}
		for _, n := range g.st.Nodes {
			used[n.Slot] = true
		}
		t = &tunnel{Projects: map[string]bool{}, Slot: 1}
		for used[t.Slot] {
			t.Slot++
		}
		if _, err := nodeAddress(g.cfg.Get(), t.Slot); err != nil {
			return connect.NewError(connect.CodeResourceExhausted, err)
		}
		if err := t.newKeys(); err != nil {
			return connect.NewError(connect.CodeInternal, err)
		}
		g.st.Nodes[node] = t
	}
	if t.Projects[project] {
		return nil
	}
	t.Projects[project] = true
	if err := g.file.Save(&g.st); err != nil {
		delete(t.Projects, project)
		if fresh {
			delete(g.st.Nodes, node)
		}
		return connect.NewError(connect.CodeInternal, fmt.Errorf("save the tunnel: %w", err))
	}
	return nil
}

// Release takes the project off every machine's tunnel. The tunnels stay, as
// other projects use them and new keys would have to go to the VPS again.
func (g *gateway) Release(_ context.Context, req *connect.Request[egressv1.ReleaseRequest]) (*connect.Response[egressv1.ReleaseResponse], error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, node := range g.machines() {
		delete(g.tunnel(node).Projects, req.Msg.ProjectId)
	}
	if err := g.file.Save(&g.st); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&egressv1.ReleaseResponse{}), nil
}

func (g *gateway) GetStatus(context.Context, *connect.Request[egressv1.GetStatusRequest]) (*connect.Response[egressv1.GetStatusResponse], error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := &egressv1.GetStatusResponse{SetupHelp: g.setupHelp()}
	script, err := g.setupScript()
	if err != nil {
		out.SetupHelp = err.Error()
	}
	out.SetupScript = script
	why := ""
	if err := g.ready(); err != nil {
		why = err.Error()
	}
	for _, node := range g.machines() {
		msg := cmp.Or(why, g.waiting(node))
		for p := range g.tunnel(node).Projects {
			out.Paths = append(out.Paths, &egressv1.PathStatus{ProjectId: p, PathId: g.pathID(node), Ready: msg == "", PublicAddress: g.publicAddress(), Message: msg})
		}
	}
	slices.SortFunc(out.Paths, func(a, b *egressv1.PathStatus) int { // a project's path that needs something comes last
		return cmp.Or(cmp.Compare(a.ProjectId, b.ProjectId), cmp.Compare(min(len(a.Message), 1), min(len(b.Message), 1)), cmp.Compare(a.PathId, b.PathId))
	})
	return connect.NewResponse(out), nil
}

// setupHelp is what to do with the script. Callers hold g.mu.
func (g *gateway) setupHelp() string {
	help := "Run this once as root on the VPS (Debian, Ubuntu, Fedora or RHEL). " +
		"It prints the gateway's public key: paste it into \"Gateway public key\". Rerunning it is safe and keeps the key."
	var wait, on []string
	for _, node := range g.machines()[1:] {
		if g.st.Nodes[node].Added {
			on = append(on, g.about(node))
		} else {
			wait = append(wait, g.about(node))
		}
	}
	if len(wait) > 0 {
		help += " Not on the gateway yet: " + strings.Join(wait, ", ") + ". Run the script again, then add the lines it prints for nodes to \"Nodes on the gateway\" (Settings → Components → this instance): " +
			"until then, work that uses this gateway does not start there. Open connections through the gateway pause for up to 15 seconds while its tunnel restarts."
	}
	if len(on) > 0 {
		help += " On the gateway: " + strings.Join(on, ", ") + ". After you remove one of them from Kild, take its line out of \"Nodes on the gateway\" and run the script again: until then that machine can still use the gateway."
	}
	return help
}

// The VPS side, after wg-quick(8): the private key stays on the VPS
// (PostUp sets it from a file, the man page's own pattern), the tunnel's
// traffic is forwarded and masqueraded out of the default interface, never to
// another machine's tunnel. The rules are a file of their own: wg-quick reads
// its .conf line by line, so a hook cannot span lines.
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
cat > /etc/wireguard/{{.Name}}.nft <<KILD
table ip kild_{{.Name}} {
  chain post { type nat hook postrouting priority 100; policy accept; ip saddr {{.Network}} oifname "$OUT" masquerade; }
  chain fwd { type filter hook forward priority 0; policy accept; iifname "{{.Name}}" oifname "{{.Name}}" drop; iifname "{{.Name}}" oifname "$OUT" accept; iifname "$OUT" oifname "{{.Name}}" ct state established,related accept; }
}
KILD
cat > /etc/wireguard/{{.Name}}.conf <<KILD
[Interface]
Address = {{.GatewayAddress}}
ListenPort = {{.Port}}
PostUp = wg set %i private-key /etc/wireguard/{{.Name}}.key
PostUp = sysctl -qw net.ipv4.ip_forward=1
PostUp = nft -f /etc/wireguard/{{.Name}}.nft
PostDown = nft delete table ip kild_{{.Name}}
{{range .Peers}}
[Peer]
# {{.Name}}
PublicKey = {{.PublicKey}}
PresharedKey = {{.PresharedKey}}
AllowedIPs = {{.Address}}
{{end}}KILD
systemctl enable wg-quick@{{.Name}} >/dev/null 2>&1 || true
systemctl restart wg-quick@{{.Name}}
echo
echo "Done. Open UDP port {{.Port}} in this VPS's firewall (for ufw: ufw allow {{.Port}}/udp)."
echo "Paste this into \"Gateway public key\" in Kild:"
echo
wg pubkey < /etc/wireguard/{{.Name}}.key
{{- if .NodeLines}}
echo
echo "Add these lines to \"Nodes on the gateway\" on the same page, if they are not there yet:"
echo
{{- range .NodeLines}}
echo "{{.}}"
{{- end}}
{{- end}}
`))

// setupScript lets in the server's own machine and every node that has a tunnel. Callers hold g.mu.
func (g *gateway) setupScript() (string, error) {
	c := g.cfg.Get()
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
	type peer struct{ Name, PublicKey, PresharedKey, Address string }
	var peers []peer
	var lines []string
	for _, node := range g.machines() {
		t := g.tunnel(node)
		pub, err := t.publicKey()
		if err != nil {
			return "", err
		}
		addr, err := g.address(node)
		if err != nil {
			return "", err
		}
		tun, err := netip.ParsePrefix(addr)
		if err != nil {
			return "", fmt.Errorf("this side's tunnel address %q is not a prefix: fix it in the instance settings", addr)
		}
		name := "this Kild host"
		if node != "" {
			name = "node " + node
			lines = append(lines, node+" "+pub)
		}
		peers = append(peers, peer{name, pub, t.PresharedKey, netip.PrefixFrom(tun.Addr(), tun.Addr().BitLen()).String()})
	}
	var b bytes.Buffer
	err = setupTmpl.Execute(&b, map[string]any{"Name": c.Interface, "GatewayAddress": gw.String(), "Network": gw.Masked().String(), "Port": port, "Peers": peers, "NodeLines": lines})
	return b.String(), err
}

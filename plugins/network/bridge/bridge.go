// Package bridge is net/bridge, the default network component
// (docs/06-networking.md). Per environment network it builds one Linux bridge
// with a /24 (and a /64 when IPv6 is asked for), and per workload a network
// namespace joined to that bridge by a veth pair. An embedded resolver on each
// gateway answers `<alias>.internal`; one nftables table isolates environments
// from each other and from the host, applies the e/direct egress policy,
// enforces per-workload limits (D47) and counts bytes per workload pair (D42).
//
// The layout follows the CNI bridge plugin and Docker's bridge driver
// (bridge + veth + namespace, host-local address allocation), with
// aardvark-dns's per-network resolver. Kernel objects carry the configured
// name prefix, and anything with that prefix that the saved state does not
// know is removed at start, so a crash never leaves stale bridges behind.
//
// The Linux data plane drives `ip` and `nft`; on other systems the component
// starts but reports, on Configure, that it needs Linux.
package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	componentv1 "github.com/oxums/kild/gen/kild/component/v1"
	networkv1 "github.com/oxums/kild/gen/kild/network/v1"
	"github.com/oxums/kild/gen/kild/network/v1/networkv1connect"
	"github.com/oxums/kild/plugins/egress/direct"
	"github.com/oxums/kild/plugins/hostreq"
	"github.com/oxums/kild/plugins/internal/state"
	sdk "github.com/oxums/kild/sdk/go"
	"github.com/oxums/kild/sdk/go/require"
)

const ID = "net/bridge"

func init() { sdk.Register(ID, New) }

// Config is the instance config. Every tunable of the component is here.
type Config struct {
	NamePrefix       string   `json:"namePrefix"`
	IPv4Pool         string   `json:"ipv4Pool"`
	IPv6Prefix       string   `json:"ipv6Prefix"`
	MTU              int      `json:"mtu"`
	DNSTTLSeconds    int      `json:"dnsTtlSeconds"`
	DNSUpstreams     []string `json:"dnsUpstreams"`
	DNSTimeoutMillis int      `json:"dnsTimeoutMillis"`
	ResolvConf       string   `json:"resolvConf"`
	Egress           bool     `json:"egress"`
	EgressDeny       []string `json:"egressDeny"`
	EgressAllow      []string `json:"egressAllow"`
	HostPorts        []int    `json:"hostPorts"`
	CounterSetSize   int      `json:"counterSetSize"`
	LimitBurstMillis int      `json:"limitBurstMillis"`
	FirewallPriority int      `json:"firewallPriority"`
	CommandTimeoutMs int      `json:"commandTimeoutMillis"`
	MinIntervalMs    int      `json:"minIntervalMillis"`
	ManageSysctls    bool     `json:"manageSysctls"`
	UnprivPortStart  int      `json:"unprivilegedPortStart"`
	// Egress paths and allow-lists (D89, egress.go).
	EgressTableBase  int `json:"egressTableBase"`
	EgressMarkBase   int `json:"egressMarkBase"`
	EgressRulePrio   int `json:"egressRulePriority"`
	EgressDNSMinTTL  int `json:"egressDnsMinTtlSeconds"`
	EgressDNSMaxTTL  int `json:"egressDnsMaxTtlSeconds"`
	EgressGrantMax   int `json:"egressGrantMaxAddresses"`
	EgressProbeBytes int `json:"egressProbeMaxBytes"`
	// kild connect's tunnel mode (connect.go).
	ConnectMTU int `json:"connectMtu"`
}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Bridge network",
  "properties": {
    "namePrefix": {"type": "string", "default": "kild-", "pattern": "^[a-z][a-z0-9-]{0,8}$", "title": "Name prefix",
      "description": "Bridges, veths, namespaces and the nftables table are named with this. Anything on the host with this prefix that Kild does not know is removed at start, so give every Kild instance on a host its own prefix. Up to 9 characters (Linux interface names are 15 at most).",
      "x-ui": {"group": "Host", "order": 1, "advanced": true}},
    "ipv4Pool": {"type": "string", "default": "10.89.0.0/16", "title": "IPv4 pool",
      "description": "Each environment network gets a /24 from this pool. Ranges already used on the host (Docker, VPNs, the LAN) are skipped automatically.", "x-ui": {"group": "Addresses", "order": 2}},
    "ipv6Prefix": {"type": "string", "default": "fd6b:696c:6400::/48", "title": "IPv6 prefix",
      "description": "A unique-local /48; each network gets a /64 from it.", "x-ui": {"group": "Addresses", "order": 3}},
    "mtu": {"type": "integer", "default": 1500, "minimum": 576, "maximum": 9000, "title": "MTU", "x-ui": {"group": "Addresses", "order": 4, "advanced": true}},
    "dnsTtlSeconds": {"type": "integer", "default": 5, "minimum": 0, "maximum": 3600, "title": "Internal DNS TTL",
      "description": "How long workloads may cache a .internal answer. Short, so a replica that stops is forgotten quickly.", "x-ui": {"group": "DNS", "order": 10, "unit": "s"}},
    "dnsUpstreams": {"type": "array", "items": {"type": "string"}, "default": [], "title": "Upstream DNS servers",
      "description": "host:port servers for every name that is not .internal. Empty: the host's own resolvers.", "x-ui": {"group": "DNS", "order": 11, "widget": "tags"}},
    "dnsTimeoutMillis": {"type": "integer", "default": 2000, "minimum": 100, "maximum": 30000, "title": "Upstream DNS timeout", "x-ui": {"group": "DNS", "order": 12, "unit": "ms", "advanced": true}},
    "resolvConf": {"type": "string", "default": "/etc/resolv.conf", "title": "Host resolver file", "x-ui": {"group": "DNS", "order": 13, "advanced": true}},
    "egress": {"type": "boolean", "default": true, "title": "Internet access (e/direct)",
      "description": "Workloads reach the internet through the host. Metadata services, private ranges and the host's LAN stay blocked.", "x-ui": {"group": "Egress", "order": 20}},
    "egressDeny": {"type": "array", "items": {"type": "string"}, "default": [], "title": "Also block", "description": "Extra address ranges workloads may not reach.", "x-ui": {"group": "Egress", "order": 21, "widget": "tags"}},
    "egressAllow": {"type": "array", "items": {"type": "string"}, "default": [], "title": "Allow anyway", "description": "Address ranges workloads may reach even though they are private, like a database on your LAN.", "x-ui": {"group": "Egress", "order": 22, "widget": "tags"}},
    "hostPorts": {"type": "array", "items": {"type": "integer", "minimum": 1, "maximum": 65535}, "default": [], "title": "Host ports workloads may reach",
      "description": "TCP ports on the host itself that workloads may connect to. Everything else on the host is refused.", "x-ui": {"group": "Egress", "order": 23, "advanced": true}},
    "counterSetSize": {"type": "integer", "default": 65536, "minimum": 1024, "maximum": 1048576, "title": "Traffic counter capacity",
      "description": "Address pairs tracked for traffic wires. Changing it resets the counters.", "x-ui": {"group": "Limits", "order": 30, "advanced": true}},
    "limitBurstMillis": {"type": "integer", "default": 100, "minimum": 1, "maximum": 10000, "title": "Rate limit burst",
      "description": "How much traffic over the limit is let through at once, as milliseconds of the rate.", "x-ui": {"group": "Limits", "order": 31, "unit": "ms", "advanced": true}},
    "firewallPriority": {"type": "integer", "default": -10, "minimum": -400, "maximum": 400, "title": "Firewall chain priority",
      "description": "nftables priority of Kild's filter chains; lower runs earlier than other firewalls' chains.", "x-ui": {"group": "Host", "order": 40, "advanced": true}},
    "commandTimeoutMillis": {"type": "integer", "default": 15000, "minimum": 1000, "maximum": 300000, "title": "Host command timeout", "x-ui": {"group": "Host", "order": 41, "unit": "ms", "advanced": true}},
    "minIntervalMillis": {"type": "integer", "default": 250, "minimum": 50, "maximum": 60000, "title": "Fastest traffic sample",
      "description": "Counters are read from the kernel at most this often, however many watchers there are.", "x-ui": {"group": "Limits", "order": 32, "unit": "ms", "advanced": true}},
    "manageSysctls": {"type": "boolean", "default": true, "title": "Turn on IP forwarding",
      "description": "Set net.ipv4.ip_forward=1 when it is off. Without it workloads have no internet access.", "x-ui": {"group": "Host", "order": 42, "advanced": true}},
    "unprivilegedPortStart": {"type": "integer", "default": 0, "minimum": -1, "maximum": 65535, "title": "Lowest port any workload user may listen on",
      "description": "net.ipv4.ip_unprivileged_port_start inside each workload's own network namespace. 0 (Docker's default) lets images like nginx listen on port 80 without root on the host: workloads run in a user namespace, so they have no say over a namespace the host owns. -1 keeps the kernel's 1024.", "x-ui": {"group": "Host", "order": 43, "advanced": true}},
    "egressTableBase": {"type": "integer", "default": 7300, "minimum": 256, "maximum": 2147483000, "title": "Egress routing tables from",
      "description": "Each egress path (e/gateway) gets its own routing table, numbered from here. Pick a range no other software on the host uses (check with: ip rule show).", "x-ui": {"group": "Egress paths", "order": 50, "advanced": true}},
    "egressMarkBase": {"type": "integer", "default": 19216, "minimum": 1, "maximum": 2147483000, "title": "Egress firewall marks from",
      "description": "Packets of a project bound to an egress path carry a firewall mark numbered from here (0x4b10). Pick a range other firewalls on the host do not use.", "x-ui": {"group": "Egress paths", "order": 51, "advanced": true}},
    "egressRulePriority": {"type": "integer", "default": 7300, "minimum": 1, "maximum": 32765, "title": "Egress ip rule priority",
      "description": "Priority of the ip rules that send marked packets to their path's table; lower than main's 32766.", "x-ui": {"group": "Egress paths", "order": 52, "advanced": true}},
    "egressDnsMinTtlSeconds": {"type": "integer", "default": 60, "minimum": 1, "maximum": 86400, "title": "Allow-list: shortest address lifetime",
      "description": "An address an allowed name resolved to stays allowed at least this long, even if the DNS answer's TTL is shorter (clients often reuse addresses past the TTL).", "x-ui": {"group": "Egress paths", "order": 53, "unit": "s", "advanced": true}},
    "egressDnsMaxTtlSeconds": {"type": "integer", "default": 3600, "minimum": 1, "maximum": 604800, "title": "Allow-list: longest address lifetime",
      "description": "An address learned from DNS is forgotten after this long at most, so an allow-list follows a name that moves.", "x-ui": {"group": "Egress paths", "order": 54, "unit": "s", "advanced": true}},
    "egressGrantMaxAddresses": {"type": "integer", "default": 1024, "minimum": 16, "maximum": 65536, "title": "Allowed host: most addresses",
      "description": "A host that a person allowed for one coding task opens at most this many addresses at a time, counted for all such hosts of a sandbox. Further ones stay shut until older ones run out.", "x-ui": {"group": "Egress paths", "order": 55, "advanced": true}},
    "egressProbeMaxBytes": {"type": "integer", "default": 4096, "minimum": 64, "maximum": 1048576, "title": "Address check: body kept",
      "description": "How much of the check URL's answer is returned.", "x-ui": {"group": "Egress paths", "order": 56, "advanced": true}},
    "connectMtu": {"type": "integer", "default": 1420, "minimum": 1280, "maximum": 9000, "title": "kild connect tunnel MTU",
      "description": "MTU of the WireGuard interface laptops join with kild connect. 1420 is wg-quick's default: a 1500 link minus WireGuard's 80 bytes. Lower it when connections stall behind PPPoE or another tunnel.", "x-ui": {"group": "kild connect", "order": 60, "advanced": true}}
  }
}`)

// New is the Factory, with the host's data plane.
func New(env *sdk.Env) (*sdk.Plugin, error) { return newWith(env, newDataplane()) }

func newNetwork(env *sdk.Env, dp dataplane) (*network, error) {
	n := &network{env: env, dp: dp, mesh: meshState{live: map[string]*meshPeer{}, wake: make(chan struct{}, 1)}, nets: map[string]*netState{}, atts: map[string]*attState{}, paths: map[string]int{}, applied: map[string]pathSpec{}, pathWG: map[string]*networkv1.WireGuardPath{}, hosts: map[string][]*networkv1.EgressPath{}, stop: make(chan struct{})}
	if err := n.load(); err != nil {
		return n, err
	}
	return n, n.loadMesh()
}

func newWith(env *sdk.Env, dp dataplane) (*sdk.Plugin, error) {
	n, err := newNetwork(env, dp)
	if err != nil {
		return nil, err
	}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "network", Version: "0.1.0", DisplayName: "Bridge network", Icon: "network",
			Description:    "One Linux bridge per environment, a namespace per workload, internal DNS, isolation, egress, limits and per-wire traffic counters.",
			DocsURL:        "https://github.com/oxums/kild/blob/master/docs/06-networking.md",
			Contracts:      map[string][]string{"network": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
			Provides:     []string{"netns", "ipv4", "ipv6", "dns", "traffic-counters", "limits", "egress.direct", "egress.allowlist", "egress.paths"},
			Requirements: []require.Requirement{hostreq.IPRoute, hostreq.NFTables, hostreq.WireGuard},
		},
		Configure: n.configure,
		Validate:  n.validateConfig,
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(networkv1connect.NewNetworkServiceHandler(n, opts...))
		},
		Health: n.health,
		Close:  n.close,
	}, nil
}

type netState struct {
	nw        *networkv1.Network
	index     int         // names its bridge; also its range when the component picked that itself
	old       []rangePair // ranges it had before, while workloads still use them (ranges.go)
	resolvers []*resolver
	connect   *networkv1.SetConnectRequest  // kild connect's tunnel (connect.go); nil: none
	connectUp bool                          // connect was applied to the host in this run
	services  *networkv1.SetServicesRequest // node services (services.go); nil: none
}

type attState struct {
	a       *networkv1.Attachment
	seq     int
	cut     uint8               // counts the changes that took away what it may reach while attached, 1 to 255; 0: none (renderEgressCut)
	names   map[ledTo]time.Time // where names on its list led it, and until when that is open (learn); of this run only
	granted map[ledTo]time.Time // the same for names that a person granted
}

type network struct {
	networkv1connect.UnimplementedNetworkServiceHandler
	env *sdk.Env
	dp  dataplane
	cfg sdk.Config[Config]

	mu       sync.Mutex
	nets     map[string]*netState // by spec id
	atts     map[string]*attState // by attachment id
	nextSeq  int
	paths    map[string]int                      // egress path id → index (device, table, mark); egress.go
	applied  map[string]pathSpec                 // egress path id → what it was brought up with (this run)
	pathWG   map[string]*networkv1.WireGuardPath // egress path id → its newest content
	hosts    map[string][]*networkv1.EgressPath  // holder → its host paths (hostpaths.go)
	prefix   string                              // the prefix the saved state was built with
	rules    *ownRules                           // what the workloads run under, also from before a restart; nil: not known
	denied   []netip.Prefix                      // what the loaded rules deny, without the node's exceptions (learn)
	writes   sync.WaitGroup                      // addresses being opened right now (learn); begun and waited for under mu
	broken   error                               // last reconcile failure, reported by Health
	counters countersCache
	mesh     meshState // the private network between nodes (mesh.go)
	stop     chan struct{}
	stopOnce sync.Once
}

// ownRules are the machine's own say in what workloads reach.
type ownRules struct {
	Egress bool     `json:"egress"`
	Deny   []string `json:"deny,omitempty"`
	Allow  []string `json:"allow,omitempty"`
}

var prefixRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,8}$`)

func (n *network) validateConfig(_ context.Context, raw json.RawMessage, _ bool) *componentv1.Diagnostics {
	d := &componentv1.Diagnostics{}
	c, err := sdk.Decode[Config](raw)
	if err != nil {
		d.Errors = append(d.Errors, &componentv1.FieldError{Message: err.Error(), Code: "type"})
		return d
	}
	bad := func(path, msg string) {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: path, Code: "format", Message: msg})
	}
	if !prefixRE.MatchString(c.NamePrefix) {
		bad("/namePrefix", "use 1–9 lowercase letters, digits or dashes, starting with a letter, like kild-")
	}
	if p, err := netip.ParsePrefix(c.IPv4Pool); err != nil || !p.Addr().Is4() || p.Bits() > 24 {
		bad("/ipv4Pool", "want an IPv4 prefix of /24 or wider, like 10.89.0.0/16")
	}
	if p, err := netip.ParsePrefix(c.IPv6Prefix); err != nil || !p.Addr().Is6() || p.Addr().Is4In6() || p.Bits() > 48 {
		bad("/ipv6Prefix", "want an IPv6 prefix of /48 or wider, like fd6b:696c:6400::/48")
	}
	if _, err := direct.NewPolicy(true, nil, c.EgressDeny, c.EgressAllow); err != nil {
		bad("/egressDeny", err.Error())
	}
	for i, u := range c.DNSUpstreams {
		if _, err := netip.ParseAddrPort(u); err != nil {
			bad(fmt.Sprintf("/dnsUpstreams/%d", i), fmt.Sprintf("%q is not ip:port, like 1.1.1.1:53 or [2606:4700:4700::1111]:53", u))
		}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.prefix != "" && c.NamePrefix != n.prefix && len(n.nets) > 0 {
		bad("/namePrefix", fmt.Sprintf("the prefix cannot change while %d networks exist (they are named %q…); delete the networks first, or keep the prefix", len(n.nets), n.prefix))
	}
	return d
}

func (n *network) configure(ctx context.Context, raw json.RawMessage) error {
	c, err := sdk.Decode[Config](raw)
	if err != nil {
		return err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.prefix != "" && c.NamePrefix != n.prefix && len(n.nets) > 0 {
		return fmt.Errorf("namePrefix cannot change from %q to %q while %d networks exist: delete them first, or set namePrefix back to %q", n.prefix, c.NamePrefix, len(n.nets), n.prefix)
	}
	own := &ownRules{c.Egress, c.EgressDeny, c.EgressAllow}
	if was := n.rules; was != nil && (was.Egress && !own.Egress || lost(own.Deny, was.Deny) || lost(was.Allow, own.Allow)) {
		for _, as := range n.atts {
			as.cut = as.cut%255 + 1
		}
	}
	if _, err := n.cfg.Set(raw); err != nil {
		return err
	}
	n.prefix, n.rules = c.NamePrefix, own
	n.broken = n.reconcile(ctx)
	if n.broken != nil {
		return n.broken
	}
	n.env.Logger.Info("configured", "networks", len(n.nets), "attachments", len(n.atts), "prefix", c.NamePrefix)
	return nil
}

func (n *network) health(context.Context) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.broken
}

func (n *network) close() {
	n.stopOnce.Do(func() { close(n.stop) })
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, ns := range n.nets {
		ns.stopResolvers()
	}
}

func (ns *netState) stopResolvers() {
	for _, r := range ns.resolvers {
		r.close()
	}
	ns.resolvers = nil
}

// ---- names ----

func (n *network) bridgeName(index int) string {
	return n.prefix + "b" + strconv.FormatInt(int64(index), 36)
}
func (n *network) vethName(seq int) string { return n.prefix + "v" + strconv.FormatInt(int64(seq), 36) }
func (n *network) nsName(seq int) string   { return n.prefix + "w" + strconv.FormatInt(int64(seq), 36) }
func (n *network) table() string           { return n.prefix + "bridge" }

func checkIfname(name string) error {
	if len(name) > 15 {
		return fmt.Errorf("interface name %q is longer than Linux allows (15): use a shorter namePrefix", name)
	}
	return nil
}

// ---- persistence ----

type savedNet struct {
	Network  json.RawMessage `json:"network"`
	Index    int             `json:"index"`
	Old      []rangePair     `json:"old,omitempty"`      // ranges.go
	Connect  json.RawMessage `json:"connect,omitempty"`  // SetConnectRequest (connect.go)
	Services json.RawMessage `json:"services,omitempty"` // SetServicesRequest (services.go)
}

type savedAtt struct {
	Attachment json.RawMessage `json:"attachment"`
	Seq        int             `json:"seq"`
	Cut        uint8           `json:"cut,omitempty"`
}

type persisted struct {
	Prefix      string         `json:"prefix"`
	NextSeq     int            `json:"nextSeq"`
	Networks    []savedNet     `json:"networks"`
	Attachments []savedAtt     `json:"attachments"`
	Paths       map[string]int `json:"paths,omitempty"` // egress path id → index (D89)
	Rules       *ownRules      `json:"rules,omitempty"`
	// hostpaths.go
	HostPaths   []json.RawMessage          `json:"hostPaths,omitempty"`   // SetHostPathsRequest per holder (D341)
	PathConfigs map[string]json.RawMessage `json:"pathConfigs,omitempty"` // egress path id → its newest WireGuardPath
}

func (n *network) statePath() string {
	if n.env.StateDir == "" {
		return ""
	}
	return filepath.Join(n.env.StateDir, "bridge.json")
}

func (n *network) load() error {
	path := n.statePath()
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var p persisted
	if err := json.Unmarshal(data, &p); err != nil {
		return fmt.Errorf("the saved network state %s is damaged (%w): restore it from a backup, or move it away to start empty (every bridge and namespace with the prefix is then removed)", path, err)
	}
	n.prefix, n.nextSeq, n.rules = p.Prefix, p.NextSeq, p.Rules
	for id, i := range p.Paths {
		n.paths[id] = i
	}
	for _, s := range p.Networks {
		nw := &networkv1.Network{}
		if err := protojson.Unmarshal(s.Network, nw); err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		ns := &netState{nw: nw, index: s.Index, old: s.Old}
		if len(s.Connect) > 0 {
			ns.connect = &networkv1.SetConnectRequest{}
			if err := protojson.Unmarshal(s.Connect, ns.connect); err != nil {
				return fmt.Errorf("read %s: %w", path, err)
			}
		}
		if len(s.Services) > 0 {
			ns.services = &networkv1.SetServicesRequest{}
			if err := protojson.Unmarshal(s.Services, ns.services); err != nil {
				return fmt.Errorf("read %s: %w", path, err)
			}
		}
		n.nets[nw.Spec.GetId()] = ns
	}
	for _, s := range p.Attachments {
		a := &networkv1.Attachment{}
		if err := protojson.Unmarshal(s.Attachment, a); err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		n.atts[a.Id] = &attState{a: a, seq: s.Seq, cut: s.Cut}
	}
	if err := n.loadHostPaths(p); err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	n.env.Logger.Info("recovered", "networks", len(n.nets), "attachments", len(n.atts))
	return nil
}

// save writes the state atomically. Callers hold n.mu.
func (n *network) save() error {
	path := n.statePath()
	if path == "" {
		return nil
	}
	p := persisted{Prefix: n.prefix, NextSeq: n.nextSeq, Paths: n.paths, Rules: n.rules}
	for _, ns := range n.sortedNets() {
		raw, _ := protojson.Marshal(ns.nw)
		sn := savedNet{Network: raw, Index: ns.index, Old: ns.old}
		if ns.connect != nil {
			sn.Connect, _ = protojson.Marshal(ns.connect)
		}
		if ns.services != nil {
			sn.Services, _ = protojson.Marshal(ns.services)
		}
		p.Networks = append(p.Networks, sn)
	}
	for _, as := range n.sortedAtts("") {
		raw, _ := protojson.Marshal(as.a)
		p.Attachments = append(p.Attachments, savedAtt{Attachment: raw, Seq: as.seq, Cut: as.cut})
	}
	n.saveHostPaths(&p)
	data, _ := json.Marshal(p)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("save network state: %w (is the disk full or read-only?)", err)
	}
	return state.Rename(tmp, path)
}

func (n *network) sortedNets() []*netState {
	out := make([]*netState, 0, len(n.nets))
	for _, ns := range n.nets {
		out = append(out, ns)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].nw.Spec.GetId() < out[j].nw.Spec.GetId() })
	return out
}

func (n *network) sortedAtts(networkID string) []*attState {
	out := make([]*attState, 0, len(n.atts))
	for _, as := range n.atts {
		if networkID == "" || as.a.NetworkId == networkID {
			out = append(out, as)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].a.Id < out[j].a.Id })
	return out
}

func clone[T proto.Message](m T) T { return proto.Clone(m).(T) }

// ---- addresses ----

func (n *network) pools() (netip.Prefix, netip.Prefix, error) {
	c := n.cfg.Get()
	v4, err := netip.ParsePrefix(c.IPv4Pool)
	if err != nil || !v4.Addr().Is4() || v4.Bits() > 24 {
		return v4, netip.Prefix{}, fmt.Errorf("ipv4Pool %q is not an IPv4 prefix of /24 or wider: fix it in the component's settings", c.IPv4Pool)
	}
	v6, err := netip.ParsePrefix(c.IPv6Prefix)
	if err != nil || !v6.Addr().Is6() || v6.Bits() > 48 {
		return v4, v6, fmt.Errorf("ipv6Prefix %q is not an IPv6 prefix of /48 or wider: fix it in the component's settings", c.IPv6Prefix)
	}
	return v4.Masked(), v6.Masked(), nil
}

func v4add(a netip.Addr, off uint32) netip.Addr {
	b := a.As4()
	x := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	x += off
	return netip.AddrFrom4([4]byte{byte(x >> 24), byte(x >> 16), byte(x >> 8), byte(x)})
}

// subnet returns the i-th /24 of the pool and the i-th /64 of the IPv6 prefix.
func subnet(v4, v6 netip.Prefix, i int) (netip.Prefix, netip.Prefix) {
	p4 := netip.PrefixFrom(v4add(v4.Addr(), uint32(i)<<8), 24)
	if !v6.IsValid() {
		return p4, netip.Prefix{}
	}
	b := v6.Addr().As16()
	b[6], b[7] = byte(i>>8), byte(i)
	return p4, netip.PrefixFrom(netip.AddrFrom16(b), 64)
}

// host returns host number h inside a /24 or /64.
func host(p netip.Prefix, h int) netip.Addr {
	if p.Addr().Is4() {
		return v4add(p.Addr(), uint32(h))
	}
	b := p.Addr().As16()
	b[14], b[15] = byte(h>>8), byte(h)
	return netip.AddrFrom16(b)
}

// freeIndex is the lowest number no network's bridge is named with. Callers hold n.mu.
func (n *network) freeIndex() int {
	used := map[int]bool{}
	for _, ns := range n.nets {
		used[ns.index] = true
	}
	i := 0
	for used[i] {
		i++
	}
	return i
}

// allocate picks the lowest free subnet index that overlaps nothing on the
// host (Docker, VPNs, the LAN). Callers hold n.mu.
func (n *network) allocate(v4 netip.Prefix, avoid []netip.Prefix) (int, error) {
	used := map[int]bool{}
	for _, ns := range n.nets {
		used[ns.index] = true
	}
	avoid = append(slices.Clone(avoid), n.takenRanges(nil)...) // the core may have given them out in any order
	count := 1 << (24 - v4.Bits())
	skipped := 0
	for i := 0; i < count; i++ {
		if used[i] {
			continue
		}
		p4, _ := subnet(v4, netip.Prefix{}, i)
		if overlapsAny(p4, avoid) {
			skipped++
			continue
		}
		return i, nil
	}
	return 0, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("the IPv4 pool %s has no free /24 left (%d in use by Kild, %d overlap networks already on the host): widen ipv4Pool in the net/bridge settings, or delete unused environments", v4, len(used), skipped))
}

func overlapsAny(p netip.Prefix, list []netip.Prefix) bool {
	for _, q := range list {
		if p.Overlaps(q) {
			return true
		}
	}
	return false
}

func validateSpec(s *networkv1.NetworkSpec) *componentv1.Diagnostics {
	d := &componentv1.Diagnostics{}
	if s.GetId() == "" {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/id", Code: "required", Message: "network id is required"})
	}
	if s.GetEnvironmentId() == "" {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/environmentId", Code: "required", Message: "environment id is required"})
	}
	if s != nil && !s.Ipv4 && !s.Ipv6 {
		d.Warnings = append(d.Warnings, &componentv1.FieldError{Path: "/ipv4", Code: "no-addresses", Message: "neither IPv4 nor IPv6 is enabled: workloads get IPv4 only"})
	}
	return d
}

// ---- reconcile: make the host match the saved state ----

// reconcile removes kernel objects with our prefix that the state does not
// know, rebuilds every network and attachment, reloads the firewall and
// (re)starts the resolvers. Every step is idempotent. Callers hold n.mu.
func (n *network) reconcile(ctx context.Context) error {
	c := n.cfg.Get()
	if err := n.dp.preflight(ctx, c); err != nil {
		return err
	}
	keepLinks, keepNS := map[string]bool{}, map[string]bool{}
	for _, ns := range n.nets {
		keepLinks[n.bridgeName(ns.index)] = true
		if ns.connect != nil {
			keepLinks[n.connectDev(ns.index)] = true
		}
	}
	for _, as := range n.atts {
		keepLinks[n.vethName(as.seq)] = true
		keepNS[n.nsName(as.seq)] = true
	}
	for _, i := range n.paths {
		keepLinks[n.pathDev(i)] = true
	}
	if n.mesh.wanted().GetEnabled() {
		keepLinks[n.meshDev()] = true
	}
	if err := n.dp.sweep(ctx, n.prefix, keepLinks, keepNS); err != nil {
		return err
	}
	for _, ns := range n.sortedNets() {
		if err := n.ensureNet(ctx, ns); err != nil {
			return err
		}
	}
	for _, as := range n.sortedAtts("") {
		ns := n.nets[as.a.NetworkId]
		if ns == nil {
			delete(n.atts, as.a.Id) // its network is gone: nothing to attach to
			continue
		}
		if err := n.ensureAtt(ctx, ns, as); err != nil {
			return err
		}
	}
	for _, ns := range n.nets {
		n.dropUnused(ctx, ns)
	}
	if err := n.syncPaths(ctx); err != nil {
		return err
	}
	n.raiseHostPaths(ctx)
	for _, ns := range n.sortedNets() {
		if ns.connect == nil {
			continue
		}
		// A tunnel that cannot come up must not take the environments' networking down with it.
		if err := n.ensureConnect(ctx, ns); err != nil {
			n.env.Logger.Warn("kild connect's tunnel interface did not come back", "network", ns.nw.Spec.GetId(), "device", n.connectDev(ns.index), "err", err)
		}
	}
	if err := n.syncMesh(ctx); err != nil {
		return err
	}
	return n.save()
}

func (n *network) ensureNet(ctx context.Context, ns *netState) error {
	c := n.cfg.Get()
	name := n.bridgeName(ns.index)
	if err := checkIfname(name); err != nil {
		return err
	}
	if err := n.dp.ensureBridge(ctx, name, ns.gateways(), c.MTU); err != nil {
		return err
	}
	return n.ensureResolvers(ns)
}

func (n *network) ensureAtt(ctx context.Context, ns *netState, as *attState) error {
	veth := n.vethName(as.seq)
	if err := checkIfname(veth); err != nil {
		return err
	}
	var ip4, ip6 netip.Prefix
	gw4, gw6 := ns.gatewayFor(as.a.Ipv4), ns.gatewayFor(as.a.Ipv6)
	if a, err := netip.ParseAddr(as.a.Ipv4); err == nil {
		ip4 = netip.PrefixFrom(a, gw4.Bits())
	}
	if a, err := netip.ParseAddr(as.a.Ipv6); err == nil {
		ip6 = netip.PrefixFrom(a, gw6.Bits())
	}
	path, err := n.dp.ensureWorkload(ctx, workloadSpec{NS: n.nsName(as.seq), Veth: veth, Bridge: n.bridgeName(ns.index),
		IP4: ip4, IP6: ip6, GW4: gw4.Addr(), GW6: gw6.Addr(), Reach6: n.inside6(ns), MTU: n.workloadMTU(), UnprivPortStart: n.cfg.Get().UnprivPortStart})
	if err != nil {
		return err
	}
	as.a.NetnsPath = path
	return nil
}

// lookup answers a name in one network: its workloads here, then those on
// other nodes (mesh.go), else a node service, else who has it as "name?".
func (n *network) lookup(networkID, alias string) answer {
	n.mu.Lock()
	defer n.mu.Unlock()
	out, known := n.workloads(networkID, alias)
	if out.found {
		return out
	}
	if gw, ok := n.serviceAddr(networkID, alias); ok { // a workload's own name wins over a node service's
		return answer{v4: []netip.Addr{gw}, found: true}
	}
	if !known { // one that is known and out of reach has no stand-in
		out, _ = n.workloads(networkID, alias+"?")
	}
	return out
}

// workloads are those with an alias, here and on other nodes. known: some node has one, also when it is out of reach. Callers hold n.mu.
func (n *network) workloads(networkID, alias string) (out answer, known bool) {
	here := false
	for _, as := range n.atts {
		if as.a.NetworkId != networkID {
			continue
		}
		for _, al := range as.a.Aliases {
			if al != alias {
				continue
			}
			out.found, here = true, here || as.a.PreferLocal
			for _, a := range addrsOf(as.a) {
				out.add(a)
			}
		}
	}
	known = out.found
	if !here {
		known = n.remoteNames(networkID, alias, &out) || known
	}
	return out, known
}

func (n *network) upstreams() []string {
	c := n.cfg.Get()
	if len(c.DNSUpstreams) > 0 {
		return c.DNSUpstreams
	}
	data, err := os.ReadFile(c.ResolvConf)
	if err != nil {
		return nil
	}
	return systemUpstreams(string(data))
}

// applyRules renders and loads the firewall. Callers hold n.mu.
func (n *network) applyRules(ctx context.Context) error {
	c := n.cfg.Get()
	hostPfx, err := n.dp.hostPrefixes(ctx, n.prefix)
	if err != nil {
		return err
	}
	pol, err := direct.NewPolicy(c.Egress, hostPfx, c.EgressDeny, c.EgressAllow)
	if err != nil {
		return err
	}
	n.denied = pol.Deny
	in := ruleInput{Table: n.table(), BridgeGlob: n.prefix + "b*", Egress: pol, SetSize: c.CounterSetSize,
		BurstMillis: c.LimitBurstMillis, Priority: c.FirewallPriority}
	for _, p := range c.HostPorts {
		in.HostPorts = append(in.HostPorts, uint16(p))
	}
	for _, ns := range n.sortedNets() {
		rn := ruleNet{Bridge: n.bridgeName(ns.index), GW4: ns.nw.GatewayIpv4, GW6: ns.nw.GatewayIpv6}
		for _, o := range ns.gateways() {
			if a := o.Addr().String(); a != rn.GW4 && a != rn.GW6 {
				rn.OldGWs = append(rn.OldGWs, o.Addr())
			}
		}
		for _, from := range ns.nw.Spec.GetReachableFrom() {
			if o := n.nets[from]; o != nil && o != ns {
				rn.ReachFrom = append(rn.ReachFrom, n.bridgeName(o.index))
			}
		}
		for _, s := range ns.services.GetServices() {
			rn.Services = append(rn.Services, [2]uint32{s.Port, s.TargetPort})
		}
		in.Nets = append(in.Nets, rn)
		for _, p := range ns.ranges() {
			if p.Addr().Is4() {
				in.CIDRs4 = append(in.CIDRs4, p.String())
			} else {
				in.CIDRs6 = append(in.CIDRs6, p.String())
			}
		}
	}
	in.Mesh = n.ruleMesh()
	for _, as := range n.sortedAtts("") {
		ns := n.nets[as.a.NetworkId]
		if ns == nil {
			continue
		}
		l := as.a.GetLimits()
		ra := ruleAtt{Bridge: n.bridgeName(ns.index), IP4: as.a.Ipv4, IP6: as.a.Ipv6, GW4: gwString(ns.gatewayFor(as.a.Ipv4)), GW6: gwString(ns.gatewayFor(as.a.Ipv6)),
			In: l.GetIngressBps(), Out: l.GetEgressBps(), Blocked: l.GetBlocked()}
		ra.Cut = as.cut
		n.egressRule(&ra, as.a.GetEgress())
		in.Atts = append(in.Atts, ra)
	}
	for _, ns := range n.sortedNets() {
		if ns.connect == nil {
			continue
		}
		pool, err := netip.ParsePrefix(ns.connect.Address)
		if err != nil {
			continue
		}
		in.Connect = append(in.Connect, ruleConnect{Dev: n.connectDev(ns.index), Bridge: n.bridgeName(ns.index), Pool: pool.Masked().String(), GW4: ns.nw.GatewayIpv4})
	}
	return n.dp.applyRules(ctx, n.table(), render(in))
}

func gwString(p netip.Prefix) string {
	if !p.IsValid() {
		return ""
	}
	return p.Addr().String()
}

// ---- service ----

func (n *network) GetCapabilities(context.Context, *connect.Request[networkv1.GetCapabilitiesRequest]) (*connect.Response[networkv1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&networkv1.GetCapabilitiesResponse{Capabilities: &networkv1.Capabilities{
		Ipv4: true, Ipv6: true, Dns: true, TrafficCounters: n.dp.countsBridgedTraffic(), CrossEnvironment: true, Limits: true,
		EgressAllowlist: true, EgressGrants: true, EgressPaths: true, EgressCounters: n.dp.countsBridgedTraffic(), Probe: true, Connect: true, Services: true, HostPaths: true, Mesh: true, CoreRanges: true,
		AttachmentKinds: []networkv1.AttachmentKind{networkv1.AttachmentKind_ATTACHMENT_KIND_NETNS},
	}}), nil
}

func (n *network) Validate(_ context.Context, req *connect.Request[networkv1.ValidateRequest]) (*connect.Response[networkv1.ValidateResponse], error) {
	return connect.NewResponse(&networkv1.ValidateResponse{Diagnostics: validateSpec(req.Msg.Spec)}), nil
}

func invalid(d *componentv1.Diagnostics) error {
	return connect.NewError(connect.CodeInvalidArgument, errors.New(d.Errors[0].Path+": "+d.Errors[0].Message))
}

func internal(err error) error {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return err
	}
	return connect.NewError(connect.CodeInternal, err)
}

func (n *network) EnsureNetwork(ctx context.Context, req *connect.Request[networkv1.EnsureNetworkRequest]) (*connect.Response[networkv1.EnsureNetworkResponse], error) {
	spec := req.Msg.Spec
	if d := validateSpec(spec); len(d.Errors) > 0 {
		return nil, invalid(d)
	}
	v4, v6, err := n.pools()
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.broken != nil {
		return nil, connect.NewError(connect.CodeUnavailable, n.broken)
	}
	ranges, err := n.assigned(spec)
	if err != nil {
		return nil, err
	}
	ns, existed := n.nets[spec.Id]
	switch {
	case !existed && ranges.V4 != "":
		ns = &netState{nw: &networkv1.Network{}, index: n.freeIndex()}
	case !existed:
		avoid, err := n.dp.hostPrefixes(ctx, n.prefix)
		if err != nil {
			return nil, internal(err)
		}
		i, err := n.allocate(v4, avoid)
		if err != nil {
			return nil, err
		}
		p4, p6 := subnet(v4, v6, i)
		nw := &networkv1.Network{Ipv4Cidr: p4.String(), GatewayIpv4: host(p4, 1).String()}
		if spec.Ipv6 && n.dp.hasIPv6() {
			nw.Ipv6Cidr, nw.GatewayIpv6 = p6.String(), host(p6, 1).String()
		}
		ns = &netState{nw: nw, index: i}
	}
	if err := n.checkRanges(ctx, ns, ranges); err != nil {
		return nil, err
	}
	old, oldRanges := clone(ns.nw), slices.Clone(ns.old)
	moved := ns.move(ranges) && existed
	ns.nw.Spec = clone(spec)
	ns.nw.Dns = ns.nw.GatewayIpv4
	if moved {
		if err := n.ensureNet(ctx, ns); err != nil { // the old range is still up, so nothing is lost by going back
			ns.nw, ns.old = old, oldRanges
			return nil, internal(err)
		}
		n.env.Logger.Info("network given a new range; workloads move to it as they are replaced", "id", spec.Id, "from", old.Ipv4Cidr, "to", ns.nw.Ipv4Cidr, "ipv6", ns.nw.Ipv6Cidr)
	}
	if !existed {
		if err := n.ensureNet(ctx, ns); err != nil {
			ns.stopResolvers()
			_ = n.dp.deleteLink(ctx, n.bridgeName(ns.index))
			return nil, internal(err)
		}
		n.nets[spec.Id] = ns
		n.env.Logger.Info("network created", "id", spec.Id, "bridge", n.bridgeName(ns.index), "ipv4", ns.nw.Ipv4Cidr)
	}
	if err := n.applyRules(ctx); err != nil {
		if !existed {
			ns.stopResolvers()
			delete(n.nets, spec.Id)
			_ = n.dp.deleteLink(ctx, n.bridgeName(ns.index))
		} else {
			ns.nw, ns.old = old, oldRanges
		}
		return nil, internal(err)
	}
	if moved {
		n.dropUnused(ctx, ns)
	}
	if err := n.save(); err != nil {
		return nil, internal(err)
	}
	return connect.NewResponse(&networkv1.EnsureNetworkResponse{Network: clone(ns.nw)}), nil
}

func (n *network) DeleteNetwork(ctx context.Context, req *connect.Request[networkv1.DeleteNetworkRequest]) (*connect.Response[networkv1.DeleteNetworkResponse], error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	ns, ok := n.nets[req.Msg.Id]
	if !ok {
		return connect.NewResponse(&networkv1.DeleteNetworkResponse{}), nil // already gone: idempotent
	}
	if att := n.sortedAtts(req.Msg.Id); len(att) > 0 {
		if !req.Msg.Force {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("network %s still has %d attachments; detach them first or delete with force", req.Msg.Id, len(att)))
		}
		for _, as := range att {
			if err := n.removeAtt(ctx, as); err != nil {
				return nil, internal(err)
			}
		}
	}
	ns.stopResolvers()
	if ns.connect != nil {
		if err := n.dp.deleteLink(ctx, n.connectDev(ns.index)); err != nil {
			return nil, internal(err)
		}
	}
	if err := n.dp.deleteLink(ctx, n.bridgeName(ns.index)); err != nil {
		return nil, internal(err)
	}
	delete(n.nets, req.Msg.Id)
	if err := n.applyRules(ctx); err != nil {
		return nil, internal(err)
	}
	if err := n.save(); err != nil {
		return nil, internal(err)
	}
	n.env.Logger.Info("network deleted", "id", req.Msg.Id)
	return connect.NewResponse(&networkv1.DeleteNetworkResponse{}), nil
}

func (n *network) ListNetworks(context.Context, *connect.Request[networkv1.ListNetworksRequest]) (*connect.Response[networkv1.ListNetworksResponse], error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := &networkv1.ListNetworksResponse{}
	for _, ns := range n.sortedNets() {
		out.Networks = append(out.Networks, clone(ns.nw))
	}
	return connect.NewResponse(out), nil
}

func (n *network) Attach(ctx context.Context, req *connect.Request[networkv1.AttachRequest]) (*connect.Response[networkv1.AttachResponse], error) {
	r := req.Msg
	if r.WorkloadId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("/workloadId: workload id is required"))
	}
	switch r.Kind {
	case networkv1.AttachmentKind_ATTACHMENT_KIND_UNSPECIFIED, networkv1.AttachmentKind_ATTACHMENT_KIND_NETNS:
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("/kind: net/bridge prepares network namespaces only; %s attachments arrive with the microVM backends (P3)", r.Kind))
	}
	if len(r.HostPorts) > 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("/hostPorts: net/bridge does not publish host ports; expose a port through the router instead (a TCP proxy in the service's Networking settings)"))
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.broken != nil {
		return nil, connect.NewError(connect.CodeUnavailable, n.broken)
	}
	ns, ok := n.nets[r.NetworkId]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no network %q: call EnsureNetwork first", r.NetworkId))
	}
	var as *attState
	used := map[string]bool{}
	for _, x := range n.sortedAtts(r.NetworkId) {
		if x.a.WorkloadId == r.WorkloadId {
			as = x
		}
		used[x.a.Ipv4] = true
	}
	created := as == nil
	if created {
		p4 := netip.MustParsePrefix(ns.nw.Ipv4Cidr)
		h := 2
		for ; h < 255 && used[host(p4, h).String()]; h++ {
		}
		if h == 255 {
			return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("network %s is full (253 workloads): remove unused replicas or split the environment", r.NetworkId))
		}
		a := &networkv1.Attachment{Id: fmt.Sprintf("att-%d", n.nextSeq), NetworkId: r.NetworkId, WorkloadId: r.WorkloadId,
			Kind: networkv1.AttachmentKind_ATTACHMENT_KIND_NETNS, Ipv4: host(p4, h).String()}
		if ns.nw.Ipv6Cidr != "" {
			a.Ipv6 = host(netip.MustParsePrefix(ns.nw.Ipv6Cidr), h).String()
		}
		as = &attState{a: a, seq: n.nextSeq}
	}
	if err := checkEgressPolicy(r.GetEgress()); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	old := clone(as.a)
	less := created || narrows(old.Egress, r.Egress)
	if less && !created {
		as.cut = as.cut%255 + 1
	}
	as.a.Aliases, as.a.Limits, as.a.Egress = append([]string(nil), r.Aliases...), clone(r.GetLimits()), clone(r.GetEgress())
	as.a.PreferLocal = r.PreferLocal
	undoPaths := n.notePaths([]*networkv1.EgressPath{old.GetEgress().GetPath()}, []*networkv1.EgressPath{as.a.GetEgress().GetPath()})
	fail := func(err error) error {
		undoPaths()
		if created {
			_ = n.dp.deleteWorkload(ctx, n.nsName(as.seq), n.vethName(as.seq))
			delete(n.atts, as.a.Id)
		} else {
			as.a = old // and not cut: the rules may have loaded all the same, and what opened under them carries that number
		}
		return internal(err)
	}
	if err := n.ensureAtt(ctx, ns, as); err != nil {
		return nil, fail(err)
	}
	if created {
		n.atts[as.a.Id] = as
		n.nextSeq++
	}
	if err := n.raisePaths(ctx, n.workloadPaths()); err != nil {
		return nil, fail(err)
	}
	if less && as.a.GetEgress().GetAllowlist() { // before the rules, which look at every open connection again
		if err := n.forget(ctx, as); err != nil {
			return nil, fail(err)
		}
	}
	if err := n.applyRules(ctx); err != nil {
		return nil, fail(err)
	}
	n.dropPaths(ctx) // after the rules: no packet is marked for a path that is going
	if err := n.save(); err != nil {
		return nil, internal(err)
	}
	out := clone(as.a)
	n.fillCounters(ctx, out)
	return connect.NewResponse(&networkv1.AttachResponse{Attachment: out}), nil
}

// removeAtt tears down one attachment and forgets its counters. Callers hold n.mu.
func (n *network) removeAtt(ctx context.Context, as *attState) error {
	if err := n.dp.deleteWorkload(ctx, n.nsName(as.seq), n.vethName(as.seq)); err != nil {
		return err
	}
	var addrs []netip.Addr
	for _, s := range []string{as.a.Ipv4, as.a.Ipv6} {
		if a, err := netip.ParseAddr(s); err == nil {
			addrs = append(addrs, a)
		}
	}
	if err := n.dp.forgetCounters(ctx, n.table(), addrs); err != nil {
		n.env.Logger.Warn("could not reset the counters of a detached workload", "attachment", as.a.Id, "err", err)
	}
	n.counters.invalidate()
	delete(n.atts, as.a.Id)
	return nil
}

func (n *network) Detach(ctx context.Context, req *connect.Request[networkv1.DetachRequest]) (*connect.Response[networkv1.DetachResponse], error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	as, ok := n.atts[req.Msg.AttachmentId]
	if !ok {
		return connect.NewResponse(&networkv1.DetachResponse{}), nil
	}
	if err := n.removeAtt(ctx, as); err != nil {
		return nil, internal(err)
	}
	if ns := n.nets[as.a.NetworkId]; ns != nil {
		n.dropUnused(ctx, ns)
	}
	if err := n.applyRules(ctx); err != nil {
		return nil, internal(err)
	}
	if err := n.syncPaths(ctx); err != nil { // after the rules: no packet is marked for a path that is going
		return nil, internal(err)
	}
	if err := n.save(); err != nil {
		return nil, internal(err)
	}
	return connect.NewResponse(&networkv1.DetachResponse{}), nil
}

func (n *network) ListAttachments(ctx context.Context, req *connect.Request[networkv1.ListAttachmentsRequest]) (*connect.Response[networkv1.ListAttachmentsResponse], error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := &networkv1.ListAttachmentsResponse{}
	for _, as := range n.sortedAtts(req.Msg.NetworkId) {
		a := clone(as.a)
		n.fillCounters(ctx, a)
		out.Attachments = append(out.Attachments, a)
	}
	return connect.NewResponse(out), nil
}

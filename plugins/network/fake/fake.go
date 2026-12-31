// Package fake is net/fake: an in-memory network component. It allocates a
// /24 per environment network from a configurable pool (and a ULA /64 when
// IPv6 is asked for), hands out addresses to attached workloads, and streams
// smooth per-wire traffic so the canvas hover bubble looks alive. Networks and
// attachments are persisted in the state directory, so allocations survive a
// restart.
package fake

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
	"github.com/lu2000luk/kild/plugins/internal/state"
	"github.com/lu2000luk/kild/plugins/network/internal/mesh"
	"github.com/lu2000luk/kild/plugins/network/internal/services"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/sim"
)

const ID = "net/fake"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	IPv4Pool             string    `json:"ipv4Pool"`
	IPv6Prefix           string    `json:"ipv6Prefix"`
	TrafficKBps          float64   `json:"trafficKBps"`
	TrafficPeriodSeconds float64   `json:"trafficPeriodSeconds"`
	MinIntervalMillis    int       `json:"minIntervalMillis"`
	Chaos                sim.Chaos `json:"chaos"`
	// Egress (D89, egress.go).
	EgressKBps    float64 `json:"egressKBps"`
	HostAddress   string  `json:"hostAddress"`
	ExitAddress   string  `json:"exitAddress"`
	ProbeBlockAll bool    `json:"probeBlockAll"`
	// The network between nodes (D353, mesh.go).
	MeshSilent   []string `json:"meshSilent"`
	MeshProblem  string   `json:"meshProblem"`
	HostNetworks []string `json:"hostNetworks"`
}

var instanceSchema = sim.WithChaos(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Fake network",
  "properties": {
    "ipv4Pool": {"type": "string", "default": "10.89.0.0/16", "title": "IPv4 pool",
      "description": "Each environment network gets a /24 from this pool. Must be /24 or wider.", "x-ui": {"group": "Addresses", "order": 1}},
    "ipv6Prefix": {"type": "string", "default": "fd6b:696c:6400::/48", "title": "IPv6 prefix",
      "description": "A unique-local /48; each network gets a /64 from it.", "x-ui": {"group": "Addresses", "order": 2}},
    "trafficKBps": {"type": "number", "default": 120, "minimum": 0, "maximum": 10000000, "title": "Typical traffic per wire",
      "x-ui": {"group": "Simulation", "order": 10, "unit": "KB/s"}},
    "trafficPeriodSeconds": {"type": "number", "default": 40, "minimum": 1, "maximum": 3600, "title": "Traffic wave period",
      "description": "How slowly simulated traffic rises and falls.", "x-ui": {"group": "Simulation", "order": 11, "unit": "s", "advanced": true}},
    "minIntervalMillis": {"type": "integer", "default": 100, "minimum": 10, "maximum": 60000, "title": "Fastest sample interval",
      "x-ui": {"group": "Simulation", "order": 12, "unit": "ms", "advanced": true}},
    "egressKBps": {"type": "number", "default": 8, "minimum": 0, "maximum": 10000000, "title": "Typical egress per workload",
      "description": "Pretend traffic each workload sends out of its network, for egress accounting.", "x-ui": {"group": "Egress", "order": 20, "unit": "KB/s"}},
    "hostAddress": {"type": "string", "default": "203.0.113.10", "title": "This host's public address",
      "description": "What an address check sees for traffic that leaves straight through the host.", "x-ui": {"group": "Egress", "order": 21}},
    "exitAddress": {"type": "string", "default": "198.51.100.77", "title": "Exit node's public address",
      "description": "What an address check sees for traffic redirected to an l7 egress path (e/ts).", "x-ui": {"group": "Egress", "order": 22, "advanced": true}},
    "probeBlockAll": {"type": "boolean", "default": false, "title": "Probes fail",
      "description": "Every address check fails as if the internet were down.", "x-ui": {"group": "Egress", "order": 23, "advanced": true}},
    "meshSilent": {"type": "array", "items": {"type": "string"}, "default": [], "title": "Nodes that do not answer",
      "description": "Ids of nodes this one pretends not to hear directly, so their traffic is relayed.", "x-ui": {"group": "Between nodes", "order": 30, "advanced": true}},
    "meshProblem": {"type": "string", "enum": ["", "no-tools", "no-module", "no-port"], "default": "", "title": "Pretend problem",
      "description": "The network between nodes does not come up on this one, for this reason.", "x-ui": {"group": "Between nodes", "order": 31, "advanced": true}},
    "hostNetworks": {"type": "array", "items": {"type": "string"}, "default": [], "title": "Networks of this host",
      "description": "Ranges this machine is said to be in already, which Kild has to stay out of.", "x-ui": {"group": "Between nodes", "order": 32, "advanced": true}}
  }
}`)

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	n := &network{env: env, chaos: sim.NewChaotic(env), networks: map[string]*networkv1.Network{},
		attachments: map[string]*networkv1.Attachment{}, connects: map[string]*networkv1.SetConnectRequest{}, services: map[string]*networkv1.SetServicesRequest{}, hosts: map[string][]*networkv1.EgressPath{}, hostDevs: map[string]int{}, totals: map[string]*pairTotal{}, stop: make(chan struct{}), started: time.Now()}
	if err := n.load(); err != nil {
		return nil, err
	}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "network", Version: "0.1.0", DisplayName: "Fake network", Icon: "network",
			Description:    "Allocates addresses in memory and reports pretend per-wire traffic. For dev mode, UI work and tests.",
			Contracts:      map[string][]string{"network": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
			Provides: []string{"netns", "ipv4", "ipv6", "traffic-counters"},
		},
		Configure: n.configure,
		Validate:  n.validateConfig,
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(networkv1connect.NewNetworkServiceHandler(n, opts...))
		},
		Health: n.chaos.Health,
		Close:  n.close,
	}, nil
}

type network struct {
	networkv1connect.UnimplementedNetworkServiceHandler
	env   *sdk.Env
	cfg   sdk.Config[Config]
	chaos *sim.Chaotic

	mu          sync.Mutex
	networks    map[string]*networkv1.Network            // by spec id
	attachments map[string]*networkv1.Attachment         // by id
	connects    map[string]*networkv1.SetConnectRequest  // kild connect tunnels, by network id; memory only
	services    map[string]*networkv1.SetServicesRequest // node services, by network id; memory only
	hosts       map[string][]*networkv1.EgressPath       // host paths by holder; memory only (egress.go)
	hostDevs    map[string]int                           // egress path id → its pretend device's index
	totals      map[string]*pairTotal                    // "a|b" → bytes so far
	mesh        meshState                                // mesh.go
	started     time.Time                                // egress counters grow from here (egress.go)
	stop        chan struct{}
	stopOnce    sync.Once
}

func (n *network) validateConfig(_ context.Context, raw json.RawMessage, _ bool) *componentv1.Diagnostics {
	c, err := sdk.Decode[Config](raw)
	d := &componentv1.Diagnostics{}
	if err != nil {
		d.Errors = append(d.Errors, &componentv1.FieldError{Message: err.Error(), Code: "type"})
		return d
	}
	if p, err := netip.ParsePrefix(c.IPv4Pool); err != nil || !p.Addr().Is4() || p.Bits() > 24 {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/ipv4Pool", Code: "format", Message: "want an IPv4 prefix of /24 or wider, like 10.89.0.0/16"})
	}
	if p, err := netip.ParsePrefix(c.IPv6Prefix); err != nil || !p.Addr().Is6() || p.Addr().Is4In6() || p.Bits() > 48 {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/ipv6Prefix", Code: "format", Message: "want an IPv6 prefix of /48 or wider, like fd6b:696c:6400::/48"})
	}
	return d
}

func (n *network) configure(_ context.Context, raw json.RawMessage) error {
	c, err := n.cfg.Set(raw)
	if err != nil {
		return err
	}
	n.env.Logger.Info("configured", "pool", c.IPv4Pool, "networks", len(n.networks))
	n.chaos.Apply(c.Chaos)
	return nil
}

func (n *network) close() {
	n.chaos.Stop()
	n.stopOnce.Do(func() { close(n.stop) })
}

// ---- persistence ----

type persisted struct {
	Networks    []json.RawMessage `json:"networks"`
	Attachments []json.RawMessage `json:"attachments"`
	Mesh        *savedMesh        `json:"mesh,omitempty"`
}

func (n *network) statePath() string {
	if n.env.StateDir == "" {
		return ""
	}
	return filepath.Join(n.env.StateDir, "state.json")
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
		return fmt.Errorf("read %s: %w", path, err)
	}
	for _, raw := range p.Networks {
		nw := &networkv1.Network{}
		if err := protojson.Unmarshal(raw, nw); err != nil {
			return err
		}
		n.networks[nw.Spec.GetId()] = nw
	}
	for _, raw := range p.Attachments {
		a := &networkv1.Attachment{}
		if err := protojson.Unmarshal(raw, a); err != nil {
			return err
		}
		n.attachments[a.Id] = a
	}
	if err := n.mesh.load(p.Mesh); err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	n.env.Logger.Info("recovered", "networks", len(n.networks), "attachments", len(n.attachments))
	return nil
}

// save writes the state atomically. Callers hold n.mu.
func (n *network) save() error {
	path := n.statePath()
	if path == "" {
		return nil
	}
	var p persisted
	for _, nw := range n.sortedNetworks() {
		raw, _ := protojson.Marshal(nw)
		p.Networks = append(p.Networks, raw)
	}
	for _, a := range n.sortedAttachments("") {
		raw, _ := protojson.Marshal(a)
		p.Attachments = append(p.Attachments, raw)
	}
	p.Mesh = n.mesh.saved()
	data, _ := json.Marshal(p)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return state.Rename(tmp, path)
}

func (n *network) sortedNetworks() []*networkv1.Network {
	out := make([]*networkv1.Network, 0, len(n.networks))
	for _, nw := range n.networks {
		out = append(out, nw)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Spec.GetId() < out[j].Spec.GetId() })
	return out
}

func (n *network) sortedAttachments(networkID string) []*networkv1.Attachment {
	out := make([]*networkv1.Attachment, 0, len(n.attachments))
	for _, a := range n.attachments {
		if networkID == "" || a.NetworkId == networkID {
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Id < out[j].Id })
	return out
}

func clone[T proto.Message](m T) T { return proto.Clone(m).(T) }

// ---- address allocation ----

func (n *network) pools() (netip.Prefix, netip.Prefix, error) {
	c := n.cfg.Get()
	v4, err := netip.ParsePrefix(c.IPv4Pool)
	if err != nil || !v4.Addr().Is4() || v4.Bits() > 24 {
		return v4, netip.Prefix{}, fmt.Errorf("bad ipv4Pool %q", c.IPv4Pool)
	}
	v6, err := netip.ParsePrefix(c.IPv6Prefix)
	if err != nil || !v6.Addr().Is6() || v6.Bits() > 48 {
		return v4, v6, fmt.Errorf("bad ipv6Prefix %q", c.IPv6Prefix)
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

// allocate picks the lowest free subnet index. Callers hold n.mu.
func (n *network) allocate(v4 netip.Prefix) (int, error) {
	used := map[string]bool{}
	for _, nw := range n.networks {
		used[nw.Ipv4Cidr] = true
	}
	for _, mn := range n.mesh.req.GetNetworks() {
		for _, r := range mn.Remote {
			used[r] = true
		}
	}
	count := 1 << (24 - v4.Bits())
	for i := 0; i < count; i++ {
		p4, _ := subnet(v4, netip.Prefix{}, i)
		if !used[p4.String()] {
			return i, nil
		}
	}
	return 0, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("the pool %s has no free /24 left", v4))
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
		d.Warnings = append(d.Warnings, &componentv1.FieldError{Path: "/ipv4", Code: "no-addresses", Message: "neither IPv4 nor IPv6 is enabled: workloads will get no address"})
	}
	return d
}

// ---- service ----

func (n *network) GetCapabilities(context.Context, *connect.Request[networkv1.GetCapabilitiesRequest]) (*connect.Response[networkv1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&networkv1.GetCapabilitiesResponse{Capabilities: &networkv1.Capabilities{
		Ipv4: true, Ipv6: true, HostPorts: true, Dns: true, TrafficCounters: true, CrossEnvironment: true, Limits: true,
		EgressAllowlist: true, EgressGrants: true, EgressPaths: true, EgressCounters: true, Probe: true, Connect: true, Services: true, HostPaths: true, Mesh: true, CoreRanges: true,
		AttachmentKinds: []networkv1.AttachmentKind{networkv1.AttachmentKind_ATTACHMENT_KIND_NETNS, networkv1.AttachmentKind_ATTACHMENT_KIND_TAP},
	}}), nil
}

func (n *network) Validate(_ context.Context, req *connect.Request[networkv1.ValidateRequest]) (*connect.Response[networkv1.ValidateResponse], error) {
	return connect.NewResponse(&networkv1.ValidateResponse{Diagnostics: validateSpec(req.Msg.Spec)}), nil
}

func (n *network) EnsureNetwork(_ context.Context, req *connect.Request[networkv1.EnsureNetworkRequest]) (*connect.Response[networkv1.EnsureNetworkResponse], error) {
	spec := req.Msg.Spec
	if d := validateSpec(spec); len(d.Errors) > 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New(d.Errors[0].Path+": "+d.Errors[0].Message))
	}
	v4, v6, err := n.pools()
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	give4, give6, err := mesh.NetworkRanges(spec)
	if err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	nw, ok := n.networks[spec.Id]
	if err := n.checkRange(nw, give4); err != nil {
		return nil, err
	}
	if !ok {
		i, err := n.allocate(v4)
		if err != nil {
			return nil, err
		}
		p4, p6 := subnet(v4, v6, i)
		nw = &networkv1.Network{Ipv4Cidr: p4.String(), Ipv6Cidr: p6.String(), GatewayIpv4: host(p4, 1).String(), GatewayIpv6: host(p6, 1).String()}
		n.networks[spec.Id] = nw
		n.env.Logger.Info("network created", "id", spec.Id, "ipv4", nw.Ipv4Cidr)
	}
	if give4.IsValid() {
		nw.Ipv4Cidr, nw.GatewayIpv4 = give4.String(), host(give4, 1).String()
	}
	if give6.IsValid() {
		nw.Ipv6Cidr, nw.GatewayIpv6 = give6.String(), host(give6, 1).String()
	}
	nw.Spec = clone(spec)
	nw.Dns = nw.GatewayIpv4
	if !spec.Ipv4 && spec.Ipv6 {
		nw.Dns = nw.GatewayIpv6
	}
	if err := n.save(); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&networkv1.EnsureNetworkResponse{Network: clone(nw)}), nil
}

func (n *network) DeleteNetwork(_ context.Context, req *connect.Request[networkv1.DeleteNetworkRequest]) (*connect.Response[networkv1.DeleteNetworkResponse], error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, ok := n.networks[req.Msg.Id]; !ok {
		return connect.NewResponse(&networkv1.DeleteNetworkResponse{}), nil // already gone: idempotent
	}
	if att := n.sortedAttachments(req.Msg.Id); len(att) > 0 {
		if !req.Msg.Force {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("network %s still has %d attachments; detach them first or delete with force", req.Msg.Id, len(att)))
		}
		for _, a := range att {
			delete(n.attachments, a.Id)
		}
	}
	delete(n.networks, req.Msg.Id)
	delete(n.connects, req.Msg.Id)
	delete(n.services, req.Msg.Id)
	if err := n.save(); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&networkv1.DeleteNetworkResponse{}), nil
}

func (n *network) ListNetworks(context.Context, *connect.Request[networkv1.ListNetworksRequest]) (*connect.Response[networkv1.ListNetworksResponse], error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := &networkv1.ListNetworksResponse{}
	for _, nw := range n.sortedNetworks() {
		out.Networks = append(out.Networks, clone(nw))
	}
	return connect.NewResponse(out), nil
}

func (n *network) Attach(_ context.Context, req *connect.Request[networkv1.AttachRequest]) (*connect.Response[networkv1.AttachResponse], error) {
	r := req.Msg
	if r.WorkloadId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("/workloadId: workload id is required"))
	}
	kind := r.Kind
	switch kind {
	case networkv1.AttachmentKind_ATTACHMENT_KIND_UNSPECIFIED:
		kind = networkv1.AttachmentKind_ATTACHMENT_KIND_NETNS
	case networkv1.AttachmentKind_ATTACHMENT_KIND_NETNS, networkv1.AttachmentKind_ATTACHMENT_KIND_TAP:
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("/kind: %s is not supported by net/fake", kind))
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	nw, ok := n.networks[r.NetworkId]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no network %q", r.NetworkId))
	}
	var a *networkv1.Attachment
	used := map[string]bool{}
	for _, x := range n.sortedAttachments(r.NetworkId) {
		if x.WorkloadId == r.WorkloadId {
			a = x
		}
		used[x.Ipv4] = true
	}
	if a == nil {
		p4 := netip.MustParsePrefix(nw.Ipv4Cidr)
		p6 := netip.MustParsePrefix(nw.Ipv6Cidr)
		h := 2
		for ; h < 255 && used[host(p4, h).String()]; h++ {
		}
		if h == 255 {
			return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("network %s is full", r.NetworkId))
		}
		a = &networkv1.Attachment{Id: fmt.Sprintf("att-%016x", sim.Seed(r.NetworkId+"|"+r.WorkloadId)), NetworkId: r.NetworkId, WorkloadId: r.WorkloadId}
		if nw.Spec.GetIpv4() || !nw.Spec.GetIpv6() {
			a.Ipv4 = host(p4, h).String()
		}
		if nw.Spec.GetIpv6() {
			a.Ipv6 = host(p6, h).String()
		}
		n.attachments[a.Id] = a
	}
	if err := checkEgress(r.GetEgress()); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	a.Kind, a.Aliases, a.Limits, a.Egress = kind, append([]string(nil), r.Aliases...), clone(r.GetLimits()), clone(r.GetEgress())
	a.PreferLocal = r.PreferLocal
	a.NetnsPath, a.TapDevice = "/run/kild/netns/"+a.Id, ""
	if kind == networkv1.AttachmentKind_ATTACHMENT_KIND_TAP {
		a.TapDevice = "tap" + a.Id[len(a.Id)-8:]
	}
	if err := n.save(); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&networkv1.AttachResponse{Attachment: clone(a)}), nil
}

func (n *network) Detach(_ context.Context, req *connect.Request[networkv1.DetachRequest]) (*connect.Response[networkv1.DetachResponse], error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, ok := n.attachments[req.Msg.AttachmentId]; ok {
		delete(n.attachments, req.Msg.AttachmentId)
		if err := n.save(); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	return connect.NewResponse(&networkv1.DetachResponse{}), nil
}

func (n *network) ListAttachments(_ context.Context, req *connect.Request[networkv1.ListAttachmentsRequest]) (*connect.Response[networkv1.ListAttachmentsResponse], error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := &networkv1.ListAttachmentsResponse{}
	for _, a := range n.sortedAttachments(req.Msg.NetworkId) {
		c := clone(a)
		n.egressCounters(c, time.Now())
		out.Attachments = append(out.Attachments, c)
	}
	return connect.NewResponse(out), nil
}

// sample returns one traffic sample for the wires: the requested ones, or every
// pair of workloads attached to the network.
func (n *network) sample(networkID string, wires []*networkv1.WireRef, t time.Time) *networkv1.WatchTrafficResponse {
	if len(wires) == 0 {
		n.mu.Lock()
		att := n.sortedAttachments(networkID)
		n.mu.Unlock()
		for i := range att {
			for j := i + 1; j < len(att); j++ {
				wires = append(wires, &networkv1.WireRef{A: att[i].WorkloadId, B: att[j].WorkloadId})
			}
		}
	}
	c := n.cfg.Get()
	period := time.Duration(max(1, c.TrafficPeriodSeconds) * float64(time.Second))
	out := &networkv1.WatchTrafficResponse{TimeMs: t.UnixMilli()}
	seen := map[string]bool{}
	for _, w := range wires {
		a, b := w.A, w.B
		if a > b {
			a, b = b, a
		}
		if a == b || seen[a+"|"+b] {
			continue
		}
		seen[a+"|"+b] = true
		s := sim.Seed(a + "|" + b)
		scale := c.TrafficKBps * 1000 * (0.2 + 1.6*sim.Value1D(s^0x5a, 0)) // each wire has its own typical level
		w := &networkv1.WireSample{A: a, B: b,
			AToBBps: uint64(scale * (0.05 + sim.Bursty(s, t, period))),
			BToABps: uint64(scale * (0.03 + 0.6*sim.Bursty(s^0xb2, t, period))),
		}
		w.AToBBytes, w.BToABytes = n.accumulate(a+"|"+b, w.AToBBps, w.BToABps, t)
		out.Wires = append(out.Wires, w)
	}
	return out
}

// accumulate integrates the pretend rates into monotonic byte totals per pair.
func (n *network) accumulate(key string, ab, ba uint64, t time.Time) (uint64, uint64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := n.totals[key]
	if c == nil {
		c = &pairTotal{last: t}
		n.totals[key] = c
	}
	if dt := t.Sub(c.last).Seconds(); dt > 0 {
		c.ab += uint64(float64(ab) * dt)
		c.ba += uint64(float64(ba) * dt)
		c.last = t
	}
	return c.ab, c.ba
}

type pairTotal struct {
	ab, ba uint64
	last   time.Time
}

func (n *network) WatchTraffic(ctx context.Context, req *connect.Request[networkv1.WatchTrafficRequest], stream *connect.ServerStream[networkv1.WatchTrafficResponse]) error {
	n.mu.Lock()
	_, ok := n.networks[req.Msg.NetworkId]
	n.mu.Unlock()
	if !ok {
		return connect.NewError(connect.CodeNotFound, fmt.Errorf("no network %q", req.Msg.NetworkId))
	}
	if err := stream.Send(n.sample(req.Msg.NetworkId, req.Msg.Wires, time.Now())); err != nil || req.Msg.IntervalMs == 0 {
		return err
	}
	interval := time.Duration(max(int(req.Msg.IntervalMs), n.cfg.Get().MinIntervalMillis)) * time.Millisecond
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-n.stop:
			return nil
		case now := <-t.C:
			if err := stream.Send(n.sample(req.Msg.NetworkId, req.Msg.Wires, now)); err != nil {
				return err
			}
		}
	}
}

// SetConnect keeps kild connect's tunnel in memory: the same checks as
// net/bridge, peers that never shake hands.
func (n *network) SetConnect(_ context.Context, req *connect.Request[networkv1.SetConnectRequest]) (*connect.Response[networkv1.SetConnectResponse], error) {
	r := req.Msg
	if r.NetworkId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("/networkId: network id is required"))
	}
	if r.PrivateKey != "" {
		if err := checkConnect(r); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, ok := n.networks[r.NetworkId]; !ok {
		if r.PrivateKey == "" {
			return connect.NewResponse(&networkv1.SetConnectResponse{}), nil
		}
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no network %q: deploy a service in that environment first, which creates it, then connect again", r.NetworkId))
	}
	if r.PrivateKey == "" {
		delete(n.connects, r.NetworkId)
		return connect.NewResponse(&networkv1.SetConnectResponse{}), nil
	}
	n.connects[r.NetworkId] = clone(r)
	out := &networkv1.SetConnectResponse{Device: fmt.Sprintf("kildc%x", sim.Seed(r.NetworkId)&0xffffff)}
	for _, p := range r.Peers {
		out.Peers = append(out.Peers, &networkv1.ConnectPeerStatus{PublicKey: p.PublicKey})
	}
	return connect.NewResponse(out), nil
}

// SetServices keeps a network's node services; nothing is forwarded.
func (n *network) SetServices(_ context.Context, req *connect.Request[networkv1.SetServicesRequest]) (*connect.Response[networkv1.SetServicesResponse], error) {
	r := req.Msg
	if err := services.Check(r); err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	nw, ok := n.networks[r.NetworkId]
	switch {
	case !ok && len(r.Services) > 0:
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no network %q: call EnsureNetwork first", r.NetworkId))
	case !ok:
		return connect.NewResponse(&networkv1.SetServicesResponse{}), nil
	case len(r.Services) == 0:
		delete(n.services, r.NetworkId)
	default:
		n.services[r.NetworkId] = clone(r)
	}
	return connect.NewResponse(&networkv1.SetServicesResponse{GatewayIpv4: nw.GatewayIpv4}), nil
}

func wgKey(s string) bool {
	b, err := base64.StdEncoding.DecodeString(s)
	return err == nil && len(b) == 32
}

func checkConnect(r *networkv1.SetConnectRequest) error {
	if !wgKey(r.PrivateKey) {
		return errors.New("/privateKey: not a WireGuard key (base64 of 32 bytes): generate one with `wg genkey`")
	}
	addr, err := netip.ParsePrefix(r.Address)
	if err != nil || !addr.Addr().Is4() || addr.Bits() > 30 {
		return fmt.Errorf("/address: %q is not an IPv4 address with a prefix of /30 or wider, like 10.249.3.1/24", r.Address)
	}
	if r.ListenPort < 1 || r.ListenPort > 65535 {
		return fmt.Errorf("/listenPort: %d is not a UDP port (1-65535): set connect.wireguard.port to a free port", r.ListenPort)
	}
	pool := addr.Masked()
	keys, addrs := map[string]bool{}, map[netip.Addr]bool{addr.Addr(): true}
	for i, p := range r.Peers {
		if !wgKey(p.PublicKey) || keys[p.PublicKey] {
			return fmt.Errorf("/peers/%d/publicKey: %q is not a WireGuard key (base64 of 32 bytes) or is listed twice", i, p.PublicKey)
		}
		keys[p.PublicKey] = true
		a, err := netip.ParsePrefix(p.Address)
		if err != nil || !a.Addr().Is4() || a.Bits() != 32 || !pool.Contains(a.Addr()) || addrs[a.Addr()] {
			return fmt.Errorf("/peers/%d/address: %q is not a free /32 inside %s: give each peer its own address there", i, p.Address, pool)
		}
		addrs[a.Addr()] = true
	}
	return nil
}

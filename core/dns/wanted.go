package dns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"

	"golang.org/x/net/idna"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/vars"
	dnsv1 "github.com/lu2000luk/kild/gen/kild/dns/v1"
)

// ZoneInfo is one zone a dns/* instance reaches.
type ZoneInfo struct {
	Instance     string              `json:"instance" doc:"The DNS provider instance's id."`
	InstanceName string              `json:"instanceName" doc:"Its name."`
	Component    string              `json:"component" doc:"Its component, e.g. dns/cloudflare."`
	Zone         string              `json:"zone" doc:"The zone's name, e.g. example.com."`
	Caps         *dnsv1.Capabilities `json:"-"`
}

// InstanceError is a DNS provider instance whose zones could not be listed.
type InstanceError struct {
	Instance     string `json:"instance"`
	InstanceName string `json:"instanceName"`
	Component    string `json:"component"`
	Error        string `json:"error" doc:"What failed, why and the fix."`
}

// Zones lists every zone of every DNS provider instance, cached for
// dns.zones.cache unless fresh.
func (s *Service) Zones(ctx context.Context, fresh bool) ([]ZoneInfo, []InstanceError, error) {
	s.zmu.Lock()
	if !fresh && s.zonesAt.Add(SetZonesTTL.Get(s.Config, config.Instance)).After(s.Now()) {
		z, e := s.zones, s.zoneErrs
		s.zmu.Unlock()
		return z, e, nil
	}
	s.zmu.Unlock()
	insts, err := s.Components.Instances(ctx, Kind)
	if err != nil {
		return nil, nil, err
	}
	s.zmu.Lock()
	last := s.zones
	s.zmu.Unlock()
	var out []ZoneInfo
	var errs []InstanceError
	for _, in := range insts {
		if !in.Enabled {
			continue
		}
		fail := func(err error) {
			errs = append(errs, InstanceError{in.ID, in.Name, in.Component, errText(err)})
			// An outage keeps the zones it had: its domains wait, not fall back.
			for _, z := range last {
				if z.Instance == in.ID {
					out = append(out, z)
				}
			}
		}
		c, err := s.Components.DNS(in.ID)
		if err != nil {
			fail(err)
			continue
		}
		cctx, cancel := s.callCtx(ctx)
		caps, err := c.GetCapabilities(cctx, req(&dnsv1.GetCapabilitiesRequest{}))
		if err != nil {
			cancel()
			fail(err)
			continue
		}
		zs, err := c.ListZones(cctx, req(&dnsv1.ListZonesRequest{}))
		cancel()
		if err != nil {
			fail(err)
			continue
		}
		for _, z := range zs.Msg.GetZones() {
			out = append(out, ZoneInfo{in.ID, in.Name, in.Component, zoneName(z.GetName()), caps.Msg.GetCapabilities()})
		}
	}
	slices.SortFunc(out, func(a, b ZoneInfo) int { return strings.Compare(a.Zone+"|"+a.Instance, b.Zone+"|"+b.Instance) })
	s.zmu.Lock()
	s.zones, s.zoneErrs, s.zonesAt = out, errs, s.Now()
	s.zmu.Unlock()
	return out, errs, nil
}

// Want is what one host needs in DNS.
type Want struct {
	Host          string `json:"host"`
	ProjectID     string `json:"projectId,omitempty"`
	EnvironmentID string `json:"environmentId,omitempty"`
	ResourceID    string `json:"resourceId,omitempty"`
	ResourceName  string `json:"resourceName,omitempty"`
	Target        string `json:"target,omitempty"` // the generated domain (or server host) a CNAME points at
	Auto          bool   `json:"auto,omitempty"`   // the automatic domains' wildcard

	Zone    *ZoneInfo `json:"zone,omitempty"`
	Name    string    `json:"name,omitempty"`    // relative to the zone ("@" the apex)
	Records []Rec     `json:"records,omitempty"` // what Kild writes, marker last
	State   string    `json:"state,omitempty"`   // "" when the records can be written; else error, ambiguous, manual, or none (no zone)
	Message string    `json:"message,omitempty"`
	held    error     // why the records stay as they are this pass
	port    bool      // also the name of a public TCP or UDP port: never proxied
	direct  bool      // so its records hold this server's address: a name it could point at goes through the proxy itself
	own     []string  // the addresses of the one machine it names (Carrier); nil: it names none
}

// Rec is a record in JSON form.
type Rec struct {
	Name    string `json:"name" doc:"Relative to the zone; @ is the zone apex."`
	Type    string `json:"type"`
	Data    string `json:"data"`
	TTL     uint32 `json:"ttl,omitempty"`
	Proxied bool   `json:"proxied,omitempty"`
}

func toProto(rs []Rec) []*dnsv1.Record {
	out := make([]*dnsv1.Record, len(rs))
	for i, r := range rs {
		out[i] = &dnsv1.Record{Name: r.Name, Type: r.Type, Data: r.Data, TtlSeconds: r.TTL, Proxied: r.Proxied}
	}
	return out
}

func fromProto(rs []*dnsv1.Record) []Rec {
	out := make([]Rec, len(rs))
	for i, r := range rs {
		out[i] = Rec{r.GetName(), strings.ToUpper(r.GetType()), r.GetData(), r.GetTtlSeconds(), r.GetProxied()}
	}
	return out
}

// Canon is a host as DNS compares it: lower case, IDNA (punycode) labels, no
// trailing dot; a leading "*." stays. "" when it is no valid name.
func Canon(h string) string {
	h = strings.TrimSuffix(strings.TrimSpace(h), ".")
	wild := strings.HasPrefix(h, "*.")
	h = strings.TrimPrefix(h, "*.")
	a, err := idna.Lookup.ToASCII(h)
	if err != nil || a == "" || len(a) > 253 {
		return ""
	}
	for l := range strings.SplitSeq(a, ".") {
		if l == "" || len(l) > 63 {
			return ""
		}
	}
	if wild {
		a = "*." + a
	}
	return a
}

func zoneName(z string) string { return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(z)), ".") }

func inZone(host, zone string) bool {
	host = strings.TrimPrefix(host, "*.")
	return host == zone || strings.HasSuffix(host, "."+zone)
}

func relative(host, zone string) string {
	if host == zone {
		return "@"
	}
	return strings.TrimSuffix(host, "."+zone)
}

// markerName is where a name's ownership TXT record sits: _kild.<name>,
// with a wildcard label spelled _wildcard (a TXT record named *.x would
// answer for every name under x).
func markerName(name string) string {
	switch {
	case name == "@":
		return "_kild"
	case name == "*":
		return "_kild._wildcard"
	case strings.HasPrefix(name, "*."):
		return "_kild._wildcard." + strings.TrimPrefix(name, "*.")
	}
	return "_kild." + name
}

// Marker is what an ownership record says.
type Marker struct{ Owner, Resource, Host string }

func (m Marker) String() string {
	return "heritage=kild,kild/owner=" + m.Owner + ",kild/resource=" + m.Resource + ",kild/host=" + m.Host
}

// parseMarker reads a marker; ok is false for TXT data that is none.
func parseMarker(s string) (m Marker, ok bool) {
	for kv := range strings.SplitSeq(s, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(kv), "=")
		switch k {
		case "heritage":
			ok = v == "kild"
		case "kild/owner":
			m.Owner = v
		case "kild/resource":
			m.Resource = v
		case "kild/host":
			m.Host = v
		}
	}
	return m, ok && m.Owner != ""
}

// matchZone is the zone that holds host: the longest zone name wins; two
// instances with the same zone need a choice (record dns.choice).
func (s *Service) matchZone(ctx context.Context, zones []ZoneInfo, host string) (*ZoneInfo, string) {
	var best []ZoneInfo
	for _, z := range zones {
		if !inZone(host, z.Zone) {
			continue
		}
		switch {
		case len(best) == 0 || len(z.Zone) > len(best[0].Zone):
			best = []ZoneInfo{z}
		case len(z.Zone) == len(best[0].Zone):
			best = append(best, z)
		}
	}
	if len(best) <= 1 {
		if len(best) == 0 {
			return nil, ""
		}
		return &best[0], ""
	}
	if rec, err := s.Store.GetRecord(ctx, KindChoice, best[0].Zone); err == nil {
		var c struct{ Instance string }
		if json.Unmarshal(rec.Data, &c) == nil {
			for i := range best {
				if best[i].Instance == c.Instance {
					return &best[i], ""
				}
			}
		}
	}
	names := make([]string, len(best))
	for i, z := range best {
		names[i] = fmt.Sprintf("%s (%s)", z.InstanceName, z.Instance)
	}
	return &best[0], fmt.Sprintf("Two DNS providers hold the zone %s: %s. Kild writes nothing until you pick one: kild dns use %s <instance>, or Settings › Domains and DNS.",
		best[0].Zone, strings.Join(names, " and "), best[0].Zone)
}

// Hosts lists the custom domains of every head, and when domains.auto.zone is
// set the automatic domains' wildcard and the names of the machines that ports go
// through; four queries however many projects.
func (s *Service) Hosts(ctx context.Context) ([]*Want, error) {
	var projects []string
	chains := map[string]config.Chain{} // project → its config chain
	for page := (store.Page{}); ; {
		l, err := s.Store.ListProjects(ctx, store.ProjectFilter{}, page)
		if err != nil {
			return nil, err
		}
		for _, p := range l.Items {
			projects = append(projects, p.ID)
			chains[p.ID] = config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeWorkspace, ID: p.WorkspaceID}, {Scope: config.ScopeProject, ID: p.ID}}
		}
		if l.Next == "" {
			break
		}
		page.After = l.Next
	}
	var out []*Want
	ports, web, vias := map[string]bool{}, map[string]bool{}, map[string]bool{}
	if len(projects) > 0 {
		envs, err := s.Store.ListEnvironments(ctx, projects...)
		if err != nil {
			return nil, err
		}
		ids := make([]string, len(envs))
		proj := map[string]string{}
		for i, e := range envs {
			ids[i] = e.ID
			proj[e.ID] = e.ProjectID
		}
		heads, err := s.Store.HeadDocuments(ctx, ids)
		if err != nil {
			return nil, err
		}
		for _, env := range ids {
			if h := heads[env]; h != nil {
				out = append(out, wantsOf(h.Document, proj[env], env)...)
				chain := append(slices.Clone(chains[proj[env]]), config.Ref{Scope: config.ScopeEnvironment, ID: env})
				portNames(h.Document, config.UIDomainsTCPHost.Get(s.Config, chain), config.PublicHost(s.Config), ports, web, vias)
			}
		}
	}
	for _, w := range out {
		w.port = ports[w.Host]
	}
	if w := s.autoWant(); w != nil {
		own, err := s.carrierWants(ctx, web, ports, vias)
		if err != nil {
			return nil, err
		}
		out = append(append(own, w), out...) // the first of a name counts, and no service gets these
	}
	slices.SortStableFunc(out, func(a, b *Want) int { return strings.Compare(a.Host, b.Host) })
	return slices.CompactFunc(out, func(a, b *Want) bool { return a.Host == b.Host }), nil
}

// autoWant is *.<ui.forms.domains.base> when domains.auto.zone is set.
func (s *Service) autoWant() *Want {
	if SetAutoZone.Get(s.Config, config.Instance) == "" {
		return nil
	}
	base := Canon(config.UIDomainsBase.Get(s.Config, config.Instance))
	if base == "" {
		return nil
	}
	return &Want{Host: "*." + base, Auto: true, ResourceName: "Automatic domains"}
}

type domainEntry struct {
	Kind   string `json:"kind"`
	Host   string `json:"host"`
	Via    string `json:"via"`
	Closed bool   `json:"closed"`
}

// portNames adds the names people connect to a document's public TCP and UDP ports by to
// ports, those of its websites to web, and the servers its ports open on to vias.
// Cloudflare's proxy carries websites only, so such a name cannot go through it.
// The automatic domains' wildcard stays as it is set: a record beside it that is
// not proxied would show this server's address without being asked. The port says
// that its name is proxied (core/deploy/portnames.go). Nobody connects to a closed
// port by its name, so that one stays as it is set too; nor to one that another
// server carries (via), which has a name of its own.
func portNames(doc *domain.Document, override, public string, ports, web, vias map[string]bool) {
	for _, r := range doc.Resources {
		if r == nil || len(r.Spec) == 0 {
			continue
		}
		var spec struct {
			Config struct {
				Domains []domainEntry `json:"domains"`
			} `json:"config"`
		}
		if json.Unmarshal(r.Spec, &spec) != nil {
			continue
		}
		for _, d := range spec.Config.Domains {
			switch {
			case d.Kind != "tcp" && d.Kind != "udp":
				web[Canon(d.Host)] = true
			case d.Via != "" && d.Via != placement.Server:
				vias[d.Via] = true
			case !d.Closed:
				ports[Canon(vars.TCPHost(d.Host, override, public))] = true
			}
		}
	}
}

// wantsOf lists a document's custom domains, each with the CNAME target:
// its resource's generated domain.
func wantsOf(doc *domain.Document, project, env string) []*Want {
	if doc == nil {
		return nil
	}
	var out []*Want
	for rid, r := range doc.Resources {
		if r == nil || len(r.Spec) == 0 {
			continue
		}
		var spec struct {
			Config struct {
				Domains []domainEntry `json:"domains"`
			} `json:"config"`
		}
		if json.Unmarshal(r.Spec, &spec) != nil {
			continue
		}
		target := ""
		for _, d := range spec.Config.Domains {
			if d.Kind == "generated" && target == "" {
				target = Canon(d.Host)
			}
		}
		for _, d := range spec.Config.Domains {
			if d.Kind != "custom" {
				continue
			}
			if h := Canon(d.Host); h != "" {
				out = append(out, &Want{Host: h, ProjectID: project, EnvironmentID: env, ResourceID: rid, ResourceName: r.Name, Target: target})
			}
		}
	}
	return out
}

// addresses are the A and AAAA data for this server: dns.address.ipv4/ipv6,
// else what server.public_url's host is or resolves to.
func (s *Service) addresses(ctx context.Context) (v4, v6 []string) {
	ms, _ := s.machines()
	met, _ := s.metMachines(ctx) // only for show: a pass stops when it cannot read them
	v4, v6, _ = s.ownAddresses(ctx, met, ms)
	return v4, v6
}

// Addresses are the public addresses of this server that records lead to: those
// an admin set, else what its public name resolves to. None while neither is known.
func (s *Service) Addresses(ctx context.Context) []string {
	v4, v6 := s.addresses(ctx)
	return append(v4, v6...)
}

// ownAddresses is addresses, and why they are not known when the lookup failed
// (a host that does not exist is an answer, not a failure).
func (s *Service) ownAddresses(ctx context.Context, met []string, ms []Machine) (v4, v6 []string, err error) {
	v4 = splitList(SetIPv4.Get(s.Config, config.Instance))
	v6 = splitList(SetIPv6.Get(s.Config, config.Instance))
	if len(v4)+len(v6) > 0 {
		return v4, v6, nil
	}
	h := config.PublicHost(s.Config)
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return nil, nil, nil
	}
	ips := []string{h}
	if net.ParseIP(h) == nil {
		if s.Resolver == nil {
			return nil, nil, nil
		}
		if ips, err = s.Resolver.LookupHost(ctx, h); err != nil {
			if no := (*net.DNSError)(nil); errors.As(err, &no) && no.IsNotFound {
				err = nil
			}
			return nil, nil, err
		}
		ips = ownOf(ips, met, addressesOf(ms))
	}
	for _, a := range ips {
		if ip := net.ParseIP(a); ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() {
			continue
		} else if ip.To4() != nil {
			v4 = append(v4, ip.String())
		} else {
			v6 = append(v6, ip.String())
		}
	}
	return v4, v6, nil
}

// plan fills w's zone, name and records; v4 and v6 already hold those of ms.
func (s *Service) plan(ctx context.Context, zones []ZoneInfo, w *Want, v4, v6 []string, ms []Machine) {
	z, ambiguous := s.matchZone(ctx, zones, w.Host)
	if z == nil {
		w.State = "none"
		w.Message = s.noZoneMessage(w)
		return
	}
	w.Zone, w.Name = z, relative(w.Host, z.Zone)
	if ambiguous != "" {
		w.State, w.Message = StateAmbiguous, ambiguous
		return
	}
	if rec, err := s.Store.GetRecord(ctx, KindManual, w.Host); err == nil && byHand(rec.Data, w) {
		w.State = StateManual
		w.Message = "You manage this domain's records by hand: " + s.noZoneMessage(w) + " To let Kild do it: kild dns apply " + w.Host + "."
		return
	}
	ttl := uint32(SetTTL.Get(s.Config, config.Instance))
	marker := Rec{markerName(w.Name), "TXT", Marker{s.owner, w.ResourceID, w.Host}.String(), ttl, false}
	if w.own != nil {
		if len(w.own) == 0 {
			label, _, _ := strings.Cut(w.Host, ".")
			w.State = StateError
			w.Message = "Kild does not know at which address people reach the server " + label + " now, so the records of its name stay as they are. Give it one: kild nodes set " + label + " --address <its public IP>."
			return
		}
		v4, v6 = families(w.own)
		w.addresses(v4, v6, min(ttl, s.nodeTTL()), false)
		w.Records = append(w.Records, marker)
		return
	}
	proxied := SetProxied.Get(s.Config, config.Instance) && z.Caps.GetProxied()
	w.direct = proxied && w.port
	proxied = proxied && !w.port
	target := w.Target
	if target == "" && !w.Auto {
		target = Canon(config.PublicHost(s.Config))
	}
	if len(ms) > 0 {
		ttl = min(ttl, s.nodeTTL())
		marker.TTL = ttl
	}
	switch {
	case (w.direct || len(ms) > 0 && !s.followed(target)) && len(v4)+len(v6) > 0: // a target outside Kild's zone names this server only
		w.addresses(v4, v6, ttl, proxied)
	case target != "" && w.Name != "@":
		w.Records = []Rec{{w.Name, "CNAME", target, ttl, proxied}}
	case target != "" && z.Caps.GetApexAliasType() != "":
		w.Records = []Rec{{w.Name, strings.ToUpper(z.Caps.GetApexAliasType()), target, ttl, proxied}}
	default:
		if len(v4)+len(v6) == 0 {
			w.State = StateError
			what := "the zone apex " + w.Host + " cannot take a CNAME and " + z.InstanceName + " has no alias record type"
			if w.Name != "@" {
				what = w.Host + " has no generated domain to point at"
			}
			w.Message = "Kild cannot work out this domain's records: " + what + ", and Kild does not know this server's public address (server.public_url is local or does not resolve). Set it: kild config set dns.address.ipv4 <your public IPv4>."
			return
		}
		w.addresses(v4, v6, ttl, proxied)
	}
	w.Records = append(w.Records, marker)
}

// nodeTTL is how long resolvers may keep the address of a machine that may go away.
func (s *Service) nodeTTL() uint32 {
	return uint32(max(1, placement.SetDNSTTL.Get(s.Config, config.Instance).Seconds()))
}

func (w *Want) addresses(v4, v6 []string, ttl uint32, proxied bool) {
	for _, a := range v4 {
		w.Records = append(w.Records, Rec{w.Name, "A", a, ttl, proxied})
	}
	for _, a := range v6 {
		w.Records = append(w.Records, Rec{w.Name, "AAAA", a, ttl, proxied})
	}
}

// noZoneMessage is the record to add by hand.
func (s *Service) noZoneMessage(w *Want) string {
	if w.Target != "" {
		return fmt.Sprintf("Add a CNAME record %s → %s at your DNS provider (at a zone apex, an ALIAS or ANAME record). Or connect the provider that holds the zone in Settings › Domains and DNS, and Kild creates it.", w.Host, w.Target)
	}
	return fmt.Sprintf("Point %s at this server with A and AAAA records at your DNS provider. Or connect the provider that holds the zone in Settings › Domains and DNS, and Kild creates them.", w.Host)
}

// errText is an error's message without connect's code prefix.
func errText(err error) string {
	var ce interface{ Message() string }
	if errors.As(err, &ce) && ce.Message() != "" {
		return ce.Message()
	}
	return err.Error()
}

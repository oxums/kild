package dns

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/certs"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store"
	dnsv1 "github.com/lu2000luk/kild/gen/kild/dns/v1"
)

// DomainStatus is one domain's DNS, as the domain row and kild dns show it.
type DomainStatus struct {
	Host string    `json:"host"`
	Zone *ZoneInfo `json:"zone,omitempty" doc:"The connected zone that holds the domain; absent when none does."`
	// Mode: auto (Kild writes the records), manual (the owner does, by
	// choice), none (no connected zone holds it: add the records by hand).
	Mode     string   `json:"mode" enum:"auto,manual,none"`
	State    string   `json:"state" enum:"pending,created,conflict,drift,error,ambiguous,manual,none"`
	Message  string   `json:"message,omitempty" doc:"What is wrong, why and the fix."`
	Records  []Rec    `json:"records,omitempty" doc:"The exact records Kild writes (names relative to the zone), the ownership marker last."`
	Fallback []Rec    `json:"fallback,omitempty" doc:"The record to add by hand, names absolute: the copy and paste way."`
	Found    []Rec    `json:"found,omitempty" doc:"Conflict or drift: what the zone holds instead."`
	Notes    []string `json:"notes,omitempty"`
	CAA      string   `json:"caa,omitempty" doc:"A CAA record that keeps the certificate authority out, with the fix."`
	// The three steps of adding a domain.
	Created     bool       `json:"created" doc:"The provider holds the records."`
	Visible     bool       `json:"visible" doc:"Public DNS answers with them."`
	VisibleNote string     `json:"visibleNote,omitempty"`
	Certificate bool       `json:"certificate" doc:"The router serves a valid certificate for the domain."`
	RetryAt     *time.Time `json:"retryAt,omitempty" doc:"The provider failed: when Kild tries again."`
}

// Probe dials host:443 and checks its certificate (the "certificate issued" step).
func probeTLS(ctx context.Context, host string) error {
	d := tls.Dialer{Config: &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}}
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, "443"))
	if err != nil {
		return err
	}
	return c.Close()
}

// Status works out host's DNS now. target is the generated domain the host
// points at, for a domain not applied yet ("": looked up in the heads).
func (s *Service) Status(ctx context.Context, host, target string, probe bool) (*DomainStatus, error) {
	if host = Canon(host); host == "" {
		return nil, errors.New("not a domain name: use letters, digits, dashes and dots, e.g. shop.example.com")
	}
	if _, err := s.Owner(ctx); err != nil {
		return nil, err
	}
	zones, _, err := s.Zones(ctx, false)
	if err != nil {
		return nil, err
	}
	w := &Want{Host: host, Target: Canon(target)}
	if aw := s.autoWant(); aw != nil && aw.Host == host {
		w = aw
	} else if w.Target == "" {
		all, err := s.Hosts(ctx)
		if err != nil {
			return nil, err
		}
		for _, x := range all {
			if x.Host == host {
				w = x
			}
		}
	}
	v4, v6 := s.addresses(ctx)
	ms, known := s.machines()
	v4, v6 = s.withMachines(v4, v6, ms)
	s.plan(ctx, zones, w, v4, v6, ms)
	st := &DomainStatus{Host: host, Zone: w.Zone, Mode: "auto", State: w.State, Message: w.Message, Records: w.Records}
	switch {
	case w.Target != "" && (len(ms) == 0 || len(v4)+len(v6) == 0 || s.followed(w.Target)):
		st.Fallback = []Rec{{Name: host, Type: "CNAME", Data: w.Target}}
	default:
		for _, a := range v4 {
			st.Fallback = append(st.Fallback, Rec{Name: host, Type: "A", Data: a})
		}
		for _, a := range v6 {
			st.Fallback = append(st.Fallback, Rec{Name: host, Type: "AAAA", Data: a})
		}
	}
	switch w.State {
	case "none":
		st.Mode = "none"
	case StateManual:
		st.Mode = "manual"
	case "":
		st.State = StatePending
		if rec, err := s.Store.GetRecord(ctx, KindManaged, managedID(w.Zone.Instance, w.Zone.Zone, w.Name)); err == nil {
			var m Managed
			if json.Unmarshal(rec.Data, &m) == nil {
				st.State, st.Found, st.Notes = m.State, m.Found, m.Notes
				if m.Message != "" {
					st.Message = m.Message
				}
				st.Created = m.State == StateCreated || m.State == StateDrift
			}
		}
		if _, all := s.carriers(); (!known || !all) && st.State == StatePending {
			st.Message = strings.Replace(errMachines.Error(), "the", "The", 1) + "."
		}
		if t := s.RetryAt(w.Zone.Instance, w.Zone.Zone); !t.IsZero() {
			st.RetryAt = &t
		}
		st.CAA = s.caa(ctx, w)
	}
	if probe && (st.Created || st.Mode != "auto") {
		s.probe(ctx, st, w, slices.Concat(v4, v6))
	}
	return st, nil
}

// probe fills the visible and certificate steps.
func (s *Service) probe(ctx context.Context, st *DomainStatus, w *Want, addresses []string) {
	if s.Resolver == nil {
		return
	}
	cctx, cancel := s.callCtx(ctx)
	defer cancel()
	name := strings.Replace(w.Host, "*", "kild-check", 1) // a wildcard answers for any name under it
	if w.Target != "" {
		r := certs.CheckDNS(cctx, s.Resolver, name, w.Target, addresses...)
		st.Visible, st.VisibleNote = r.Ready, r.Message
	} else {
		got, err := s.Resolver.LookupHost(cctx, name)
		st.Visible = err == nil && len(got) > 0
		if !st.Visible {
			st.VisibleNote = name + " does not resolve yet; new records usually show within minutes (up to dns.propagation.timeout)."
		}
	}
	if st.Visible && !strings.HasPrefix(w.Host, "*.") {
		p := s.Probe
		if p == nil {
			p = probeTLS
		}
		st.Certificate = p(cctx, w.Host) == nil
	}
}

// caa says when the zone's CAA records keep the certificate authority out
// (RFC 8659: the closest name up the tree that has CAA records decides).
func (s *Service) caa(ctx context.Context, w *Want) string {
	c, err := s.Components.DNS(w.Zone.Instance)
	if err != nil {
		return ""
	}
	cctx, cancel := s.callCtx(ctx)
	defer cancel()
	got, err := c.ListRecords(cctx, req(&dnsv1.ListRecordsRequest{Zone: w.Zone.Zone}))
	if err != nil {
		return ""
	}
	return caaProblem(fromProto(got.Msg.GetRecords()), w.Name, w.Zone.Zone, SetCAIdentity.Get(s.Config, config.Instance))
}

func caaProblem(recs []Rec, name, zone, issuer string) string {
	wild := strings.HasPrefix(name, "*.") || name == "*"
	if wild {
		name = strings.TrimPrefix(strings.TrimPrefix(name, "*"), ".")
		if name == "" {
			name = "@"
		}
	}
	for n := name; ; {
		var issue, issuewild []string
		for _, r := range recs {
			if r.Name != n || r.Type != "CAA" {
				continue
			}
			f := strings.Fields(r.Data)
			if len(f) < 3 {
				continue
			}
			v := strings.TrimSpace(strings.SplitN(strings.Trim(strings.Join(f[2:], " "), `"`), ";", 2)[0])
			switch strings.ToLower(f[1]) {
			case "issue":
				issue = append(issue, v)
			case "issuewild":
				issuewild = append(issuewild, v)
			}
		}
		if len(issue)+len(issuewild) > 0 {
			allowed := issue
			if wild && len(issuewild) > 0 {
				allowed = issuewild // RFC 8659 §4.3: issuewild wins for wildcards
			}
			if slices.ContainsFunc(allowed, func(v string) bool { return strings.EqualFold(v, issuer) }) {
				return ""
			}
			tag := "issue"
			if wild {
				tag = "issuewild"
			}
			return fmt.Sprintf("The CAA records at %s allow only %s to issue certificates, so %s will refuse this domain's certificate. Add a CAA record at %s: 0 %s \"%s\".",
				fqdn(n, zone), strings.Join(allowed, ", "), issuer, fqdn(n, zone), tag, issuer)
		}
		if n == "@" {
			return ""
		}
		if _, parent, ok := strings.Cut(n, "."); ok {
			n = parent
		} else {
			n = "@"
		}
	}
}

// zoneOf finds the connected zone of host for repair and apply.
func (s *Service) zoneOf(ctx context.Context, host string) (*ZoneInfo, error) {
	zones, _, err := s.Zones(ctx, true)
	if err != nil {
		return nil, err
	}
	z, ambiguous := s.matchZone(ctx, zones, host)
	if z == nil {
		return nil, fmt.Errorf("no connected DNS provider holds a zone for %s: connect the one that does in Settings › Domains and DNS (kild components add dns/cloudflare), or add the records by hand", host)
	}
	if ambiguous != "" {
		return nil, errors.New(ambiguous)
	}
	return z, nil
}

// Repair puts Kild's records of host back, over hand changes, now.
func (s *Service) Repair(ctx context.Context, host string) (*DomainStatus, error) {
	host = Canon(host)
	z, err := s.zoneOf(ctx, host)
	if err != nil {
		return nil, err
	}
	if err := s.reconcile(ctx, true, zoneKey(z.Instance, z.Zone), map[string]bool{host: true}); err != nil {
		return nil, err
	}
	return s.Status(ctx, host, "", false)
}

// Apply turns "Create the records for me" on for host and writes them now.
func (s *Service) Apply(ctx context.Context, host string) (*DomainStatus, error) {
	host = Canon(host)
	if err := s.Store.DeleteRecord(ctx, KindManual, host); err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	z, err := s.zoneOf(ctx, host)
	if err != nil {
		return nil, err
	}
	if err := s.reconcile(ctx, true, zoneKey(z.Instance, z.Zone), nil); err != nil {
		return nil, err
	}
	return s.Status(ctx, host, "", false)
}

// SetManual turns "Create the records for me" off for host: Kild leaves its
// records as they are and stops changing them.
func (s *Service) SetManual(ctx context.Context, host string) error {
	if host = Canon(host); host == "" {
		return errors.New("not a domain name")
	}
	all, err := s.Hosts(ctx)
	if err != nil {
		return err
	}
	auto := slices.ContainsFunc(all, func(w *Want) bool { return w.Host == host && w.Auto })
	data, _ := json.Marshal(map[string]any{"host": host, "auto": auto})
	return s.Store.PutRecord(ctx, &store.Record{Kind: KindManual, ID: host, Scope: "instance", Data: data})
}

// byHand reports whether data, a record of KindManual, is about w. The record outlives the
// domain it was made for. A service that once had the name of a machine, or that of all
// automatic domains, does not switch Kild's records of it off.
func byHand(data []byte, w *Want) bool {
	var m struct{ Auto *bool }
	_ = json.Unmarshal(data, &m)
	if m.Auto == nil { // made before that was kept, and before machines had names
		return w.own == nil
	}
	return *m.Auto || !w.Auto
}

// Use picks the provider instance for a zone two of them hold.
func (s *Service) Use(ctx context.Context, zone, instance string) error {
	zone = zoneName(zone)
	zones, _, err := s.Zones(ctx, true)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(zones, func(z ZoneInfo) bool { return z.Zone == zone && z.Instance == instance }) {
		return fmt.Errorf("instance %s holds no zone %s: kild dns zones lists who holds what", instance, zone)
	}
	data, _ := json.Marshal(map[string]string{"Instance": instance})
	if err := s.Store.PutRecord(ctx, &store.Record{Kind: KindChoice, ID: zone, Scope: "instance", Data: data}); err != nil {
		return err
	}
	s.Poke()
	return nil
}

// Drift lists what needs a person: conflicts, hand changes and deletions
// still to do.
func (s *Service) Drift(ctx context.Context) ([]*Managed, error) {
	ms, err := s.listManaged(ctx, KindManaged)
	if err != nil {
		return nil, err
	}
	out := slices.DeleteFunc(ms, func(m *Managed) bool { return m.State != StateConflict && m.State != StateDrift })
	orphans, err := s.listManaged(ctx, KindOrphan)
	if err != nil {
		return nil, err
	}
	for _, o := range orphans {
		o.State = "orphan"
	}
	return append(out, orphans...), nil
}

// ZoneRecord is a record of a zone, saying whether Kild manages it.
type ZoneRecord struct {
	Rec
	Managed bool   `json:"managed" doc:"Kild made it and keeps it."`
	Host    string `json:"host,omitempty" doc:"The domain it is for, when Kild manages it."`
}

// Records lists the zone of host (or the zone named) at its provider.
func (s *Service) Records(ctx context.Context, host string) (*ZoneInfo, []ZoneRecord, error) {
	z, err := s.zoneOf(ctx, Canon(host))
	if err != nil {
		return nil, nil, err
	}
	c, err := s.Components.DNS(z.Instance)
	if err != nil {
		return nil, nil, err
	}
	cctx, cancel := s.callCtx(ctx)
	defer cancel()
	got, err := c.ListRecords(cctx, req(&dnsv1.ListRecordsRequest{Zone: z.Zone}))
	if err != nil {
		return nil, nil, err
	}
	ms, err := s.listManaged(ctx, KindManaged)
	if err != nil {
		return nil, nil, err
	}
	owner := map[string]string{} // name → host
	for _, m := range ms {
		if m.Instance == z.Instance && m.Zone == z.Zone && m.Owned {
			owner[m.Name], owner[markerName(m.Name)] = m.Host, m.Host
		}
	}
	var out []ZoneRecord
	for _, r := range fromProto(got.Msg.GetRecords()) {
		h, ok := owner[r.Name]
		if ok && r.Type == "TXT" {
			_, ok = parseMarker(r.Data)
		} else if ok {
			ok = slices.Contains(addressTypes, r.Type)
		}
		if !ok {
			h = ""
		}
		out = append(out, ZoneRecord{r, ok, h})
	}
	return z, out, nil
}

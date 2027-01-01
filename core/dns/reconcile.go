package dns

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
	dnsv1 "github.com/lu2000luk/kild/gen/kild/dns/v1"
	"github.com/lu2000luk/kild/gen/kild/dns/v1/dnsv1connect"
)

// Managed is record dns.managed: one name Kild looks after in one zone.
type Managed struct {
	Instance      string    `json:"instance"`
	Zone          string    `json:"zone"`
	Name          string    `json:"name"`
	Host          string    `json:"host"`
	ProjectID     string    `json:"projectId,omitempty"`
	EnvironmentID string    `json:"environmentId,omitempty"`
	ResourceID    string    `json:"resourceId,omitempty"`
	Owned         bool      `json:"owned" doc:"Kild wrote the ownership marker, so it may change and delete the records."`
	Records       []Rec     `json:"records,omitempty" doc:"What Kild wrote last."`
	State         string    `json:"state" enum:"pending,created,conflict,drift"`
	Message       string    `json:"message,omitempty" doc:"What is wrong, why and the fix."`
	Found         []Rec     `json:"found,omitempty" doc:"Conflict or drift: what the zone holds instead."`
	Notes         []string  `json:"notes,omitempty" doc:"What the provider changed, e.g. a TTL raised to its minimum."`
	At            time.Time `json:"at"`
}

func req[T any](m *T) *connect.Request[T] { return connect.NewRequest(m) }

// addressTypes are the records that point a name somewhere; Kild compares
// and replaces only these at a name it manages.
var addressTypes = []string{"A", "AAAA", "CNAME", "ALIAS", "ANAME"}

func pointing(rs []Rec) []Rec {
	return slices.DeleteFunc(slices.Clone(rs), func(r Rec) bool { return !slices.Contains(addressTypes, r.Type) })
}

func sameData(typ, a, b string) bool {
	switch typ {
	case "CNAME", "ALIAS", "ANAME", "AAAA":
		return strings.EqualFold(strings.TrimSuffix(a, "."), strings.TrimSuffix(b, "."))
	}
	return a == b
}

func hasRec(rs []Rec, r Rec) bool {
	return slices.ContainsFunc(rs, func(h Rec) bool {
		return h.Type == r.Type && h.Proxied == r.Proxied && sameData(r.Type, h.Data, r.Data)
	})
}

// sameSet compares type, data and proxied, not TTL (providers raise TTLs).
func sameSet(a, b []Rec) bool { return len(a) == len(b) && within(a, b) }

// within: b has every record of a.
func within(a, b []Rec) bool {
	return !slices.ContainsFunc(a, func(r Rec) bool { return !hasRec(b, r) })
}

func describe(rs []Rec, zone string) string {
	parts := make([]string, len(rs))
	for i, r := range rs {
		parts[i] = fmt.Sprintf("%s %s %s", fqdn(r.Name, zone), r.Type, r.Data)
	}
	return strings.Join(parts, "; ")
}

func fqdn(name, zone string) string {
	if name == "@" {
		return zone
	}
	return name + "." + zone
}

// Owner is this instance's owner id, written into every marker; made once
// and kept in record dns.self so a restore keeps it.
func (s *Service) Owner(ctx context.Context) (string, error) {
	s.omu.Lock()
	defer s.omu.Unlock()
	if s.owner != "" {
		return s.owner, nil
	}
	var self struct{ Owner string }
	if rec, err := s.Store.GetRecord(ctx, KindSelf, "owner"); err == nil && json.Unmarshal(rec.Data, &self) == nil && self.Owner != "" {
		s.owner = self.Owner
		return s.owner, nil
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	self.Owner = "k" + hex.EncodeToString(b)
	data, _ := json.Marshal(self)
	if err := s.Store.PutRecord(ctx, &store.Record{Kind: KindSelf, ID: "owner", Scope: "instance", Data: data}); err != nil {
		return "", err
	}
	s.owner = self.Owner
	return s.owner, nil
}

// Pass is what one reconcile pass saw.
type Pass struct {
	Wants   []*Want
	Zones   []ZoneInfo
	Errors  []InstanceError
	Managed []*Managed
	Orphans []*Managed
}

// survey reads everything a pass or a status needs: the wanted hosts with
// their records, the zones, and Kild's records of what it manages.
func (s *Service) survey(ctx context.Context) (*Pass, error) {
	if _, err := s.Owner(ctx); err != nil {
		return nil, err
	}
	zones, errs, err := s.Zones(ctx, false)
	if err != nil {
		return nil, err
	}
	ms, known := s.machines()
	if _, all := s.carriers(); !known || !all { // before Hosts: once known they stay known
		return nil, errMachines
	}
	wants, err := s.Hosts(ctx)
	if err != nil {
		return nil, err
	}
	met, err := s.metMachines(ctx)
	if err != nil {
		return nil, err
	}
	v4, v6, lookup := s.ownAddresses(ctx, met, ms)
	if lookup == nil {
		if err := s.meet(ctx, met, slices.Concat(v4, v6), ms); err != nil {
			return nil, err
		}
	}
	v4, v6 = s.withMachines(v4, v6, ms)
	for _, w := range wants {
		s.plan(ctx, zones, w, v4, v6, ms)
		// Without the server's own address the records would name the nodes alone.
		if lookup != nil && w.own == nil && len(w.Records) > 0 && (w.direct || len(ms) > 0 && (w.Records[0].Type == "A" || w.Records[0].Type == "AAAA")) {
			w.held = fmt.Errorf("the address records stay as they are: this server's own public address is not known right now, because looking up %s (server.public_url) failed: %w; Kild tries again on its own, or set the address so no lookup is needed: kild config set dns.address.ipv4 <your public IPv4>", config.PublicHost(s.Config), lookup)
		}
	}
	p := &Pass{Wants: wants, Zones: zones, Errors: errs}
	if p.Managed, err = s.listManaged(ctx, KindManaged); err != nil {
		return nil, err
	}
	if p.Orphans, err = s.listManaged(ctx, KindOrphan); err != nil {
		return nil, err
	}
	return p, nil
}

func (s *Service) listManaged(ctx context.Context, kind string) ([]*Managed, error) {
	var out []*Managed
	for page := (store.Page{Limit: 1000}); ; {
		l, err := s.Store.ListRecords(ctx, store.RecordFilter{Kind: kind}, page)
		if err != nil {
			return nil, err
		}
		for _, r := range l.Items {
			var m Managed
			if json.Unmarshal(r.Data, &m) == nil {
				out = append(out, &m)
			}
		}
		if l.Next == "" {
			return out, nil
		}
		page.After = l.Next
	}
}

func (s *Service) putManaged(ctx context.Context, kind string, m *Managed) error {
	m.At = s.Now()
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return s.Store.PutRecord(ctx, &store.Record{Kind: kind, ID: managedID(m.Instance, m.Zone, m.Name), Scope: "zone", ScopeID: zoneKey(m.Instance, m.Zone), Data: data})
}

func (s *Service) dropManaged(ctx context.Context, kind string, m *Managed) error {
	err := s.Store.DeleteRecord(ctx, kind, managedID(m.Instance, m.Zone, m.Name))
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

// ReconcileAll runs passes over every zone that has records to keep until no
// revision lands during one (so a domain removed mid-pass is deleted in the
// same call). force skips the backoff of failing zones.
func (s *Service) ReconcileAll(ctx context.Context, force bool) error {
	var err error
	for range 3 {
		g := s.gen.get()
		err = s.reconcile(ctx, force, "", nil)
		if s.gen.get() == g {
			break
		}
	}
	return err
}

// reconcile runs one pass; only limits it to a zone key, repair to hosts
// whose hand-changed records go back.
func (s *Service) reconcile(ctx context.Context, force bool, only string, repair map[string]bool) error {
	p, err := s.survey(ctx)
	if err != nil {
		return err
	}
	byZone := map[string][]*Want{}
	keep := map[string]bool{}  // hosts whose records stay as they are this pass
	held := map[string]error{} // and why, for zones to try again soon
	own := map[string]bool{}   // names of machines: one that moves to another zone stays theirs meanwhile
	for _, w := range p.Wants {
		if own[w.Host] = w.own != nil; own[w.Host] && w.Zone != nil && !slices.ContainsFunc(p.Managed, func(m *Managed) bool {
			return m.Host == w.Host && m.Instance == w.Zone.Instance && m.Zone == w.Zone.Zone && m.State == StateCreated
		}) {
			keep[w.Host] = true // where it was, until it is in its new zone
		}
		switch {
		case w.Zone == nil:
		case w.State == "" && w.held != nil:
			keep[w.Host], held[zoneKey(w.Zone.Instance, w.Zone.Zone)] = true, w.held
		case w.State == "":
			k := zoneKey(w.Zone.Instance, w.Zone.Zone)
			byZone[k] = append(byZone[k], w)
		default: // manual, ambiguous, error: no writes, and no deletions
			keep[w.Host] = true
		}
	}
	if only == "" {
		s.setTLS(p.Wants)
	}
	var errs []error
	for _, z := range p.Zones {
		k := zoneKey(z.Instance, z.Zone)
		mine := slices.DeleteFunc(slices.Clone(p.Managed), func(m *Managed) bool { return zoneKey(m.Instance, m.Zone) != k })
		orphans := slices.DeleteFunc(slices.Clone(p.Orphans), func(m *Managed) bool { return zoneKey(m.Instance, m.Zone) != k })
		if (only != "" && k != only) || len(byZone[k])+len(mine)+len(orphans) == 0 && held[k] == nil {
			continue
		}
		if !force && !s.due(k) {
			continue
		}
		if err := cmp.Or(s.reconcileZone(ctx, z, byZone[k], keep, own, mine, orphans, repair), held[k]); err != nil {
			s.failed(ctx, z, err)
			errs = append(errs, fmt.Errorf("%s at %s: %w", z.Zone, z.InstanceName, err))
			continue
		}
		s.backoff.Delete(k)
	}
	return errors.Join(errs...)
}

func (s *Service) due(k string) bool {
	v, ok := s.backoff.Load(k)
	return !ok || !s.Now().Before(v.(*retry).next)
}

// RetryAt is when a failing zone is tried again (zero: not failing).
func (s *Service) RetryAt(instance, zone string) time.Time {
	if v, ok := s.backoff.Load(zoneKey(instance, zone)); ok {
		return v.(*retry).next
	}
	return time.Time{}
}

// failed backs a zone off: 5 s doubling to dns.retry.max, or longer when
// the provider's Retry-After asks.
func (s *Service) failed(ctx context.Context, z ZoneInfo, err error) {
	k := zoneKey(z.Instance, z.Zone)
	v, _ := s.backoff.LoadOrStore(k, &retry{})
	r := v.(*retry)
	s.zmu.Lock()
	r.attempts++
	n := r.attempts
	d := min(5*time.Second<<min(n-1, 20), SetBackoffMax.Get(s.Config, config.Instance))
	if ra := retryAfter(err); ra > d {
		d = ra
	}
	r.next = s.Now().Add(d)
	s.zmu.Unlock()
	s.Log.Warn("dns: zone failed", "zone", z.Zone, "instance", z.Instance, "attempt", n, "retry_in", d, "err", err)
	if n == int(SetFailingAfter.Get(s.Config, config.Instance)) {
		s.notify(ctx, notify.Notification{Event: "dns.failing", Severity: notify.Warning,
			Title: fmt.Sprintf("DNS provider %s keeps failing for %s", z.InstanceName, z.Zone),
			Body:  errText(err) + "\n\nKild retries on its own; records wait to be written or deleted until it works.",
			Link:  "/settings/domains", DedupKey: "dns.failing:" + k})
	}
}

// retryAfter reads the wait a provider asked for (connect metadata Retry-After, seconds).
func retryAfter(err error) time.Duration {
	var ce *connect.Error
	if errors.As(err, &ce) {
		if n, e := strconv.Atoi(ce.Meta().Get("Retry-After")); e == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return 0
}

func (s *Service) notify(ctx context.Context, n notify.Notification) {
	if s.Notify == nil {
		return
	}
	if err := s.Notify.Send(ctx, n); err != nil {
		s.Log.Warn("dns: notify failed", "event", n.Event, "err", err)
	}
}

type dnsClient = dnsv1connect.DNSServiceClient

// reconcileZone converges one zone under its lock.
func (s *Service) reconcileZone(ctx context.Context, z ZoneInfo, wants []*Want, keep, own map[string]bool, mine, orphans []*Managed, repair map[string]bool) (err error) {
	defer s.lock(zoneKey(z.Instance, z.Zone))()
	byName := map[string]*Managed{}
	for _, m := range mine {
		byName[m.Name] = m
	}
	wanted := map[string]bool{}
	for _, wt := range wants {
		wanted[wt.Name] = true
	}
	// Names no longer wanted become tombstones (dns.orphan) before any call,
	// so an outage cannot lose them; tombstones go once their records do.
	var gone []*Managed
	for _, o := range orphans {
		if wanted[o.Name] {
			if err := s.dropManaged(ctx, KindOrphan, o); err != nil { // wanted again: the pass below takes it over
				return err
			}
			continue
		}
		gone = append(gone, o)
	}
	for _, m := range mine {
		if wanted[m.Name] || keep[m.Host] {
			continue
		}
		if m.Owned {
			m.State, m.Message = StatePending, "Kild deletes these records at the next check."
			if err := s.putManaged(ctx, KindOrphan, m); err != nil {
				return err
			}
			gone = append(gone, m)
		}
		if err := s.dropManaged(ctx, KindManaged, m); err != nil {
			return err
		}
		if !own[m.Host] {
			s.note(nil, m.Host, false)
		}
	}

	c, err := s.Components.DNS(z.Instance)
	if err != nil {
		return err
	}
	cctx, cancel := s.callCtx(ctx)
	got, err := c.ListRecords(cctx, req(&dnsv1.ListRecordsRequest{Zone: z.Zone}))
	cancel()
	if err != nil {
		return err
	}
	have := map[string][]Rec{}
	for _, r := range fromProto(got.Msg.GetRecords()) {
		have[r.Name] = append(have[r.Name], r)
	}
	batch := int(SetBatch.Get(s.Config, config.Instance))
	if mb := int(z.Caps.GetMaxBatch()); mb > 0 && mb < batch {
		batch = mb
	}
	w := &writer{s: s, c: c, zone: z.Zone, batch: batch}
	if err := s.remove(ctx, w, have, gone); err != nil {
		return err
	}

	// 2. Work out each wanted name.
	type step struct {
		want   *Want
		m      *Managed
		marker *Rec  // to write first
		write  []Rec // then these
		stale  []Rec // and drop these (types no longer wanted)
	}
	var steps []*step
	for _, wt := range wants {
		recs, marker := wt.Records[:len(wt.Records)-1], wt.Records[len(wt.Records)-1]
		m := byName[wt.Name]
		if m == nil {
			m = &Managed{Instance: z.Instance, Zone: z.Zone, Name: wt.Name}
		}
		m.Host, m.ProjectID, m.EnvironmentID, m.ResourceID = wt.Host, wt.ProjectID, wt.EnvironmentID, wt.ResourceID
		half := m.State == StatePending // the last write failed: any part of m.Records may be there
		m.State, m.Found, m.Message, m.Notes = "", nil, "", nil
		st := &step{want: wt, m: m}
		steps = append(steps, st)
		rel := pointing(have[wt.Name])
		var mk *Marker
		var mkData string
		for _, r := range have[marker.Name] {
			if r.Type == "TXT" {
				if v, ok := parseMarker(r.Data); ok {
					mk, mkData = &v, r.Data
				}
			}
		}
		if mk != nil && mk.Owner != s.owner {
			m.Owned, m.State, m.Found = false, StateConflict, rel
			m.Message = fmt.Sprintf("Another Kild server (owner %s) manages %s: its marker record %s TXT says so. Kild leaves it alone. Remove the domain there first, or delete that server's records and the marker, then press Repair.",
				mk.Owner, wt.Host, fqdn(marker.Name, z.Zone))
			continue
		}
		owned := mk != nil || m.Owned
		if mk == nil || mkData != marker.Data {
			st.marker = &marker
		}
		switch {
		case !owned && len(rel) == 0:
			st.write = recs
		case !owned && sameSet(rel, recs):
			// already right: adopt it by writing the marker only
		case !owned:
			st.marker = nil
			m.State, m.Found = StateConflict, rel
			m.Message = fmt.Sprintf("A record Kild did not create is in the way: %s. Kild never changes records it did not make. Delete it at your DNS provider (or in Settings › Domains and DNS) and Kild creates %s at the next check; or keep it and manage this domain's records by hand: kild dns manual %s.",
				describe(rel, z.Zone), describe(recs, z.Zone), wt.Host)
		case sameSet(rel, recs):
		case len(rel) == 0:
			st.write = recs
			if len(m.Records) > 0 && !half {
				s.notify(ctx, notify.Notification{Event: "dns.drift", Severity: notify.Warning, Title: "DNS records of " + wt.Host + " were deleted by hand; Kild recreated them",
					Body: describe(recs, z.Zone), ProjectID: wt.ProjectID, EnvironmentID: wt.EnvironmentID, ResourceID: wt.ResourceID, DedupKey: "dns.drift:" + wt.Host})
				m.Notes = append(m.Notes, "Recreated: the records had been deleted by hand.")
			}
		case sameSet(rel, m.Records) || half && within(rel, m.Records) || repair[wt.Host] || SetDrift.Get(s.Config, config.Instance) == "repair":
			// what Kild wrote last (the wanted value moved), or a repair
			st.write = recs
			for _, r := range rel {
				if !slices.ContainsFunc(recs, func(x Rec) bool { return x.Type == r.Type }) {
					st.stale = append(st.stale, r)
				}
			}
		default:
			m.State, m.Found = StateDrift, rel
			m.Message = fmt.Sprintf("Someone changed this domain's records by hand: the zone holds %s, Kild wrote %s. Press Repair (kild dns repair %s) to put Kild's back, or set dns.drift to repair to do it on its own.",
				describe(rel, z.Zone), describe(recs, z.Zone), wt.Host)
			s.notify(ctx, notify.Notification{Event: "dns.drift", Severity: notify.Warning, Title: "DNS records of " + wt.Host + " were changed by hand",
				Body: m.Message, ProjectID: wt.ProjectID, EnvironmentID: wt.EnvironmentID, ResourceID: wt.ResourceID, DedupKey: "dns.drift:" + wt.Host})
		}
		if m.State == StateConflict {
			s.notify(ctx, notify.Notification{Event: "dns.conflict", Severity: notify.Warning, Title: "A DNS record is in the way of " + wt.Host,
				Body: m.Message, ProjectID: wt.ProjectID, EnvironmentID: wt.EnvironmentID, ResourceID: wt.ResourceID, DedupKey: "dns.conflict:" + wt.Host})
		}
		if m.State != StateConflict && m.State != StateDrift || st.write != nil {
			m.State = StatePending
			for _, r := range st.write { // with what was there before, until all of it is written
				if !hasRec(m.Records, r) {
					m.Records = append(m.Records, r)
				}
			}
		}
	}

	// Whatever happens below, each name's state is saved.
	defer func() {
		for _, st := range steps {
			if err != nil && st.m.State == StatePending {
				st.m.Message = "Waiting for " + z.InstanceName + ": " + errText(err) + " Kild retries on its own."
			}
			if e := s.putManaged(ctx, KindManaged, st.m); e != nil && err == nil {
				err = e
			}
			s.note(st.want, st.m.Host, st.m.State == StateCreated)
		}
	}()

	// 3. Stale types, markers, then records.
	var stale, markers, records []Rec
	for _, st := range steps {
		stale = append(stale, st.stale...)
		if st.marker != nil && st.m.State == StatePending {
			markers = append(markers, *st.marker)
		}
		records = append(records, st.write...)
	}
	if len(stale) > 0 {
		if err := w.del(ctx, stale); err != nil {
			return err
		}
	}
	if len(markers) > 0 {
		if _, err := w.set(ctx, markers); err != nil {
			return err
		}
	}
	for _, st := range steps {
		if st.m.State == StatePending {
			st.m.Owned = true
			if e := s.putManaged(ctx, KindManaged, st.m); e != nil {
				return e
			}
			if !s.Created(ctx, st.m.Host) { // a machine has its name already while the provider writes it
				s.note(st.want, st.m.Host, false)
			}
		}
	}
	var notes []string
	if len(records) > 0 {
		var err error
		if notes, err = w.set(ctx, records); err != nil {
			return err
		}
	}
	for _, st := range steps {
		if st.m.State != StatePending {
			continue
		}
		st.m.State = StateCreated
		if st.write != nil {
			st.m.Records = w.written(st.write)
			st.m.Notes = append(st.m.Notes, notesFor(notes, st.want.Name)...)
		} else if len(st.m.Records) == 0 {
			st.m.Records = st.want.Records[:len(st.want.Records)-1]
		}
	}
	return nil
}

// notesFor picks the provider's notes that name a record.
func notesFor(notes []string, name string) []string {
	var out []string
	for _, n := range notes {
		if strings.HasPrefix(n, name+" ") {
			out = append(out, n)
		}
	}
	return out
}

// remove deletes the records and then the markers of names no longer
// wanted; what the provider refuses stays as a tombstone (dns.orphan).
func (s *Service) remove(ctx context.Context, w *writer, have map[string][]Rec, gone []*Managed) error {
	if len(gone) == 0 {
		return nil
	}
	var recs, markers []Rec
	for _, m := range gone {
		for _, r := range pointing(have[m.Name]) {
			if hasRec(m.Records, r) { // only what Kild wrote
				recs = append(recs, r)
			}
		}
		for _, r := range have[markerName(m.Name)] {
			if v, ok := parseMarker(r.Data); r.Type == "TXT" && ok && v.Owner == s.owner {
				markers = append(markers, r)
			}
		}
	}
	err := w.del(ctx, recs)
	if err == nil {
		err = w.del(ctx, markers)
	}
	for _, m := range gone {
		if err != nil {
			m.Message = "Kild could not delete these records yet: " + errText(err) + " It retries on its own."
			if e := s.putManaged(ctx, KindOrphan, m); e != nil {
				return e
			}
		} else if e := s.dropManaged(ctx, KindOrphan, m); e != nil {
			return e
		}
	}
	return err
}

// writer sends records in batches of at most batch.
type writer struct {
	s     *Service
	c     dnsClient
	zone  string
	batch int
	ttls  map[string]uint32 // name|type → the TTL the provider kept
}

func (w *writer) set(ctx context.Context, rs []Rec) ([]string, error) {
	var notes []string
	for _, chunk := range sets(rs, w.batch) {
		cctx, cancel := w.s.callCtx(ctx)
		res, err := w.c.UpsertRecords(cctx, req(&dnsv1.UpsertRecordsRequest{Zone: w.zone, Records: toProto(chunk)}))
		cancel()
		if err != nil {
			return notes, err
		}
		notes = append(notes, res.Msg.GetNotes()...)
		for _, r := range res.Msg.GetRecords() {
			if w.ttls == nil {
				w.ttls = map[string]uint32{}
			}
			w.ttls[r.GetName()+"|"+strings.ToUpper(r.GetType())] = r.GetTtlSeconds()
		}
	}
	return notes, nil
}

// sets splits rs into calls of at most batch records, never within one name
// and type: a call replaces all of those, so a second one would drop the first's.
func sets(rs []Rec, batch int) [][]Rec {
	var out [][]Rec
	for i := 0; i < len(rs); {
		n := i + 1
		for n < len(rs) && rs[n].Name == rs[i].Name && rs[n].Type == rs[i].Type {
			n++
		}
		if last := len(out) - 1; last >= 0 && len(out[last])+n-i <= batch {
			out[last] = append(out[last], rs[i:n]...)
		} else {
			out = append(out, slices.Clone(rs[i:n]))
		}
		i = n
	}
	return out
}

// written is rs with the TTLs the provider kept.
func (w *writer) written(rs []Rec) []Rec {
	out := slices.Clone(rs)
	for i, r := range out {
		if t, ok := w.ttls[r.Name+"|"+r.Type]; ok && t > 0 {
			out[i].TTL = t
		}
	}
	return out
}

func (w *writer) del(ctx context.Context, rs []Rec) error {
	for chunk := range slices.Chunk(rs, w.batch) {
		cctx, cancel := w.s.callCtx(ctx)
		_, err := w.c.DeleteRecords(cctx, req(&dnsv1.DeleteRecordsRequest{Zone: w.zone, Records: toProto(chunk)}))
		cancel()
		if err != nil {
			return err
		}
	}
	return nil
}

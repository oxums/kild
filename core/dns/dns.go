// Package dns is the core's side of DNS providers (dns/*, D201): it works out
// the records every custom domain needs from the head revisions, writes them
// through the provider that holds the domain's zone, and keeps them true.
//
// Ownership follows external-dns' TXT registry: beside every name Kild
// manages sits a TXT record at _kild.<name> ("heritage=kild,kild/owner=<this
// instance>,kild/resource=<id>"). Kild changes or deletes a record only when
// that marker is there and names this instance; a record at a wanted name
// without it is a conflict, reported with the record and both fixes, never
// overwritten. A marker is written before its records and deleted after
// them, so a record Kild made never stands without one.
//
// The reconciler is level-triggered: each pass reads the wanted records from
// the heads, the zone from the provider and what Kild wrote last (record
// dns.managed), and converges. It runs after every applied revision, every
// dns.reconcile.interval, and on demand; one pass per zone at a time. A
// failed pass leaves the zone to the next one, after a backoff that honours
// the provider's Retry-After. Deletions a provider could not take stay as
// tombstones (record dns.orphan), retried and listed.
package dns

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/certs"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/flags"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/gen/kild/dns/v1/dnsv1connect"
)

// Kind is the component kind of DNS providers.
const Kind = "dns"

// Record kinds.
const (
	KindManaged = "dns.managed" // id: instance|zone|name, scope "zone" (instance|zone)
	KindOrphan  = "dns.orphan"  // a deletion still to do; same ids
	KindChoice  = "dns.choice"  // id: zone name → the instance that holds it, when two do
	KindManual  = "dns.manual"  // id: host → the owner turned "Create the records for me" off
	KindSelf    = "dns.self"    // id "owner": this instance's owner id, written into markers; id "machines": every address a node ever served at
)

// States of a managed name.
const (
	StatePending   = "pending"   // being written, or waiting for the provider
	StateCreated   = "created"   // the provider holds the records
	StateConflict  = "conflict"  // a record Kild did not make is in the way
	StateDrift     = "drift"     // someone changed Kild's records by hand
	StateError     = "error"     // the records cannot be worked out (no address for an apex)
	StateAmbiguous = "ambiguous" // two providers hold the zone: pick one
	StateManual    = "manual"    // the owner manages the records by hand
)

var grp = config.GroupOf("DNS")

var (
	Flag = flags.Define("dns", true, flags.Beta, "DNS providers",
		"Connect a DNS provider (dns/*) so Kild creates and repairs the records of custom domains, gets wildcard certificates through DNS-01, and keeps automatic domains in your own zone.")

	SetInterval = config.NewDuration("dns.reconcile.interval", 15*time.Minute, config.UnitOf("ms"), config.Range(60_000, 7*24*3_600_000), grp,
		config.Desc("Check records every", "How often Kild compares every connected zone with the records it should hold and repairs what it may. It also checks after every applied change."))
	SetDrift = config.NewEnum("dns.drift", "report", []string{"report", "repair"}, grp,
		config.Desc("Records changed by hand", "report: a record Kild made whose value someone changed is shown as drifted, with Repair. repair: Kild puts its value back at the next check. A record deleted by hand is always recreated."))
	SetTTL = config.NewInt("dns.record.ttl", 300, config.UnitOf("s"), config.Range(1, 86_400), grp,
		config.Desc("Record TTL", "The TTL of the records Kild writes. Providers raise it to their minimum when it is lower (Cloudflare 60 s, DigitalOcean 30 s)."))
	SetPropagation = config.NewDuration("dns.propagation.timeout", 10*time.Minute, config.UnitOf("ms"), config.Range(10_000, 24*3_600_000), grp,
		config.Desc("Propagation timeout", "How long a new record may take to be visible in public DNS before the domain shows a warning, and how long the router waits for a DNS-01 challenge record."))
	SetBatch = config.NewInt("dns.batch.max", 100, config.Range(1, 1000), grp, config.IsAdvanced(),
		config.Desc("Records per provider call", "The most records Kild sends in one write; lower it if a provider refuses large batches. The provider's own limit wins when lower."))
	SetProxied = config.NewBool("dns.cloudflare.proxied", false, grp,
		config.Desc("Cloudflare proxy (orange cloud)", "Write Cloudflare records proxied. Off by default: behind the proxy, Let's Encrypt's HTTP and TLS-ALPN challenges reach Cloudflare instead of this server, so Kild then gets those domains' certificates through DNS-01, and the router sees Cloudflare's addresses as clients."))
	SetIPv4 = config.NewString("dns.address.ipv4", "", grp,
		config.Desc("Public IPv4 addresses", "Comma-separated addresses for A records (a zone apex without an alias type, automatic domains). Empty: what server.public_url's host resolves to."))
	SetIPv6 = config.NewString("dns.address.ipv6", "", grp,
		config.Desc("Public IPv6 addresses", "Comma-separated addresses for AAAA records. Empty: what server.public_url's host resolves to."))
	SetAutoZone = config.NewString("domains.auto.zone", "", grp,
		config.Desc("Automatic domains in your zone", "A connected zone that holds ui.forms.domains.base, e.g. example.com for apps.example.com. Kild then keeps the wildcard record *.<base> pointing at this server and gets one wildcard certificate for it through DNS-01, so new generated domains work at once. Empty: off."))
	SetZonesTTL = config.NewDuration("dns.zones.cache", 5*time.Minute, config.UnitOf("ms"), config.Range(0, 24*3_600_000), grp, config.IsAdvanced(),
		config.Desc("Zone list cache", "How long the list of zones each provider reaches is reused before Kild asks again."))
	SetCallTimeout = config.NewDuration("dns.call.timeout", 30*time.Second, config.UnitOf("ms"), config.Range(1000, 600_000), grp, config.IsAdvanced(),
		config.Desc("Provider call timeout", "How long one call to a DNS provider may take."))
	SetBackoffMax = config.NewDuration("dns.retry.max", 15*time.Minute, config.UnitOf("ms"), config.Range(1000, 24*3_600_000), grp, config.IsAdvanced(),
		config.Desc("Longest retry wait", "A zone whose provider failed is tried again after a wait that doubles from 5 s up to this (or what the provider's Retry-After asks, when longer)."))
	SetFailingAfter = config.NewInt("dns.failing.after", 3, config.Range(1, 100), grp, config.IsAdvanced(),
		config.Desc("Tell admins after", "How many failed checks in a row of one zone send the dns.failing notification."))
	SetCAIdentity = config.NewString("dns.caa.issuer", "letsencrypt.org", grp, config.IsAdvanced(),
		config.Desc("Certificate authority's CAA name", "The issuer domain a CAA record must allow for the router's certificates (letsencrypt.org for Let's Encrypt, sectigo.com for ZeroSSL). Kild warns when a zone's CAA records leave it out."))
)

func init() {
	for _, e := range []notify.EventType{
		{Name: "dns.conflict", Group: "Networking", Title: "DNS record in the way", Description: "A record Kild did not make sits where a custom domain needs its own; Kild leaves it alone.", Severity: notify.Warning},
		{Name: "dns.drift", Group: "Networking", Title: "DNS record changed by hand", Description: "A record Kild manages was changed or deleted outside Kild.", Severity: notify.Warning},
		{Name: "dns.failing", Group: "Networking", Title: "DNS provider failing", Description: "A DNS provider kept failing, so records wait to be written or deleted.", Severity: notify.Warning},
	} {
		notify.RegisterEvent(e)
	}
}

// Components reaches dns/* instances.
type Components interface {
	Instances(ctx context.Context, kind string) ([]*domain.ComponentInstance, error)
	DNS(id string) (dnsv1connect.DNSServiceClient, error)
	// Config is an instance's component id and full config, secrets
	// included, for the router's DNS-01 solver. Never shown to anyone.
	Config(id string) (string, json.RawMessage, error)
}

// Resolver is the part of *net.Resolver the visibility check needs.
type Resolver = certs.Resolver

// Service is the DNS reconciler.
type Service struct {
	Store      store.Store
	Config     *config.Resolver
	Components Components
	Notify     notify.Sender // nil: nobody is told
	Resolver   Resolver
	Log        *slog.Logger
	Now        func() time.Time
	// Resync asks the routers for new route tables (deploy.Engine.ResyncRoutes).
	Resync func()
	// Machines are the other machines that serve public traffic (D356), nil:
	// none. false: not known yet, just after a start, so nothing is changed.
	Machines func() ([]Machine, bool)
	// Carriers are the machines that public ports of services can go through (D436),
	// nil: none. false: not known yet which of them have one now.
	Carriers func() ([]Carrier, bool)
	// Served are the names that lead to something on this server now, also what no
	// revision knows of: sandboxes, TCP addresses, Kild through a tunnel (nil: none).
	Served func(ctx context.Context) (map[string]bool, error)
	// Probe checks host's certificate (nil: a TLS dial to host:443).
	Probe func(ctx context.Context, host string) error

	locks    sync.Map // zone key → *sync.Mutex
	poke     chan struct{}
	gen      chanCounter
	omu      sync.Mutex // one Owner at a time, also while it is written
	zmu      sync.Mutex // never held over a write: OwnNames takes it in the middle of one
	zones    []ZoneInfo
	zoneErrs []InstanceError
	zonesAt  time.Time
	backoff  sync.Map // zone key → *retry
	owner    string
	tls      map[string]tlsEntry
	made     map[string]bool // a machine's own name (Carrier) → its records are in the zone, as the last pass left them; nil: nobody asked yet
}

type retry struct {
	attempts int
	next     time.Time
}

// chanCounter counts applied revisions, so a pass knows one landed while it ran.
type chanCounter struct {
	mu sync.Mutex
	n  uint64
}

func (c *chanCounter) add() {
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
}

func (c *chanCounter) get() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// New fills defaults and follows applied revisions.
func New(s *Service) *Service {
	if s.Log == nil {
		s.Log = slog.Default()
	}
	if s.Now == nil {
		s.Now = time.Now
	}
	s.Log = s.Log.With("area", "dns")
	s.poke = make(chan struct{}, 1)
	if s.Store != nil {
		s.Store.AfterCommit(s.onCommit)
	}
	return s
}

// onCommit pokes the loop when a revision is applied (never blocks).
func (s *Service) onCommit(c store.Commit) {
	for _, e := range c.Events {
		if e.Kind == "revision.created" || e.Kind == "environment.deleted" || e.Kind == "project.deleted" {
			s.gen.add()
			s.Poke()
			return
		}
	}
}

// Poke asks for a pass soon.
func (s *Service) Poke() {
	select {
	case s.poke <- struct{}{}:
	default:
	}
}

// Run reconciles every zone after start, on every poke and every
// dns.reconcile.interval, until ctx ends.
func (s *Service) Run(ctx context.Context) {
	wait := 5 * time.Second // let components start first
	waits := false
	for {
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-s.poke:
			t.Stop()
		case <-t.C:
		}
		if Flag.On(s.Config, config.Instance) {
			was := waits
			waits = errors.Is(s.ReconcileAll(ctx, false), errMachines) // other failures are kept per zone (backoff, states, notifications)
			if waits && !was {
				s.Log.Warn("no DNS records change", "err", errMachines)
			}
		}
		wait = SetInterval.Get(s.Config, config.Instance)
		// A due retry comes sooner than the interval.
		s.backoff.Range(func(_, v any) bool {
			if d := v.(*retry).next.Sub(s.Now()); d > 0 && d < wait {
				wait = d
			}
			return true
		})
		if d := s.nextSilent(); d > 0 && d < wait {
			wait = d
		}
	}
}

func (s *Service) lock(key string) func() {
	m, _ := s.locks.LoadOrStore(key, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func (s *Service) callCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, SetCallTimeout.Get(s.Config, config.Instance))
}

// zoneKey names a zone at one provider instance.
func zoneKey(instance, zone string) string { return instance + "|" + zone }

func managedID(instance, zone, name string) string { return zoneKey(instance, zone) + "|" + name }

func splitList(s string) []string {
	var out []string
	for v := range strings.SplitSeq(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

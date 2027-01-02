// Package tcphttp carries a service's public TCP and UDP ports over HTTPS (D324
// to D330, D508, docs/31-tcp-over-http-plan.md): an address per port that the kild-tcp
// program (tools/kild-tcp) opens as a port on someone's own machine, for
// networks where only HTTPS gets out.
//
// An address is a record (tcphttp.address) whose id is its slug (pg-7k2xq9ab).
// Like share links it takes effect at once and is audited, since it does not
// change what runs. It answers on a name of its own under the automatic
// domains, or at /tcp/<id> on Kild's own address (tcp_http.form).
//
// Kild itself is the WebSocket's other end in both forms. Routers forward a
// host's requests here (core_stream routes, added by Routes), so every router
// serves addresses the same way, the access policy is checked in one place
// with the freshest state, and a change of it closes open connections. The
// service's endpoints are the ones its port's route has, sleeping ones
// (the activator) included, kept from the last route table.
package tcphttp

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/oxums/kild/core/challenge"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/router"
	"github.com/oxums/kild/core/router/gate"
	"github.com/oxums/kild/core/store"
	ingressv1 "github.com/oxums/kild/gen/kild/ingress/v1"
)

// Kind is the record kind of addresses (id = the slug, scope environment).
const Kind = "tcphttp.address"

// RoutePrefix starts an address's route id ("tcp:<id>").
const RoutePrefix = "tcp:"

// What an address carries.
const (
	ProtoTCP = "tcp"
	ProtoUDP = "udp"
)

// Address is a TCP or UDP address as stored.
type Address struct {
	ID            string     `json:"id" doc:"Its slug, in the address itself."`
	ProjectID     string     `json:"projectId"`
	EnvironmentID string     `json:"environmentId"`
	ResourceID    string     `json:"resourceId"`
	Protocol      string     `json:"protocol" enum:"tcp,udp" doc:"What the port speaks."`
	PublicPort    int        `json:"publicPort" doc:"The service's public port it carries."`
	Port          int        `json:"port" doc:"The port inside the service when the address was made; kild-tcp opens the same one locally unless told otherwise."`
	Router        string     `json:"router,omitempty"`
	Form          string     `json:"form" enum:"host,path" doc:"host: a name of its own on the router. path: /tcp/<id> on Kild's own address."`
	Why           string     `json:"why,omitempty" doc:"Why it has this form."`
	Host          string     `json:"host,omitempty" doc:"Form host: its name."`
	Note          string     `json:"note,omitempty" doc:"Who or what it is for."`
	Disabled      bool       `json:"disabled" doc:"Switched off: refuses everyone until switched on again."`
	CreatedBy     string     `json:"createdBy,omitempty"`
	CreatedAt     time.Time  `json:"createdAt"`
	LastUsedAt    *time.Time `json:"lastUsedAt,omitempty"`
	LastUsedBy    string     `json:"lastUsedBy,omitempty" doc:"Who last connected: an email, a machine token's name, or an address when no sign-in was needed."`
	Connections   int64      `json:"connections" doc:"Connections carried so far."`
	BytesIn       int64      `json:"bytesIn" doc:"Bytes from clients to the service."`
	BytesOut      int64      `json:"bytesOut" doc:"Bytes from the service to clients."`
	Dropped       int64      `json:"dropped" doc:"UDP: datagrams Kild did not pass on, because the line to the client was too slow for them (tcp_http.udp_max_delay) or they were too long for the service's network."`
}

// key is the port it carries.
func (a *Address) key() portKey { return portKey{a.ResourceID, a.Protocol, a.PublicPort} }

// up is its protocol in a sentence.
func (a *Address) up() string { return strings.ToUpper(a.Protocol) }

func (a *Address) subprotocol() string {
	if a.Protocol == ProtoUDP {
		return SubprotocolUDP
	}
	return Subprotocol
}

// Conn is an open connection.
type Conn struct {
	Who      string    `json:"who" doc:"An email, a machine token's name, or the client's address when no sign-in was needed."`
	IP       string    `json:"ip"`
	Since    time.Time `json:"since"`
	BytesIn  int64     `json:"bytesIn"`
	BytesOut int64     `json:"bytesOut"`
	Dropped  int64     `json:"dropped" doc:"UDP: datagrams Kild did not pass on."`
}

// Problem is an error with an HTTP status and a fix.
type Problem struct {
	Status              int
	Code, Title, Detail string
}

func (p *Problem) Error() string                          { return p.Title + ": " + p.Detail }
func (p *Problem) Problem() (int, string, string, string) { return p.Status, p.Code, p.Title, p.Detail }

func problem(status int, code, title, detail string) *Problem {
	return &Problem{Status: status, Code: code, Title: title, Detail: detail}
}

// Deps are what the core wires in (core/api).
type Deps struct {
	// Access is the policy's check for a whole service (core/access
	// TCPCheck), nil when it is public; false: it could not be read.
	Access func(ctx context.Context, m deploy.RouteMeta, res *domain.Resource) (json.RawMessage, bool)
	// Member reports whether a Kild account signed in with method may still
	// open services of an environment.
	Member func(ctx context.Context, envID, userID, method string) (bool, error)
	Keys   func(ctx context.Context, pids []string) (map[string][]gate.Key, error)
	// Rules are the service's connection rules, for the path form (edge.UpgradeGate).
	Rules func(ctx context.Context, routeID string, m deploy.RouteMeta, res *domain.Resource) ([]router.Rule, string)
	// Pages serves the sign-in pages (challenge.ServeVisit).
	Pages func(w http.ResponseWriter, r *http.Request, v challenge.Visit)
	// Core is where routers reach this package (the reserved-path server) and
	// the token they send.
	Core func() (addr, token string)
	// Reserved is router.reserved_path.
	Reserved func() string
	// Chain is an environment's config chain.
	Chain func(ctx context.Context, projectID, envID string) config.Chain
	// Used is called for every connection that ended (the access log).
	Used func(a *Address, deployment string, c Conn, took time.Duration, status int, userAgent string)
	// Changed tells open dashboards that an environment's addresses changed.
	Changed func(envID, id string)
	// Resync sends the routers their tables again.
	Resync func()
	// State is how the service behind a public port is (StateRunning…), "" when nobody can say.
	State func(ctx context.Context, m deploy.RouteMeta, proto string, publicPort int) string
	// Refused is told that nothing listened on a service's own port just now.
	Refused func(resourceID string, port int)
	// Held says that a service that is gone may come back, so that its addresses
	// stay (D379). nil: none does.
	Held func(ctx context.Context, envID, resourceID string) bool
	// Lookup resolves a name (net.DefaultResolver).
	Lookup func(ctx context.Context, host string) ([]string, error)
}

type portKey struct {
	resource, proto string
	port            int
}

// keyOf is the port a layer 4 route serves.
func keyOf(r *ingressv1.L4Route) portKey { return portKey{r.ResourceId, r.Protocol, int(r.Port)} }

// target is where a public port's connections go, from the last route table.
type target struct {
	meta deploy.RouteMeta
	l4   *ingressv1.L4Route
	next atomic.Uint64

	refused *atomic.Int64 // UDP: when its port last answered that nobody listens; 0 once somebody was heard (unix nanoseconds)
}

// Service keeps addresses and carries their connections.
type Service struct {
	st  store.Store
	cfg *config.Resolver
	log *slog.Logger
	d   Deps
	Now func() time.Time

	gate *gate.Gate // rate limits of the path form

	mu      sync.Mutex
	targets map[portKey]*target
	built   bool                      // a route table was seen since the start
	open    map[string]map[*conn]bool // address id → its connections
	usage   map[string]*use           // address id → not yet written
	closing bool
	telling map[string]bool // addresses whose open dashboards hear of it shortly
	last    []*Address      // as read for the last route table
}

type use struct {
	conns, in, out, dropped int64
	at                      time.Time
	by                      string
}

// New builds the service.
func New(st store.Store, cfg *config.Resolver, log *slog.Logger, d Deps) *Service {
	if log == nil {
		log = slog.Default()
	}
	if d.Lookup == nil {
		d.Lookup = net.DefaultResolver.LookupHost
	}
	s := &Service{st: st, cfg: cfg, log: log.With("area", "tcphttp"), d: d, Now: time.Now, gate: gate.New(),
		targets: map[portKey]*target{}, open: map[string]map[*conn]bool{}, usage: map[string]*use{}, telling: map[string]bool{}}
	s.gate.Now = func() time.Time { return s.Now() }
	return s
}

// ---- records ----

func (s *Service) put(ctx context.Context, ops store.Ops, a *Address) error {
	data, _ := json.Marshal(a)
	return ops.PutRecord(ctx, &store.Record{Kind: Kind, ID: a.ID, Scope: "environment", ScopeID: a.EnvironmentID, Data: data, CreatedAt: a.CreatedAt})
}

func each(ctx context.Context, ops store.Ops, envIDs []string, fn func(*Address)) error {
	f := store.RecordFilter{Kind: Kind}
	if len(envIDs) > 0 {
		f.Scope, f.ScopeIDs = "environment", envIDs
	}
	for page := (store.Page{Limit: 500}); ; {
		list, err := ops.ListRecords(ctx, f, page)
		if err != nil {
			return err
		}
		for _, r := range list.Items {
			if a, err := read(r.Data); err == nil {
				fn(a)
			}
		}
		if list.Next == "" {
			return nil
		}
		page.After = list.Next
	}
}

// read is a record's address. One made before UDP says nothing of a protocol.
func read(data []byte) (*Address, error) {
	a := &Address{Protocol: ProtoTCP}
	return a, json.Unmarshal(data, a)
}

func get(ctx context.Context, ops store.Ops, id string) (*Address, error) {
	r, err := ops.GetRecord(ctx, Kind, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, problem(404, "not_found", "No such address", "It was revoked, or the address has a typo. Ask whoever sent it for a new one, or make one in the service's Settings › Networking.")
	}
	if err != nil {
		return nil, err
	}
	return read(r.Data)
}

// Get returns an address.
func (s *Service) Get(ctx context.Context, id string) (*Address, error) {
	a, err := get(ctx, s.st, id)
	if err != nil {
		return nil, err
	}
	return s.withUsage(a), nil
}

// List returns the addresses of environments, newest first.
func (s *Service) List(ctx context.Context, envIDs ...string) ([]*Address, error) {
	out := []*Address{}
	if len(envIDs) == 0 {
		return out, nil
	}
	err := each(ctx, s.st, envIDs, func(a *Address) { out = append(out, s.withUsage(a)) })
	slices.SortFunc(out, func(a, b *Address) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return out, err
}

// Hosts reports whether host is a name of one of a service's addresses.
func (s *Service) Hosts(ctx context.Context, envID, resourceID, host string) bool {
	found := false
	_ = each(ctx, s.st, []string{envID}, func(a *Address) {
		found = found || a.ResourceID == resourceID && a.Host != "" && strings.EqualFold(a.Host, host)
	})
	return found
}

// HostOwners is every name an address has. A domain, share link or sandbox
// port never gets one of them: whoever served it would be sent the sign-ins of
// the address's clients.
func HostOwners(ctx context.Context, ops store.Ops) (map[string]*Address, error) {
	out := map[string]*Address{}
	err := each(ctx, ops, nil, func(a *Address) {
		if a.Host != "" {
			out[strings.ToLower(a.Host)] = a
		}
	})
	return out, err
}

// withUsage adds what was not written yet and what open connections carry.
func (s *Service) withUsage(a *Address) *Address {
	s.mu.Lock()
	defer s.mu.Unlock()
	apply(a, s.usage[a.ID])
	for c := range s.open[a.ID] {
		a.BytesIn += c.n.in.Load() - c.savedIn
		a.BytesOut += c.n.out.Load() - c.savedOut
		a.Dropped += c.n.dropped.Load() - c.savedDropped
	}
	return a
}

func apply(a *Address, u *use) {
	if u == nil {
		return
	}
	a.Connections += u.conns
	a.BytesIn += u.in
	a.BytesOut += u.out
	a.Dropped += u.dropped
	if !u.at.IsZero() {
		at := u.at
		a.LastUsedAt, a.LastUsedBy = &at, u.by
	}
}

// Open lists an address's open connections, oldest first.
func (s *Service) Open(id string) []Conn {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Conn{}
	for c := range s.open[id] {
		out = append(out, c.view())
	}
	slices.SortFunc(out, func(a, b Conn) int { return a.Since.Compare(b.Since) })
	return out
}

// CreateInput makes an address.
type CreateInput struct {
	ProjectID, EnvironmentID, ResourceID, Name string
	Resource                                   *domain.Resource
	Protocol                                   string // "": tcp, unless only a UDP port has that number
	PublicPort                                 int
	Form                                       string // "": tcp_http.form
	Note, Actor, Router                        string
	Base                                       string // ui.forms.domains.base along the chain
	Chain                                      config.Chain
	Taken                                      func(ctx context.Context, host string) (bool, error)
}

// PortOf is the port inside the service that a public port forwards to; 0 when
// the service has no such port. TCP and UDP ports may have the same number.
func PortOf(res *domain.Resource, proto string, publicPort int) int {
	if res == nil {
		return 0
	}
	var sp struct {
		Config struct {
			Domains []struct {
				Kind       string `json:"kind"`
				Port       int    `json:"port"`
				PublicPort int    `json:"publicPort"`
			} `json:"domains"`
		} `json:"config"`
	}
	_ = json.Unmarshal(res.Spec, &sp)
	for _, d := range sp.Config.Domains {
		if d.Kind == proto && d.PublicPort == publicPort {
			return d.Port
		}
	}
	return 0
}

// slug is the service's name, cut to a DNS label with room for the random
// letters (n of base32's 32, so 8 are 40 bits).
func slug(name string, n int) string {
	var b strings.Builder
	for _, c := range strings.ToLower(name) {
		switch {
		case c >= 'a' && c <= 'z' || c >= '0' && c <= '9':
			b.WriteRune(c)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
		if b.Len() >= 24 {
			break
		}
	}
	head := strings.Trim(b.String(), "-")
	if head == "" {
		head = "tcp"
	}
	r := make([]byte, n) // 8 bits each where 5 are used
	_, _ = rand.Read(r)
	return head + "-" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(r))[:n]
}

// form picks how an address is reached, and says why.
func (s *Service) form(ctx context.Context, in CreateInput, base string) (string, string, error) {
	want := in.Form
	if want == "" {
		want = SetForm.Get(s.cfg, in.Chain)
	}
	if want == FormPath {
		return FormPath, "", nil
	}
	why := ""
	switch {
	case base == "":
		why = "there is no base for automatic domains (ui.forms.domains.base is empty)"
	case in.Router == "":
		why = "the service has no router"
	case base == "localhost" || strings.HasSuffix(base, ".localhost"):
		why = base + " names work only in browsers on this machine"
	case want == FormAuto:
		lctx, cancel := context.WithTimeout(ctx, SetDNSTimeout.Get(s.cfg, config.Instance))
		defer cancel()
		if addrs, err := s.d.Lookup(lctx, slug("kild-check", 8)+"."+base); err != nil || len(addrs) == 0 {
			why = "no wildcard DNS record covers *." + base
		}
	}
	switch {
	case why == "":
		return FormHost, "a wildcard covers *." + base, nil
	case want == FormHost:
		return "", "", problem(409, "no_host", "Can't make a name for it",
			"This address can't have a name of its own: "+why+". Point a wildcard DNS record at the router and set the base (kild config set ui.forms.domains.base apps.example.com), or make it on Kild's own address instead (form path).")
	}
	return FormPath, why, nil
}

// Create makes an address.
func (s *Service) Create(ctx context.Context, in CreateInput) (*Address, error) {
	if !SetEnabled.Get(s.cfg, in.Chain) {
		return nil, problem(409, "tcp_http_disabled", "HTTP addresses are off", "tcp_http.enabled is off for this environment. Turn it on in Settings › TCP and UDP over HTTPS (or kild config set tcp_http.enabled true).")
	}
	proto := in.Protocol
	if proto == "" {
		proto = ProtoTCP
		if PortOf(in.Resource, ProtoTCP, in.PublicPort) == 0 && PortOf(in.Resource, ProtoUDP, in.PublicPort) != 0 {
			proto = ProtoUDP
		}
	}
	port := PortOf(in.Resource, proto, in.PublicPort)
	if port == 0 {
		return nil, problem(422, "no_such_port", "No such "+strings.ToUpper(proto)+" port",
			fmt.Sprintf("%s has no public %s port %d. Add one in its Settings › Networking and apply the change, then make the address.", in.Name, strings.ToUpper(proto), in.PublicPort))
	}
	if utf8.RuneCountInString(in.Note) > 200 {
		return nil, problem(422, "invalid", "Note too long", "Keep the note under 200 characters.")
	}
	base := strings.Trim(strings.ToLower(in.Base), ".")
	form, why, err := s.form(ctx, in, base)
	if err != nil {
		return nil, err
	}
	a := &Address{ProjectID: in.ProjectID, EnvironmentID: in.EnvironmentID, ResourceID: in.ResourceID, Protocol: proto, PublicPort: in.PublicPort, Port: port, Router: in.Router,
		Form: form, Why: why, Note: in.Note, CreatedBy: in.Actor, CreatedAt: s.Now().UTC()}
	for try := 0; ; try++ {
		if try == 5 {
			return nil, problem(409, "host_taken", "No free address", "Five generated addresses in a row were taken. Raise tcp_http.random_length, and check that tcp_http.host_pattern contains {slug}.")
		}
		a.ID = slug(in.Name, SetRandomLength.Get(s.cfg, in.Chain))
		if form == FormHost {
			a.Host = strings.ToLower(strings.ReplaceAll(SetHostPattern.Get(s.cfg, in.Chain), "{slug}", a.ID)) + "." + base
			if !validHost(a.Host) {
				return nil, problem(409, "invalid_pattern", "The address host is not valid", fmt.Sprintf("tcp_http.host_pattern gives %q: use letters, digits, dashes and dots with {slug}, at most 63 characters per label.", a.Host))
			}
			if in.Taken != nil {
				if taken, err := in.Taken(ctx, a.Host); err != nil {
					return nil, err
				} else if taken {
					continue
				}
			}
		}
		err := s.st.Tx(ctx, func(tx store.Tx) error {
			if _, err := tx.GetRecord(ctx, Kind, a.ID); err == nil {
				return errTaken
			} else if !errors.Is(err, store.ErrNotFound) {
				return err
			}
			n := 0
			if err := each(ctx, tx, []string{in.EnvironmentID}, func(o *Address) {
				if o.ResourceID == in.ResourceID {
					n++
				}
			}); err != nil {
				return err
			}
			if mx := SetMaxPerService.Get(s.cfg, in.Chain); n >= mx {
				return problem(409, "limit", "Too many addresses", fmt.Sprintf("%s has %d addresses, the most tcp_http.max_per_service allows. Revoke one you no longer use, or raise the setting.", in.Name, n))
			}
			return s.put(ctx, tx, a)
		})
		if errors.Is(err, errTaken) {
			continue
		}
		if err != nil {
			return nil, err
		}
		s.changed(a)
		return a, nil
	}
}

var errTaken = errors.New("taken")

func validHost(h string) bool {
	if len(h) > 253 {
		return false
	}
	for label := range strings.SplitSeq(h, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' ||
			strings.Trim(label, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
			return false
		}
	}
	return true
}

func (s *Service) changed(a *Address) {
	if a.Form == FormHost && s.d.Resync != nil {
		s.d.Resync()
	}
	if s.d.Changed != nil {
		s.d.Changed(a.EnvironmentID, a.ID)
	}
}

// Change is an edit of an address; nil fields stay.
type Change struct {
	Disabled *bool
	Note     *string
}

// Update switches an address on or off, or changes its note. Switching it off
// closes its connections at once.
func (s *Service) Update(ctx context.Context, id string, ch Change) (before, after *Address, err error) {
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		a, err := get(ctx, tx, id)
		if err != nil {
			return err
		}
		b := *a
		before = &b
		if ch.Disabled != nil {
			a.Disabled = *ch.Disabled
		}
		if ch.Note != nil {
			if a.Note = strings.TrimSpace(*ch.Note); utf8.RuneCountInString(a.Note) > 200 {
				return problem(422, "invalid", "Note too long", "Keep the note under 200 characters.")
			}
		}
		after = a
		return s.put(ctx, tx, a)
	})
	if err != nil {
		return nil, nil, err
	}
	if after.Disabled {
		s.end(id, &stop{CloseDisabled, "This address was switched off."})
	}
	s.changed(after)
	return before, s.withUsage(after), nil
}

// Revoke deletes an address and closes its connections at once.
func (s *Service) Revoke(ctx context.Context, id string) (*Address, error) {
	var a *Address
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		var err error
		if a, err = get(ctx, tx, id); err != nil {
			return err
		}
		return tx.DeleteRecord(ctx, Kind, id)
	})
	if err != nil {
		return nil, err
	}
	s.end(id, &stop{CloseDisabled, "This address was revoked."})
	s.changed(a)
	return a, nil
}

// ---- routes ----

// Synced takes the endpoints of every public port from the route table
// the routers are about to get (deploy.RoutesSyncing), and closes the
// connections that may no longer be open. While there are any it reads the
// addresses, one revision per environment, and each project's keys and each
// person's membership once.
func (s *Service) Synced(ctx context.Context, tables map[string]*ingressv1.RouteSnapshot, meta map[string]deploy.RouteMeta) {
	found := map[portKey]*target{}
	for _, t := range tables {
		for _, r := range t.L4Routes {
			found[keyOf(r)] = &target{meta: meta[r.ResourceId], l4: r, refused: new(atomic.Int64)}
		}
	}
	s.mu.Lock()
	for k, t := range found {
		if old := s.targets[k]; old != nil {
			t.next.Store(old.next.Load())
			if slices.EqualFunc(t.l4.Endpoints, old.l4.Endpoints, func(a, b *ingressv1.Endpoint) bool { return a.Address == b.Address }) {
				t.refused = old.refused // the connections to them go on writing it
			}
		}
	}
	s.targets, s.built = found, true
	for _, conns := range s.open {
		for c := range conns {
			s.stays(c)
		}
	}
	busy := len(s.open) > 0
	s.mu.Unlock()
	if !busy {
		return
	}
	list := map[string]*Address{}
	if err := each(ctx, s.st, nil, func(a *Address) { list[a.ID] = a }); err != nil {
		s.log.Warn("TCP addresses could not be read; open connections stay", "err", err)
		return
	}
	s.recheck(ctx, list)
}

// Routes adds a route per address with a host to a route table
// (edge.TCPRoutes). It also runs for tables that are only looked at, so it
// changes nothing else. One query.
func (s *Service) Routes(ctx context.Context, tables map[string]*ingressv1.RouteSnapshot, _ map[string]deploy.RouteMeta) {
	at := map[portKey]string{} // the router that has the port
	for id, t := range tables {
		for _, r := range t.L4Routes {
			at[keyOf(r)] = id
		}
	}
	addr, token := s.d.Core()
	var list []*Address
	err := each(ctx, s.st, nil, func(a *Address) { list = append(list, a) })
	s.mu.Lock()
	if err != nil {
		s.log.Warn("TCP addresses could not be read; the routes keep the ones read before", "err", err)
		list = s.last
	}
	s.last = list
	s.mu.Unlock()
	mine := map[string]bool{}
	for _, a := range list {
		if a.Host != "" {
			mine[strings.ToLower(a.Host)] = true
		}
	}
	// Staging refuses these hosts (HostOwners). Should another route have one
	// all the same, it does not get to see the clients' sign-ins.
	for _, t := range tables {
		t.HttpRoutes = slices.DeleteFunc(t.HttpRoutes, func(r *ingressv1.HttpRoute) bool {
			n := len(r.Hosts)
			r.Hosts = slices.DeleteFunc(r.Hosts, func(h string) bool { return mine[strings.ToLower(h)] })
			if len(r.Hosts) < n {
				s.log.Warn("a route left out for the host of a TCP address", "route", r.Id, "resource", r.ResourceId)
			}
			return n > 0 && len(r.Hosts) == 0
		})
	}
	for _, a := range list {
		id := at[a.key()]
		if id == "" { // not deployed: the core says so, on the router it was made for
			id = a.Router
		}
		t := tables[id]
		if a.Form != FormHost || t == nil || addr == "" {
			continue
		}
		t.HttpRoutes = append(t.HttpRoutes, &ingressv1.HttpRoute{Id: RoutePrefix + a.ID, Hosts: []string{a.Host}, ResourceId: a.ResourceID, DnsTarget: a.Host,
			Websockets: true, CoreStream: true, RequestHeaders: map[string]string{gate.HeaderToken: token, gate.HeaderTCPAddress: a.ID, gate.HeaderClientIP: gate.RouteIP},
			Endpoints: []*ingressv1.Endpoint{{Address: addr, State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1}}})
	}
}

// ---- usage ----

// clean deletes the addresses of environments and services that are gone:
// deleting one leaves its records. A service still serving waits for the next
// time.
func (s *Service) clean(ctx context.Context) {
	envs := map[string][]*Address{}
	if err := each(ctx, s.st, nil, func(a *Address) { envs[a.EnvironmentID] = append(envs[a.EnvironmentID], a) }); err != nil {
		return
	}
	s.mu.Lock()
	targets, built := s.targets, s.built
	s.mu.Unlock()
	for env, list := range envs {
		_, err := s.st.GetEnvironment(ctx, env)
		gone := errors.Is(err, store.ErrNotFound)
		var head *domain.Revision
		if !gone {
			if head, err = s.st.GetRevision(ctx, env, 0); err != nil || !built {
				continue
			}
		}
		for _, a := range list {
			if !gone && (head.Document.Resources[a.ResourceID] != nil || targets[a.key()] != nil || s.d.Held != nil && s.d.Held(ctx, env, a.ResourceID)) {
				continue
			}
			if err := s.st.DeleteRecord(ctx, Kind, a.ID); err != nil {
				s.log.Warn("delete the TCP address of a deleted service", "address", a.ID, "err", err)
				continue
			}
			s.changed(a)
		}
	}
}

// Run writes usage every tcp_http.usage_flush until ctx ends, then closes
// every connection and writes what is left.
func (s *Service) Run(ctx context.Context) {
	cleaned := time.Time{}
	for {
		if time.Since(cleaned) > SetCleanup.Get(s.cfg, config.Instance) {
			s.clean(ctx)
			cleaned = time.Now()
		}
		select {
		case <-ctx.Done():
			s.mu.Lock()
			s.closing = true
			ids := make([]string, 0, len(s.open))
			for id := range s.open {
				ids = append(ids, id)
			}
			s.mu.Unlock()
			for _, id := range ids {
				s.end(id, &stop{CloseRestarting, "Kild is restarting. Connect again."})
			}
			for range 40 { // up to 2 s for the close frames to go out
				s.mu.Lock()
				n := len(s.open)
				s.mu.Unlock()
				if n == 0 {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			s.flush(fctx)
			cancel()
			return
		case <-time.After(SetFlush.Get(s.cfg, config.Instance)):
			s.flush(ctx)
		}
	}
}

func (s *Service) flush(ctx context.Context) {
	s.mu.Lock()
	for id, conns := range s.open {
		for c := range conns {
			in, out, dropped := c.n.in.Load(), c.n.out.Load(), c.n.dropped.Load()
			if in == c.savedIn && out == c.savedOut && dropped == c.savedDropped {
				continue
			}
			u := s.use(id)
			u.in += in - c.savedIn
			u.out += out - c.savedOut
			u.dropped += dropped - c.savedDropped
			u.at, u.by = time.Unix(0, c.n.last.Load()).UTC(), c.who
			c.savedIn, c.savedOut, c.savedDropped = in, out, dropped
		}
	}
	todo := s.usage
	s.usage = map[string]*use{}
	s.mu.Unlock()
	for id, u := range todo {
		var env string
		err := s.st.Tx(ctx, func(tx store.Tx) error {
			a, err := get(ctx, tx, id)
			if err != nil {
				return err
			}
			env = a.EnvironmentID
			apply(a, u)
			return s.put(ctx, tx, a)
		})
		var p *Problem
		switch {
		case errors.As(err, &p): // revoked meanwhile
		case err != nil: // kept for the next round
			s.log.Warn("save a TCP address's usage", "address", id, "err", err)
			s.mu.Lock()
			n := s.use(id)
			n.conns, n.in, n.out, n.dropped = n.conns+u.conns, n.in+u.in, n.out+u.out, n.dropped+u.dropped
			if n.at.Before(u.at) {
				n.at, n.by = u.at, u.by
			}
			s.mu.Unlock()
		case s.d.Changed != nil:
			s.d.Changed(env, id)
		}
	}
}

// use is an address's unwritten usage. Callers hold mu.
func (s *Service) use(id string) *use {
	u := s.usage[id]
	if u == nil {
		u = &use{}
		s.usage[id] = u
	}
	return u
}

// Package share is temporary share links (D199): a private service or one of
// its ports opened to anyone holding a URL, until it expires, is used up or
// is revoked. A link is a record (share.link) with a random host under the
// generated-domain base (as sandbox ports get theirs, D119); Routes adds a
// route for every live link to the routers' tables (deploy.DecorateRoutes
// through core/router/edge), so a link to a sleeping service wakes it
// through the activator like its own domains do. Expiry is enforced twice:
// Run resyncs the routers when the next link runs out, and the route's
// access check carries the expiry so a router refuses on its own while the
// core is down. A use is counted when a visitor is first given a pass
// (core/access serves that page), so the limit counts visitors, not
// requests. Designed after Vercel's shareable links (one URL, revoke
// anytime) and ngrok's session limits (max session duration).
package share

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"google.golang.org/protobuf/proto"
)

// Kind is the record kind of share links (id = the link id, scope environment).
const Kind = "share.link"

// RoutePrefix starts a share link's route id ("share:<id>").
const RoutePrefix = "share:"

var envScopes = config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)

var (
	SetEnabled = config.NewBool("share.enabled", true,
		config.Desc("Share links", "Let people with deploy rights make temporary links to private services and ports. Off: no new links, and existing ones stop working."),
		envScopes, config.GroupOf("Share links"))
	SetDefaultLifetime = config.NewDuration("share.default_lifetime", time.Hour,
		config.Desc("Default lifetime", "How long a new share link works when its maker does not say."),
		config.UnitOf("ms"), config.Range(60_000, 365*86_400_000), envScopes, config.GroupOf("Share links"))
	SetMaxLifetime = config.NewDuration("share.max_lifetime", 7*24*time.Hour,
		config.Desc("Longest lifetime", "The longest a share link may work, counted from now (also when extended)."),
		config.UnitOf("ms"), config.Range(60_000, 365*86_400_000), envScopes, config.GroupOf("Share links"))
	SetMaxPerEnv = config.NewInt("share.max_per_environment", 50,
		config.Desc("Links per environment", "How many live share links one environment may have."),
		config.Range(1, 10_000), envScopes, config.GroupOf("Share links"))
	SetHostPattern = config.NewString("share.host_pattern", "share-{random}",
		config.Desc("Share link host", "The host of a share link, before .<ui.forms.domains.base>. {random} is ten random letters and digits. Keep it one label so the base's wildcard DNS record and certificate cover it."),
		envScopes, config.IsAdvanced(), config.GroupOf("Share links"))
)

// Link is a share link as stored.
type Link struct {
	ID            string    `json:"id"`
	ProjectID     string    `json:"projectId"`
	EnvironmentID string    `json:"environmentId"`
	ResourceID    string    `json:"resourceId"`
	Router        string    `json:"router" doc:"The router (ingress instance) that serves it."`
	Host          string    `json:"host"`
	URL           string    `json:"url"`
	Port          int       `json:"port,omitempty" doc:"The service port it opens; 0: the service's PORT."`
	ExpiresAt     time.Time `json:"expiresAt"`
	MaxUses       int       `json:"maxUses,omitempty" doc:"Visitors it lets in; 0: no limit."`
	Uses          int       `json:"uses" doc:"Visitors let in so far (one per browser that opened it)."`
	HasPassword   bool      `json:"hasPassword"`
	Note          string    `json:"note,omitempty" doc:"Who or what it is for."`
	CreatedBy     string    `json:"createdBy,omitempty"`
	CreatedAt     time.Time `json:"createdAt"`
	Version       int       `json:"version" doc:"Raised by every change; send it back as ifVersion to change only what you saw."`
	Password      string    `json:"password,omitempty" doc:"Sealed; never returned by the API."`
}

// Live reports whether the link works at now (not expired, not used up).
func (l *Link) Live(now time.Time) bool {
	return now.Before(l.ExpiresAt) && (l.MaxUses == 0 || l.Uses < l.MaxUses)
}

// Problem is an error with an HTTP status and a fix.
type Problem struct {
	Status      int
	Code        string
	Title       string
	Detail      string
	CurrentLink *Link // a version conflict: the link as it is now
}

func (p *Problem) Error() string                          { return p.Title + ": " + p.Detail }
func (p *Problem) Problem() (int, string, string, string) { return p.Status, p.Code, p.Title, p.Detail }

func problem(status int, code, title, detail string) *Problem {
	return &Problem{Status: status, Code: code, Title: title, Detail: detail}
}

// Service keeps share links.
type Service struct {
	st  store.Store
	cfg *config.Resolver
	log *slog.Logger
	Now func() time.Time
	// Changed is called after every write (core/access drops what it read).
	Changed func()

	kick chan struct{}
}

// New builds the service.
func New(st store.Store, cfg *config.Resolver, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{st: st, cfg: cfg, log: log.With("area", "share"), Now: time.Now, kick: make(chan struct{}, 1)}
}

func passwordAD(id string) string { return Kind + ":" + id + ":password" }

func decode(r *store.Record) (*Link, error) {
	var l Link
	if err := json.Unmarshal(r.Data, &l); err != nil {
		return nil, err
	}
	return &l, nil
}

// View is a link without its sealed password.
func View(l *Link) *Link {
	c := *l
	c.Password = ""
	return &c
}

// randomLabel is ten base32 letters and digits (50 bits).
func randomLabel() string {
	b := make([]byte, 7)
	_, _ = rand.Read(b)
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))[:10]
}

// CreateInput makes a link.
type CreateInput struct {
	ProjectID, EnvironmentID, ResourceID string
	Router                               string // the ingress instance of the service's environment
	Base                                 string // ui.forms.domains.base along the environment's chain
	Port                                 int
	Lifetime                             time.Duration // 0: share.default_lifetime
	Password                             string
	MaxUses                              int
	Note                                 string
	Actor                                string
	Chain                                config.Chain
	// Taken reports whether a host already serves something in the
	// instance (D153: every web host belongs to one service).
	Taken func(ctx context.Context, host string) (bool, error)
}

// Create makes a link, drawing hosts until one is free.
func (s *Service) Create(ctx context.Context, in CreateInput) (*Link, error) {
	if !SetEnabled.Get(s.cfg, in.Chain) {
		return nil, problem(409, "share_disabled", "Share links are off", "share.enabled is off for this environment. Turn it on in Settings › Share links (or kild config set share.enabled true).")
	}
	if in.Router == "" {
		return nil, problem(409, "no_router", "No router is set up", "Share links are served by a router. Add one in Settings › Components (kind n, e.g. n/caddy) and mark it default.")
	}
	base := strings.Trim(strings.ToLower(in.Base), ".")
	if base == "" {
		return nil, problem(409, "no_domain_base", "No generated-domain base",
			"Share links get share-<random>.<base>. Set ui.forms.domains.base (Settings › Networking, or kild config set ui.forms.domains.base apps.example.com) to a domain whose wildcard DNS record points here.")
	}
	life := in.Lifetime
	if life == 0 {
		life = SetDefaultLifetime.Get(s.cfg, in.Chain)
	}
	if mx := SetMaxLifetime.Get(s.cfg, in.Chain); life < time.Minute || life > mx {
		return nil, problem(422, "invalid_lifetime", "Lifetime out of range", fmt.Sprintf("A share link works for one minute to %s (share.max_lifetime). Pick a shorter time, or raise the setting.", mx))
	}
	if in.MaxUses < 0 || in.Port < 0 || in.Port > 65535 {
		return nil, problem(422, "invalid", "Not valid", "maxUses is 0 (no limit) or more; port is 1-65535, or 0 for the service's PORT.")
	}
	if len(in.Note) > 200 {
		return nil, problem(422, "invalid", "Note too long", "Keep the note under 200 characters.")
	}
	now := s.Now().UTC()
	l := &Link{ID: "shr_" + randomLabel(), ProjectID: in.ProjectID, EnvironmentID: in.EnvironmentID, ResourceID: in.ResourceID, Router: in.Router,
		Port: in.Port, ExpiresAt: now.Add(life).Truncate(time.Second), MaxUses: in.MaxUses, Note: in.Note, CreatedBy: in.Actor, CreatedAt: now, Version: 1}
	pattern := SetHostPattern.Get(s.cfg, in.Chain)
	for i := 0; ; i++ {
		if i == 5 {
			return nil, problem(409, "host_taken", "No free share host", "Five generated hosts in a row were taken. Check share.host_pattern: it must contain {random}.")
		}
		head := strings.ToLower(strings.ReplaceAll(pattern, "{random}", randomLabel()))
		host := head + "." + base
		if !validHost(host) || strings.Contains(head, ".") {
			return nil, problem(409, "invalid_pattern", "The share link host is not valid",
				fmt.Sprintf("share.host_pattern gives %q: use letters, digits and dashes with {random}, in one label of at most 63 characters.", host))
		}
		taken := false
		if in.Taken != nil {
			var err error
			if taken, err = in.Taken(ctx, host); err != nil {
				return nil, err
			}
		}
		if !taken {
			l.Host, l.URL = host, "https://"+host
			break
		}
	}
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		n, err := s.count(ctx, tx, in.EnvironmentID, now)
		if err != nil {
			return err
		}
		if mx := SetMaxPerEnv.Get(s.cfg, in.Chain); n >= mx {
			return problem(409, "limit", "Too many share links", fmt.Sprintf("This environment has %d live share links, the most share.max_per_environment allows. Revoke one, or raise the setting.", n))
		}
		if dup, err := s.hostUsed(ctx, tx, l.Host); err != nil || dup {
			if err == nil {
				err = problem(409, "host_taken", "Host taken", "The generated host was just taken. Try again.")
			}
			return err
		}
		if in.Password != "" {
			if len(in.Password) > 200 {
				return problem(422, "invalid", "Password too long", "Keep it under 200 characters.")
			}
			sealed, err := s.st.Sealer().Seal(ctx, tx, secrets.Project(in.ProjectID), passwordAD(l.ID), []byte(in.Password))
			if err != nil {
				return err
			}
			l.Password, l.HasPassword = sealed, true
		}
		return s.put(ctx, tx, l)
	})
	if err != nil {
		return nil, err
	}
	s.Kick()
	return l, nil
}

func validHost(h string) bool {
	if len(h) > 253 {
		return false
	}
	for _, label := range strings.Split(h, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			ok := c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-'
			if !ok {
				return false
			}
		}
	}
	return true
}

func (s *Service) put(ctx context.Context, ops store.Ops, l *Link) error {
	data, _ := json.Marshal(l)
	return ops.PutRecord(ctx, &store.Record{Kind: Kind, ID: l.ID, Scope: "environment", ScopeID: l.EnvironmentID, Data: data, CreatedAt: l.CreatedAt})
}

func (s *Service) each(ctx context.Context, ops store.Ops, f store.RecordFilter, fn func(*Link)) error {
	f.Kind = Kind
	for page := (store.Page{Limit: 500}); ; {
		list, err := ops.ListRecords(ctx, f, page)
		if err != nil {
			return err
		}
		for _, r := range list.Items {
			if l, err := decode(r); err == nil {
				fn(l)
			}
		}
		if list.Next == "" {
			return nil
		}
		page.After = list.Next
	}
}

func (s *Service) count(ctx context.Context, ops store.Ops, envID string, now time.Time) (int, error) {
	n := 0
	err := s.each(ctx, ops, store.RecordFilter{Scope: "environment", ScopeIDs: []string{envID}}, func(l *Link) {
		if l.Live(now) {
			n++
		}
	})
	return n, err
}

func (s *Service) hostUsed(ctx context.Context, ops store.Ops, host string) (bool, error) {
	found := false
	err := s.each(ctx, ops, store.RecordFilter{}, func(l *Link) { found = found || l.Host == host })
	return found, err
}

// List returns an environment's links (live and used up, newest first).
func (s *Service) List(ctx context.Context, envIDs ...string) ([]*Link, error) {
	out := []*Link{}
	err := s.each(ctx, s.st, store.RecordFilter{Scope: "environment", ScopeIDs: envIDs}, func(l *Link) { out = append(out, l) })
	slices.SortFunc(out, func(a, b *Link) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return out, err
}

// Get returns a link.
func (s *Service) Get(ctx context.Context, ops store.Ops, id string) (*Link, error) {
	r, err := ops.GetRecord(ctx, Kind, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, problem(404, "not_found", "No such share link", "It was revoked, or it expired and was cleaned up.")
		}
		return nil, err
	}
	return decode(r)
}

// ByHost finds the link a host belongs to in an environment.
func (s *Service) ByHost(ctx context.Context, envID, host string) (*Link, error) {
	var out *Link
	host = strings.ToLower(host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	err := s.each(ctx, s.st, store.RecordFilter{Scope: "environment", ScopeIDs: []string{envID}}, func(l *Link) {
		if l.Host == host {
			out = l
		}
	})
	if err == nil && out == nil {
		err = problem(404, "not_found", "No such share link", "This link was revoked, or it expired.")
	}
	return out, err
}

// change applies f to a link in a transaction; ifVersion (0: any) must
// match, so of two changes made on the same view, the first one wins.
func (s *Service) change(ctx context.Context, id string, ifVersion int, f func(tx store.Tx, l *Link) error) (*Link, error) {
	var out *Link
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		l, err := s.Get(ctx, tx, id)
		if err != nil {
			return err
		}
		if ifVersion != 0 && l.Version != ifVersion {
			p := problem(409, "version_conflict", "The link changed meanwhile",
				fmt.Sprintf("It is at version %d now (you saw %d): someone extended or used it. Reload and try again.", l.Version, ifVersion))
			p.CurrentLink = View(l)
			return p
		}
		if err := f(tx, l); err != nil {
			return err
		}
		if l.ID == "" { // deleted
			return nil
		}
		l.Version++
		out = l
		return s.put(ctx, tx, l)
	})
	if err == nil {
		s.Kick()
	}
	return out, err
}

// Extend sets a new expiry (counted from now; at most share.max_lifetime).
func (s *Service) Extend(ctx context.Context, id string, by time.Duration, ifVersion int, chain config.Chain) (*Link, error) {
	now := s.Now().UTC()
	mx := SetMaxLifetime.Get(s.cfg, chain)
	return s.change(ctx, id, ifVersion, func(_ store.Tx, l *Link) error {
		base := l.ExpiresAt
		if base.Before(now) {
			base = now
		}
		until := base.Add(by).Truncate(time.Second)
		if by <= 0 || until.Sub(now) > mx {
			return problem(422, "invalid_lifetime", "Too long", fmt.Sprintf("A share link may work at most %s from now (share.max_lifetime). Extend it by less, or raise the setting.", mx))
		}
		l.ExpiresAt = until
		return nil
	})
}

// Revoke deletes a link; its route goes at the next sync.
func (s *Service) Revoke(ctx context.Context, id string, ifVersion int) (*Link, error) {
	var gone *Link
	_, err := s.change(ctx, id, ifVersion, func(tx store.Tx, l *Link) error {
		c := *l
		gone = &c
		l.ID = ""
		return tx.DeleteRecord(ctx, Kind, c.ID)
	})
	return gone, err
}

// Use counts a visitor (the pass page) unless the link is used up or
// expired; ok false says why. One transaction: of two visitors arriving on
// the last use, one gets in.
func (s *Service) Use(ctx context.Context, id string) (*Link, error) {
	now := s.Now()
	return s.change(ctx, id, 0, func(_ store.Tx, l *Link) error {
		if !now.Before(l.ExpiresAt) {
			return problem(410, "expired", "This link has expired", "Ask the person who sent it for a new one.")
		}
		if l.MaxUses > 0 && l.Uses >= l.MaxUses {
			return problem(410, "used_up", "This link has been used up", fmt.Sprintf("It let in the %d visitors it was made for. Ask the person who sent it for a new one.", l.MaxUses))
		}
		l.Uses++
		return nil
	})
}

// Password opens a link's password ("" when it has none).
func (s *Service) Password(ctx context.Context, l *Link) (string, error) {
	if l.Password == "" {
		return "", nil
	}
	b, err := s.st.Sealer().Open(ctx, s.st, passwordAD(l.ID), l.Password)
	return string(b), err
}

// ---- routes ----

// Routes adds a route for every live link to the tables
// (core/router/edge.ShareRoutes, before rules and gates are filled): a copy
// of the service's endpoints on the link's host. A link whose service has
// no deployment on its router gets no route (the list says so). One query.
func (s *Service) Routes(ctx context.Context, tables map[string]*ingressv1.RouteSnapshot, meta map[string]deploy.RouteMeta, ups map[string][]*ingressv1.Endpoint) {
	now := s.Now()
	var links []*Link
	if err := s.each(ctx, s.st, store.RecordFilter{}, func(l *Link) {
		if l.Live(now) {
			links = append(links, l)
		}
	}); err != nil {
		s.log.Warn("share links left out of the routes", "err", err)
		return
	}
	taken := map[string]bool{}
	for _, t := range tables {
		for _, r := range t.HttpRoutes {
			for _, h := range r.Hosts {
				taken[strings.ToLower(h)] = true
			}
		}
	}
	for _, l := range links {
		t := tables[l.Router]
		if _, ok := meta[l.ResourceID]; !ok || t == nil || taken[l.Host] {
			continue
		}
		eps := ups[l.ResourceID]
		var src *ingressv1.HttpRoute
		for _, r := range t.HttpRoutes {
			if r.ResourceId == l.ResourceID && (l.Port != 0 && r.Id == l.ResourceID+":"+strconv.Itoa(l.Port) || l.Port == 0 && (src == nil || r.Id == l.ResourceID)) {
				src = r
			}
		}
		if l.Port != 0 {
			if src != nil && src.Id == l.ResourceID+":"+strconv.Itoa(l.Port) {
				eps = src.Endpoints
			} else {
				eps = onPort(eps, l.Port)
			}
		}
		rt := &ingressv1.HttpRoute{Id: RoutePrefix + l.ID, Hosts: []string{l.Host}, ResourceId: l.ResourceID, Websockets: true, DnsTarget: l.Host, Endpoints: eps}
		if src != nil {
			rt.TimeoutMs, rt.Websockets = src.TimeoutMs, src.Websockets
		}
		t.HttpRoutes = append(t.HttpRoutes, rt)
		taken[l.Host] = true
	}
}

// onPort moves the service's PORT endpoints to another port of the same
// replicas. shortcut: an asleep service's activator listens per port, so a
// link to another port of a sleeping service gets no endpoint (the waking
// page shows until someone opens its main port); give that port a route to
// lift it.
func onPort(eps []*ingressv1.Endpoint, port int) []*ingressv1.Endpoint {
	var out []*ingressv1.Endpoint
	for _, e := range eps {
		host, _, err := net.SplitHostPort(e.Address)
		if err != nil || e.State == ingressv1.EndpointState_ENDPOINT_STATE_ACTIVATOR {
			continue
		}
		c := proto.Clone(e).(*ingressv1.Endpoint)
		c.Address = net.JoinHostPort(host, strconv.Itoa(port))
		out = append(out, c)
	}
	return out
}

// ---- expiry ----

// Kick wakes Run (a link was made, changed or revoked).
func (s *Service) Kick() {
	if s.Changed != nil {
		s.Changed()
	}
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// Run removes expired links' routes at their expiry: it resyncs the routers
// when the next link runs out (level-triggered: the route tables skip
// expired links, so a restart converges by itself), and deletes links that
// expired more than a day ago. maxWait bounds a sleep, so a clock change or
// a missed kick is caught.
func (s *Service) Run(ctx context.Context, resync func(), maxWait time.Duration) {
	for {
		now := s.Now()
		next := now.Add(maxWait)
		var old []string
		_ = s.each(ctx, s.st, store.RecordFilter{}, func(l *Link) {
			switch {
			case now.Sub(l.ExpiresAt) > 24*time.Hour:
				old = append(old, l.ID)
			case l.ExpiresAt.After(now) && l.ExpiresAt.Before(next):
				next = l.ExpiresAt
			}
		})
		for _, id := range old {
			if err := s.st.DeleteRecord(ctx, Kind, id); err != nil && !errors.Is(err, store.ErrNotFound) {
				s.log.Warn("share: clean up expired link", "link", id, "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(next) + 50*time.Millisecond):
			resync()
		case <-s.kick:
			resync()
		}
	}
}

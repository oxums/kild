// Package challenge is the core's side of the edge gate (D197, D198): the
// challenge provider (Cap) bound at instance, workspace or project scope,
// each project's clearance signing keys, and the reserved-path server routers
// forward /.kild/* to (server.go): the challenge page, its verification
// against Cap and the proxy the Cap widget talks through.
//
// Cap (https://capjs.js.org, the standalone server "capd") verifies a solved
// token with POST <cap>/<site key>/siteverify {"secret","response"} and
// answers {"success":true}; tokens are single use. The widget talks to
// <cap>/<site key>/ from the browser, so Kild proxies that under
// /.kild/challenge/cap/ and Cap never has to be public.
package challenge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/router/gate"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
)

// Record kinds.
const (
	KindProvider = "challenge.provider" // id "instance", "workspace:<id>" or "project:<id>"
	KindKeys     = "gate.keys"          // id = project id, scope project
)

var (
	SetVerifyTimeout = config.NewDuration("challenge.verify_timeout", 3*time.Second,
		config.Desc("Challenge verify timeout", "How long Kild waits for Cap to confirm a solved challenge (and for each widget call it passes on)."),
		config.UnitOf("ms"), config.Range(500, 30_000), config.In(config.ScopeInstance), config.IsAdvanced(), config.GroupOf("Challenge"))
	SetOnUnreachable = config.NewEnum("challenge.on_unreachable", "allow", []string{"allow", "block"},
		config.Desc("When Cap cannot be reached", "allow: visitors on a challenged route pass and the project gets one alert (a broken Cap never takes the site down). block: they see a page asking them to try again later."),
		config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject), config.GroupOf("Challenge"))
	SetBreakerFailures = config.NewInt("challenge.breaker.failures", 5,
		config.Desc("Cap failures before skipping it", "After this many failed calls in a row Kild stops asking Cap for challenge.breaker.cooldown and treats it as unreachable, so visitors do not each wait for the timeout."),
		config.Range(1, 1000), config.In(config.ScopeInstance), config.IsAdvanced(), config.GroupOf("Challenge"))
	SetBreakerCooldown = config.NewDuration("challenge.breaker.cooldown", 30*time.Second,
		config.Desc("Cap retry after", "How long Kild skips an unreachable Cap before trying it again."),
		config.UnitOf("ms"), config.Range(1000, 3_600_000), config.In(config.ScopeInstance), config.IsAdvanced(), config.GroupOf("Challenge"))
	SetWidgetScript = config.NewString("challenge.widget_script", "https://cdn.jsdelivr.net/npm/cap-widget@0.1.69",
		config.Desc("Cap widget script", "Where the challenge page loads Cap's widget from. Use your Cap's own /assets/widget.js (with widget serving on) to load nothing from a CDN."),
		config.In(config.ScopeInstance), config.IsAdvanced(), config.GroupOf("Challenge"))
	SetPageTTL = config.NewDuration("challenge.page_ttl", 10*time.Minute,
		config.Desc("Challenge page lifetime", "How long a challenge page stays valid; after that it asks the visitor to start again."),
		config.UnitOf("ms"), config.Range(60_000, 3_600_000), config.In(config.ScopeInstance), config.IsAdvanced(), config.GroupOf("Challenge"))
	SetBind = config.NewString("router.reserved_bind", "127.0.0.1:0",
		config.Desc("Reserved-path listener", "Where the core listens for the /.kild requests routers pass on (the challenge page). Port 0 picks a free one. Routers on other machines need an address they can reach; requests carry a token, so nothing else is let in."),
		config.In(config.ScopeInstance), config.IsAdvanced(), config.GroupOf("Challenge"))
)

func init() {
	notify.RegisterEvent(notify.EventType{Name: "challenge.unreachable", Group: "Networking", Title: "Challenge provider unreachable",
		Description: "Kild could not reach the Cap instance that checks visitors on challenged routes; until it answers, visitors pass or are blocked as challenge.on_unreachable says.",
		Severity:    notify.Warning})
}

// Provider is a challenge provider binding: a Cap instance.
type Provider struct {
	URL        string `json:"url" doc:"Cap's base URL as the Kild server reaches it, e.g. http://cap:3000 (private is fine: browsers talk to Cap through /.kild)."`
	SiteKey    string `json:"siteKey" doc:"The site key from Cap's dashboard."`
	Secret     string `json:"secret,omitempty" doc:"The site key's secret; write only (sealed, never returned). Empty on PUT: keep the current one."`
	ResourceID string `json:"resourceId,omitempty" doc:"The Cap service Kild deployed from the cap template, if any (shown as a link)."`
}

// Validate checks a provider (secret optional: kept when empty).
func (p Provider) Validate() error {
	u, err := url.Parse(p.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%w: url %q is not an http(s) URL; give Cap's base URL, e.g. http://cap:3000", store.ErrInvalid, p.URL)
	}
	if p.SiteKey == "" || strings.ContainsAny(p.SiteKey, "/?#% ") {
		return fmt.Errorf("%w: siteKey is empty or has /, ?, #, %% or spaces; copy it from Cap's dashboard (Site keys)", store.ErrInvalid)
	}
	return nil
}

// Scope names where a provider is bound.
type Scope struct {
	Kind string `json:"kind" enum:"instance,workspace,project"`
	ID   string `json:"id,omitempty"`
}

func (s Scope) recordID() string {
	if s.Kind == "instance" {
		return "instance"
	}
	return s.Kind + ":" + s.ID
}

func (s Scope) sealScope() secrets.Scope {
	if s.Kind == "project" {
		return secrets.Project(s.ID)
	}
	return secrets.Instance
}

func providerAD(id string) string { return KindProvider + ":" + id }
func keysAD(pid string) string    { return KindKeys + ":" + pid }

// Binding is a provider as stored, with where it is bound.
type Binding struct {
	Provider
	Scope     Scope     `json:"scope"`
	HasSecret bool      `json:"hasSecret"`
	UpdatedAt time.Time `json:"updatedAt,omitzero"`
}

// Service is the core's challenge state.
type Service struct {
	st     store.Store
	cfg    *config.Resolver
	notify notify.Sender
	log    *slog.Logger
	now    func() time.Time
	client *http.Client
	token  string

	mu       sync.Mutex // key creation, the keys cache
	keys     map[string]cachedKeys
	breakers sync.Map // provider URL → *breaker
	addr     string
	srv      *http.Server
}

type cachedKeys struct {
	at   time.Time
	keys []gate.Key
}

// New builds the service; n may be nil (no alerts).
func New(st store.Store, cfg *config.Resolver, n notify.Sender, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{st: st, cfg: cfg, notify: n, log: log.With("area", "challenge"), now: time.Now, token: randomHex(24),
		keys: map[string]cachedKeys{}, client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Token is what routers send in X-Kild-Gate-Token.
func (s *Service) Token() string { return s.token }

// Addr is the reserved-path server's host:port ("" before Start).
func (s *Service) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addr
}

// Start listens on router.reserved_bind until ctx ends.
func (s *Service) Start(ctx context.Context) error {
	bind := SetBind.Get(s.cfg, config.Instance)
	ln, err := net.Listen("tcp", bind)
	if err != nil {
		return fmt.Errorf("challenge pages: cannot listen on %s (%v); free the port or set router.reserved_bind to another address, e.g. 127.0.0.1:0", bind, err)
	}
	srv := &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second}
	s.mu.Lock()
	s.addr, s.srv = ln.Addr().String(), srv
	s.mu.Unlock()
	go func() { _ = srv.Serve(ln) }()
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	return nil
}

// ---- providers ----

// Get returns the provider bound exactly at scope (nil: none).
func (s *Service) Get(ctx context.Context, ops store.Ops, sc Scope) (*Binding, error) {
	rec, err := ops.GetRecord(ctx, KindProvider, sc.recordID())
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var p Provider
	if err := json.Unmarshal(rec.Data, &p); err != nil {
		return nil, err
	}
	b := &Binding{Provider: p, Scope: sc, HasSecret: p.Secret != "", UpdatedAt: rec.UpdatedAt}
	b.Secret = ""
	return b, nil
}

// Effective returns the provider that applies to a project: its own, else
// its workspace's, else the instance's (nil: none), with the secret opened.
func (s *Service) Effective(ctx context.Context, ops store.Ops, workspaceID, projectID string) (*Binding, error) {
	for _, sc := range []Scope{{Kind: "project", ID: projectID}, {Kind: "workspace", ID: workspaceID}, {Kind: "instance"}} {
		if sc.Kind != "instance" && sc.ID == "" {
			continue
		}
		rec, err := ops.GetRecord(ctx, KindProvider, sc.recordID())
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var p Provider
		if err := json.Unmarshal(rec.Data, &p); err != nil {
			return nil, err
		}
		b := &Binding{Provider: p, Scope: sc, HasSecret: p.Secret != "", UpdatedAt: rec.UpdatedAt}
		if p.Secret != "" {
			sec, err := s.st.Sealer().Open(ctx, ops, providerAD(sc.recordID()), p.Secret)
			if err != nil {
				return nil, fmt.Errorf("open the challenge provider's secret: %w", err)
			}
			b.Secret = string(sec)
		}
		return b, nil
	}
	return nil, nil
}

// Set binds (or with p nil, unbinds) a provider at scope. An empty secret
// keeps the stored one. It returns what was bound before (secret blank).
func (s *Service) Set(ctx context.Context, ops store.Ops, sc Scope, p *Provider) (*Binding, error) {
	before, err := s.Get(ctx, ops, sc)
	if err != nil {
		return nil, err
	}
	if p == nil {
		if before == nil {
			return nil, nil
		}
		return before, ops.DeleteRecord(ctx, KindProvider, sc.recordID())
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	stored := *p
	stored.URL = strings.TrimRight(p.URL, "/")
	if p.Secret != "" {
		sealed, err := s.st.Sealer().Seal(ctx, ops, sc.sealScope(), providerAD(sc.recordID()), []byte(p.Secret))
		if err != nil {
			return nil, fmt.Errorf("seal the challenge provider's secret: %w", err)
		}
		stored.Secret = sealed
	} else if rec, err := ops.GetRecord(ctx, KindProvider, sc.recordID()); err == nil {
		var old Provider
		_ = json.Unmarshal(rec.Data, &old)
		stored.Secret = old.Secret
	}
	if stored.Secret == "" {
		return nil, fmt.Errorf("%w: secret is required the first time; copy it from Cap's dashboard (it is shown once when the site key is made)", store.ErrInvalid)
	}
	data, _ := json.Marshal(stored)
	scope, scopeID := sc.Kind, sc.ID
	return before, ops.PutRecord(ctx, &store.Record{Kind: KindProvider, ID: sc.recordID(), Scope: scope, ScopeID: scopeID, Data: data})
}

// ---- clearance keys ----

type keysRecord struct {
	Keys []sealedKey `json:"keys"` // newest first, at most two
}

type sealedKey struct {
	ID     string `json:"id"`
	Secret string `json:"secret"` // sealed
}

// Keys returns each project's clearance keys, newest first, creating them
// for projects that have none. One query for all projects; keys are opened
// once and cached until their record changes.
func (s *Service) Keys(ctx context.Context, pids []string) (map[string][]gate.Key, error) {
	out := map[string][]gate.Key{}
	found := map[string]bool{}
	for page := (store.Page{Limit: 500}); len(pids) > 0; {
		list, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: KindKeys, Scope: "project", ScopeIDs: pids}, page)
		if err != nil {
			return out, err
		}
		for _, r := range list.Items {
			found[r.ID] = true
			ks, err := s.open(ctx, r)
			if err != nil {
				s.log.Warn("gate keys left out: open", "project", r.ID, "err", err)
				continue
			}
			out[r.ID] = ks
		}
		if list.Next == "" {
			break
		}
		page.After = list.Next
	}
	for _, pid := range pids {
		if found[pid] {
			continue
		}
		ks, err := s.ensure(ctx, pid)
		if err != nil {
			s.log.Warn("gate keys: create", "project", pid, "err", err)
			continue
		}
		out[pid] = ks
	}
	return out, nil
}

func (s *Service) open(ctx context.Context, r *store.Record) ([]gate.Key, error) {
	s.mu.Lock()
	c, ok := s.keys[r.ID]
	s.mu.Unlock()
	if ok && c.at.Equal(r.UpdatedAt) {
		return c.keys, nil
	}
	var kr keysRecord
	if err := json.Unmarshal(r.Data, &kr); err != nil {
		return nil, err
	}
	var ks []gate.Key
	for _, k := range kr.Keys {
		sec, err := s.st.Sealer().Open(ctx, s.st, keysAD(r.ID), k.Secret)
		if err != nil {
			return nil, err
		}
		ks = append(ks, gate.Key{ID: k.ID, Secret: sec})
	}
	s.mu.Lock()
	s.keys[r.ID] = cachedKeys{at: r.UpdatedAt, keys: ks}
	s.mu.Unlock()
	return ks, nil
}

// ensure creates a project's keys if they are still missing.
func (s *Service) ensure(ctx context.Context, pid string) ([]gate.Key, error) {
	var rec *store.Record
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		r, err := tx.GetRecord(ctx, KindKeys, pid)
		if err == nil {
			rec = r
			return nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		rec, err = s.write(ctx, tx, pid, nil)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.open(ctx, rec)
}

// write stores a new key ahead of keep (the previous newest key, if any).
func (s *Service) write(ctx context.Context, ops store.Ops, pid string, keep []sealedKey) (*store.Record, error) {
	k := gate.NewKey(randomHex(4))
	sealed, err := s.st.Sealer().Seal(ctx, ops, secrets.Project(pid), keysAD(pid), k.Secret)
	if err != nil {
		return nil, fmt.Errorf("seal the gate key: %w", err)
	}
	kr := keysRecord{Keys: append([]sealedKey{{ID: k.ID, Secret: sealed}}, keep...)}
	data, _ := json.Marshal(kr)
	rec := &store.Record{Kind: KindKeys, ID: pid, Scope: "project", ScopeID: pid, Data: data}
	if err := ops.PutRecord(ctx, rec); err != nil {
		return nil, err
	}
	return rec, nil
}

// Rotate makes a new clearance key for a project and keeps the previous one,
// so clearances already given stay valid until they expire; the one before
// is dropped (its clearances end now). It returns the new key's id.
func (s *Service) Rotate(ctx context.Context, ops store.Ops, pid string) (string, error) {
	var keep []sealedKey
	if r, err := ops.GetRecord(ctx, KindKeys, pid); err == nil {
		var kr keysRecord
		if err := json.Unmarshal(r.Data, &kr); err != nil {
			return "", err
		}
		keep = kr.Keys[:min(1, len(kr.Keys))]
	} else if !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	rec, err := s.write(ctx, ops, pid, keep)
	if err != nil {
		return "", err
	}
	var kr keysRecord
	_ = json.Unmarshal(rec.Data, &kr)
	return kr.Keys[0].ID, nil
}

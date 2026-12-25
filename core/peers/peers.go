// Package peers is the server's side of the Instances page (D377): the list of
// your other Kild instances, each person's access to them, and watching them.
//
// This is not multi-node: every instance stays its own. The page asks each
// instance directly from the browser, with a token that person got there; this
// package keeps the list and those tokens (sealed), signs in, renews and gives
// back, and asks watched instances whether they are there. What a token may do
// over there is confined by core/auth (PeerRoute), so an instance that was taken
// over holds nothing worth more than that. The other way round nothing an
// instance answers is trusted here (ask.go).
//
// Records: peer (one instance), peer.token (one person's access to one). Links
// in progress live in memory: after a restart the person starts again.
package peers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/monitors/checks"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
)

// Record kinds.
const (
	Kind      = "peer"
	KindToken = "peer.token" // ID: <peer>.<user>; scope peer
)

const historyKept = 24 * time.Hour

// Options wire a Service.
type Options struct {
	Store   store.Store
	Config  *config.Resolver
	Logger  *slog.Logger
	Notify  notify.Sender
	Version string
	// Self is this instance's id and Name what it is called.
	Self func(ctx context.Context) string
	Name func() string
	// Newest says which release a Kild of this version can be updated to, by this instance's own last check.
	Newest func(version string) (string, bool)
	// Checks are the limits of uptime checks (core/monitors); addresses are judged here.
	Checks  func() checks.Options
	Publish func(domain.Event)
	Now     func() time.Time // tests
}

// Service keeps the list of peers. Build with New, then Start.
type Service struct {
	Options
	// Loopback lets tests link servers on 127.0.0.1.
	Loopback bool

	st  store.Store
	cfg *config.Resolver
	log *slog.Logger

	mu      sync.Mutex
	clients map[clientKey]*http.Client
	links   map[string]*linking // by token record id
	locks   map[string]*sync.Mutex
	seen    map[string]Seen
	runners map[string]*runner
	base    context.Context // ends with the server
	wake    chan struct{}
}

// New builds the service.
func New(o Options) *Service {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return &Service{Options: o, st: o.Store, cfg: o.Config, log: o.Logger, clients: map[clientKey]*http.Client{}, links: map[string]*linking{},
		locks: map[string]*sync.Mutex{}, seen: map[string]Seen{}, runners: map[string]*runner{}, base: context.Background(), wake: make(chan struct{}, 1)}
}

// Peer is one other instance.
type Peer struct {
	ID         string    `json:"id"`
	InstanceID string    `json:"instanceId" doc:"What it called itself when it was added. Another id at this address is another machine, and gets no token."`
	Name       string    `json:"name"`
	Renamed    bool      `json:"renamed,omitempty" doc:"The name was chosen here; otherwise it follows what the instance calls itself."`
	URL        string    `json:"url"`
	Version    string    `json:"version" doc:"When this server last asked."`
	AddedBy    string    `json:"addedBy,omitempty"`
	AddedAt    time.Time `json:"addedAt"`
	Watch      bool      `json:"watch" doc:"This server asks it every peers.watch.interval and tells you when it is silent."`
	State      State     `json:"state"`
	History    []Change  `json:"history" nullable:"false" doc:"When it went and came back in the last day, oldest first. Only while it is watched."`
	Probes     []Probe   `json:"probes" nullable:"false" doc:"Its projects whose uptime checks also run from here."`
	Told       string    `json:"told,omitempty" doc:"The newest version somebody was notified about."`
}

// State is what this server saw.
type State struct {
	Known   bool      `json:"known" doc:"False until it was asked once."`
	Up      bool      `json:"up"`
	Since   time.Time `json:"since,omitzero"`
	Down    bool      `json:"down,omitempty" doc:"Watched, silent for peers.down_after, and people were told."`
	Code    string    `json:"code,omitempty" doc:"Why it did not answer, as a word."`
	Problem string    `json:"problem,omitempty" doc:"Why it did not answer, and what to do."`
}

// Change is one moment it went or came back.
type Change struct {
	At time.Time `json:"at"`
	Up bool      `json:"up"`
}

// Seen is the last question, kept in memory.
type Seen struct {
	At time.Time
	Ms int64
}

// Seen is when this server last asked id, and how long the answer took.
func (s *Service) Seen(id string) (Seen, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.seen[id]
	return v, ok
}

func (s *Service) publish(kind, id string) {
	if s.Publish != nil {
		b, _ := json.Marshal(map[string]string{"id": id})
		s.Publish(domain.Event{Topic: domain.TopicInstance, Kind: kind, SubjectID: id, Time: s.Now().UTC(), Payload: b})
	}
}

func (s *Service) off() error {
	if SetEnabled.Get(s.cfg, config.Instance) {
		return nil
	}
	return fail(403, "peers_off", "The Instances page is turned off", "An admin turns it on with peers.enabled in Settings, or: kild config set peers.enabled true")
}

func each(ctx context.Context, st store.Store, f store.RecordFilter, fn func(*store.Record)) error {
	page := store.Page{Limit: 500}
	for {
		l, err := st.ListRecords(ctx, f, page)
		if err != nil {
			return err
		}
		for _, r := range l.Items {
			fn(r)
		}
		if l.Next == "" {
			return nil
		}
		page.After = l.Next
	}
}

// List is every peer, by name.
func (s *Service) List(ctx context.Context) ([]*Peer, error) {
	out := []*Peer{}
	err := each(ctx, s.st, store.RecordFilter{Kind: Kind}, func(r *store.Record) {
		var p Peer
		if json.Unmarshal(r.Data, &p) == nil {
			out = append(out, &p)
		}
	})
	slices.SortFunc(out, func(a, b *Peer) int {
		return strings.Compare(strings.ToLower(a.Name)+a.ID, strings.ToLower(b.Name)+b.ID)
	})
	return out, err
}

// Get is one peer.
func (s *Service) Get(ctx context.Context, id string) (*Peer, error) {
	return get(ctx, s.st, id)
}

type getter interface {
	GetRecord(ctx context.Context, kind, id string) (*store.Record, error)
}

func get(ctx context.Context, st getter, id string) (*Peer, error) {
	r, err := st.GetRecord(ctx, Kind, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fail(404, "not_found", "No such instance", "%s is not on the Instances page; somebody may have removed it. See: kild peers list", clean(id, 60))
	}
	if err != nil {
		return nil, err
	}
	var p Peer
	return &p, json.Unmarshal(r.Data, &p)
}

func put(ctx context.Context, tx store.Tx, p *Peer) error {
	if p.History == nil {
		p.History = []Change{}
	}
	if p.Probes == nil {
		p.Probes = []Probe{}
	}
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return tx.PutRecord(ctx, &store.Record{Kind: Kind, ID: p.ID, Scope: "instance", Data: b})
}

// change reads, changes and writes a peer in one transaction: people and the watch write the same record.
func (s *Service) change(ctx context.Context, id string, fn func(*Peer) error) (*Peer, error) {
	var out *Peer
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		p, err := get(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := fn(p); err != nil {
			return err
		}
		out = p
		return put(ctx, tx, p)
	})
	if err != nil {
		return nil, err
	}
	s.publish("peer.updated", id)
	return out, nil
}

// Found is what is at an address.
type Found struct {
	URL        string `json:"url" doc:"The address as it would be kept."`
	Version    string `json:"version"`
	InstanceID string `json:"instanceId"`
}

// Look says which Kild is at an address, or exactly what is wrong. Nothing is kept.
func (s *Service) Look(ctx context.Context, address string) (*Found, error) {
	if err := s.off(); err != nil {
		return nil, err
	}
	base, err := s.Address(address)
	if err != nil {
		return nil, err
	}
	h, err := s.health(ctx, base)
	if err != nil {
		return nil, err
	}
	if h.Instance == "" {
		_, err = s.is(ctx, base, "") // the same words
		return nil, err
	}
	if h.Instance == s.Self(ctx) {
		return nil, fail(409, "is_self", "That is this instance", "%s leads back to the Kild you are using, which is always the first card. If it is another machine, it was restored from this one's backup and the two cannot be told apart. Install Kild anew there, without that backup, and bring each project over as a file: kild pull here, kild apply --create-project --create-environments there.", base)
	}
	all, err := s.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range all {
		if p.InstanceID == h.Instance {
			return nil, fail(409, "already_added", "It is on the page already", "%s is %s (%s). To see it as yourself, choose Sign in on its card.", base, p.Name, p.URL)
		}
	}
	if most := setMax.Get(s.cfg, config.Instance); len(all) >= most {
		return nil, fail(422, "too_many", "The page is full", "It holds %d instances, the most allowed. Remove one, or raise peers.max in Settings.", most)
	}
	return &Found{URL: base, Version: h.Version, InstanceID: h.Instance}, nil
}

// Add puts the instance at address on the page. Nobody has access to it yet.
func (s *Service) Add(ctx context.Context, userID, address, name string) (*Peer, error) {
	f, err := s.Look(ctx, address)
	if err != nil {
		return nil, err
	}
	now := s.Now().UTC()
	p := &Peer{ID: domain.NewID("peer"), InstanceID: f.InstanceID, Name: clean(name, 60), Renamed: clean(name, 60) != "", URL: f.URL, Version: f.Version,
		AddedBy: userID, AddedAt: now, State: State{Known: true, Up: true, Since: now}}
	if !p.Renamed {
		_, p.Name, _ = strings.Cut(f.URL, "://")
	}
	unlock := s.lock("add") // two at once must not both find it missing
	defer unlock()
	all, err := s.List(ctx)
	if err != nil {
		return nil, err
	}
	if i := slices.IndexFunc(all, func(o *Peer) bool { return o.InstanceID == p.InstanceID }); i >= 0 {
		return nil, fail(409, "already_added", "It is on the page already", "%s was added a moment ago as %s.", f.URL, all[i].Name)
	}
	if err := s.st.Tx(ctx, func(tx store.Tx) error { return put(ctx, tx, p) }); err != nil {
		return nil, err
	}
	s.publish("peer.updated", p.ID)
	return p, nil
}

// Rename sets the name here. Empty follows the instance's own again: it is asked for it with the
// access of userID, and until somebody has one the address stands in.
func (s *Service) Rename(ctx context.Context, id, userID, name string) (*Peer, error) {
	p, err := s.change(ctx, id, func(p *Peer) error {
		p.Name, p.Renamed = clean(name, 60), clean(name, 60) != ""
		if !p.Renamed {
			_, p.Name, _ = strings.Cut(p.URL, "://")
		}
		return nil
	})
	if err != nil || p.Renamed {
		return p, err
	}
	if t, err := s.Token(ctx, id, userID); err == nil {
		if _, err := s.is(ctx, p.URL, p.InstanceID); err == nil {
			s.learnName(ctx, p, t.Token)
		}
	}
	return s.Get(ctx, id)
}

// Left is an access that could not be given back.
type Left struct {
	UserID string `json:"userId"`
	URL    string `json:"url" doc:"Where that person revokes it by hand: Settings › API tokens over there."`
	Why    string `json:"why"`
}

// Remove takes a peer off the page and gives every access to it back. It always
// works here; Left says which tokens over there it could not revoke.
func (s *Service) Remove(ctx context.Context, id string) (*Peer, []Left, error) {
	p, err := s.Get(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	s.mu.Lock() // first, so that no sign-in ends in an access nobody gives back
	for key, l := range s.links {
		if strings.HasPrefix(key, id+".") {
			l.stop()
			delete(s.links, key)
		}
	}
	s.mu.Unlock()
	// The peer goes first: whoever renews an access from now on finds it gone and gives the new one back.
	if err := s.st.DeleteRecord(ctx, Kind, id); err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, nil, err
	}
	ctx = context.WithoutCancel(ctx) // half of the accesses given back is worse than a request that ran on
	s.mu.Lock()
	delete(s.seen, id)
	s.mu.Unlock()
	s.poke()
	s.publish("peer.deleted", id)
	users := []string{}
	if err := each(ctx, s.st, store.RecordFilter{Kind: KindToken, Scope: "peer", ScopeIDs: []string{id}}, func(r *store.Record) {
		users = append(users, strings.TrimPrefix(r.ID, id+"."))
	}); err != nil {
		return nil, nil, err
	}
	var toks []*access
	for _, user := range users {
		defer s.lock(tokenID(id, user))() // a renewal that began ends first
		if t, err := s.access(ctx, id, user); err != nil {
			return nil, nil, err
		} else if t != nil {
			toks = append(toks, t)
		}
	}
	left := s.giveBack(ctx, p, toks)
	for _, t := range toks {
		if err := s.st.DeleteRecord(ctx, KindToken, t.id()); err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, nil, err
		}
	}
	return p, left, nil
}

func (s *Service) lock(key string) func() {
	s.mu.Lock()
	m := s.locks[key]
	if m == nil {
		m = &sync.Mutex{}
		s.locks[key] = m
	}
	s.mu.Unlock()
	m.Lock()
	return m.Unlock
}

func (s *Service) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) seal(ctx context.Context, ad, plain string) (string, error) {
	return s.st.Sealer().Seal(ctx, s.st, secrets.Instance, ad, []byte(plain))
}

func (s *Service) open(ctx context.Context, ad, sealed string) (string, error) {
	b, err := s.st.Sealer().Open(ctx, s.st, ad, sealed)
	return string(b), err
}

func approveURL(base, code string) string {
	return fmt.Sprintf("%s/cli/authorize?code=%s", base, url.QueryEscape(code))
}

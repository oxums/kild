// Package peerauth signs people of this Kild in on their other ones (D388). It is the issuing side of
// OpenID Connect for the instances an admin picked on the Instances page, and for nobody else:
//
//   - authorization code flow only, with PKCE (S256), exact redirect addresses and codes that work once
//     (RFC 9700); no dynamic registration, refresh token, userinfo endpoint or implicit flow, and an
//     access token that opens nothing;
//   - one setup code per instance, made here and entered there: nothing done here switches anything on
//     over there;
//   - back-channel logout, repeated until the other instance heard it or nobody can be signed in there
//     any more (logout.go).
//
// The side that follows is core/sso/main.go. It is Kild's ordinary OpenID Connect client and trusts this
// one for nothing but who somebody is.
package peerauth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/peers"
	"github.com/lu2000luk/kild/core/sso"
	"github.com/lu2000luk/kild/core/store"
)

const (
	kindClient = "peer.client"  // an instance that may use the sign-in, by the id of its card
	kindKey    = "peer.signkey" // keys.go
	kindVisit  = "peer.visit"   // logout.go
)

const group = "Instances" // one group with core/peers

func ms(d time.Duration) float64 { return float64(d / time.Millisecond) }

var (
	// SetIssue is the main instance's switch.
	SetIssue = config.NewBool("peers.signin.issue", false, config.GroupOf(group),
		config.Desc("Sign people in on my other instances", "This is the main instance: people sign in on the others with the account they have here, on those you picked and that agreed. Off: nobody can, and everybody signs in on each of them with the password they have there."))
	setOfferTTL = config.NewDuration("peers.signin.offer.ttl", 15*time.Minute, config.GroupOf(group),
		config.Desc("Setup code works for", "How long a setup code from Let people sign in there can be entered on the other instance. It works once."),
		config.UnitOf("ms"), config.Range(ms(time.Minute), ms(24*time.Hour)))
	setCodeTTL = config.NewDuration("peers.signin.code.ttl", time.Minute, config.GroupOf(group),
		config.Desc("Sign-in answer works for", "The answer a browser carries from this instance to the other one works once and this long. Raise it only when signing in fails over a very slow line."),
		config.UnitOf("ms"), config.Range(5_000, 600_000), config.IsAdvanced())
	setTokenTTL = config.NewDuration("peers.signin.token.ttl", 5*time.Minute, config.GroupOf(group),
		config.Desc("Signed answer is valid for", "How long what this instance signed about somebody counts. The other instance reads it at once, so this only has to cover clocks that differ."),
		config.UnitOf("ms"), config.Range(30_000, 3_600_000), config.IsAdvanced())
	setMaxCodes = config.NewInt("peers.signin.code.max_pending", 1000, config.GroupOf(group),
		config.Desc("Sign-ins under way", "The most answers this instance keeps that nobody has fetched yet, before it asks people to try again in a minute."),
		config.Range(10, 100_000), config.IsAdvanced())
	setKeyOverlap = config.NewDuration("peers.signin.key.overlap", 48*time.Hour, config.GroupOf(group),
		config.Desc("Announce a new key", "The next sign-in key is published this long before it signs anything."),
		config.UnitOf("ms"), config.Range(ms(time.Minute), ms(30*24*time.Hour)), config.IsAdvanced())
	setRetryFor = config.NewDuration("peers.signin.logout.retry_for", 7*24*time.Hour, config.GroupOf(group),
		config.Desc("Tell the others that somebody left", "Somebody who signs out everywhere, or whose account is disabled or deleted, is signed out on the other instances too. One that does not answer is asked again for this long. The Instances page names it meanwhile."),
		config.UnitOf("ms"), config.Range(ms(time.Minute), ms(365*24*time.Hour)))
)

// Options wire a Service.
type Options struct {
	Store  store.Store
	Config *config.Resolver
	Auth   *auth.Service
	Peers  *peers.Service
	Jobs   *jobs.Runner // nil: nobody is told that somebody left
	Logger *slog.Logger
	// BaseURL is the address this instance builds links from, "" when an admin never set it.
	BaseURL func() string
	Now     func() time.Time // tests
}

// Service signs people in on other instances. Offers and codes live in memory: a restart ends what was
// under way, and people start again.
type Service struct {
	o     Options
	log   *slog.Logger
	keyMu sync.Mutex // one look at the keys at a time: it may make the next one

	mu     sync.Mutex
	offers map[string]*offer // by client id
	codes  map[string]*grant // by the code's hash
	used   map[string]*grant // codes that were used, for a while: a second use is an alarm
	asked  map[string]time.Time
}

// New builds the service.
func New(o Options) *Service {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Config == nil {
		o.Config = config.NewResolver(nil, nil)
	}
	s := &Service{o: o, log: o.Logger.With("area", "peerauth"), offers: map[string]*offer{}, codes: map[string]*grant{}, used: map[string]*grant{}, asked: map[string]time.Time{}}
	if o.Jobs != nil {
		o.Jobs.Handle(jobLogout, s.logout)
	}
	return s
}

func problem(status int, code, title, detail string) *sso.Problem {
	return &sso.Problem{Status: status, Code: code, Title: title, Detail: detail}
}

func random(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // crypto/rand never fails on supported platforms
	return base64.RawURLEncoding.EncodeToString(b)
}

func same(a, b string) bool {
	return a != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// ---- whether it signs anybody in ----

func (s *Service) issuerURL() string { return s.o.BaseURL() + sso.IssuerPath }

// off says why this instance signs nobody in on others; nil: it does.
func (s *Service) off(ctx context.Context) error {
	if !peers.SetEnabled.Get(s.o.Config, config.Instance) {
		return problem(403, "issuer_off", "This instance signs nobody in on others", "Its Instances page is turned off. An admin turns it on with peers.enabled in Settings, or: kild config set peers.enabled true")
	}
	if !SetIssue.Get(s.o.Config, config.Instance) {
		return problem(403, "issuer_off", "This instance signs nobody in on others", "An admin switches it on: Instances, Sign people in on my other instances. In a terminal: kild config set peers.signin.issue true")
	}
	return s.mayIssue(ctx)
}

// mayIssue refuses the switch where it could not work.
func (s *Service) mayIssue(ctx context.Context) error {
	name, follows, err := sso.Follows(ctx, s.o.Store)
	switch {
	case err != nil:
		return err
	case follows:
		return problem(409, "follows", "This instance uses a main one itself", "People sign in here with accounts of "+name+". An instance is either the main one or uses one: otherwise somebody two machines away would decide who gets in, and nobody could see it. Make "+name+" the main one for the others too, or stop using it here first (Instances, or: kild peers main off).")
	case s.o.BaseURL() == "":
		return problem(409, "no_address", "This instance does not know its own address", "The other instances send people here, so they need the address you open this dashboard at. Set server.public_url in Settings, or run: kild config set server.public_url https://kild.example.com")
	}
	return nil
}

// Enable is asked before the switch is turned on.
func (s *Service) Enable(ctx context.Context) error {
	if !peers.SetEnabled.Get(s.o.Config, config.Instance) {
		return problem(403, "peers_off", "The Instances page is turned off", "Turn it on first with peers.enabled in Settings, or: kild config set peers.enabled true")
	}
	return s.mayIssue(ctx)
}

// ---- the instances that use it ----

// client is an instance that may send people here to sign in.
type client struct {
	Peer     string    `json:"-"`        // its card's id, and the record's
	ID       string    `json:"id"`       // what it calls itself in OpenID Connect; a new setup code keeps it
	Instance string    `json:"instance"` // the id of the instance the setup code was made for
	Callback string    `json:"callback"`
	Secret   string    `json:"secret"`         // hash
	Next     string    `json:"next,omitempty"` // hash of the one that replaces it; both work until this one was used
	Picked   bool      `json:"picked,omitempty"`
	People   []string  `json:"people,omitempty"` // who may use it, when Picked
	Since    time.Time `json:"since"`
	By       string    `json:"by,omitempty"` // who made the setup code
	Lives    int64     `json:"lives"`        // seconds somebody can stay signed in there after signing in here, as it says
	Left     time.Time `json:"left,omitzero"`
}

func (c *client) lets(userID string) bool { return !c.Picked || slices.Contains(c.People, userID) }

type offer struct {
	peer, instance, by string
	hash               string
	expires            time.Time
}

func each(ctx context.Context, ops store.Ops, f store.RecordFilter, fn func(*store.Record)) error {
	for page := (store.Page{Limit: 500}); ; {
		l, err := ops.ListRecords(ctx, f, page)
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

func put(ctx context.Context, ops store.Ops, r store.Record, v any) (err error) {
	if r.Data, err = json.Marshal(v); err != nil {
		return err
	}
	return ops.PutRecord(ctx, &r)
}

func putClient(ctx context.Context, tx store.Tx, c *client) error {
	return put(ctx, tx, store.Record{Kind: kindClient, ID: c.Peer, Scope: "instance"}, c)
}

func clients(ctx context.Context, ops store.Ops) (out []*client, err error) {
	err = each(ctx, ops, store.RecordFilter{Kind: kindClient}, func(r *store.Record) {
		c := client{Peer: r.ID}
		if json.Unmarshal(r.Data, &c) == nil {
			out = append(out, &c)
		}
	})
	return out, err
}

// find returns the client that match picks; nil: there is none.
func find(ctx context.Context, ops store.Ops, match func(*client) bool) (*client, error) {
	list, err := clients(ctx, ops)
	if i := slices.IndexFunc(list, match); err == nil && i >= 0 {
		return list[i], nil
	}
	return nil, err
}

func byID(id string) func(*client) bool     { return func(c *client) bool { return c.ID == id } }
func byPeer(peer string) func(*client) bool { return func(c *client) bool { return c.Peer == peer } }

func errNoClient(name string) error {
	return problem(404, "no_sign_in", "People do not sign in there with their account here", "Make a setup code for "+name+" first: in the menu of its card choose \"Let people sign in there\", or run: kild peers main offer "+name)
}

// Offer is a setup code, ready to be copied.
type Offer struct {
	Code      string    `json:"code" doc:"What an admin enters on the other instance, once. Shown this once."`
	ExpiresAt time.Time `json:"expiresAt"`
	Command   string    `json:"command" doc:"The same in a terminal over there."`
	Name      string    `json:"name" doc:"The instance it is for. No other one can use it."`
	Page      string    `json:"page" doc:"Where it is entered over there."`
}

// Offer makes a setup code for one instance on the page. What an earlier one set up goes on working until
// the new one was used.
func (s *Service) Offer(ctx context.Context, p *auth.Principal, peerID string) (*Offer, error) {
	if err := s.off(ctx); err != nil {
		return nil, err
	}
	peer, err := s.o.Peers.Get(ctx, peerID)
	if err != nil {
		return nil, err
	}
	if !peers.IsInstance(peer.InstanceID) {
		return nil, problem(409, "instance_unknown", "Kild does not know which instance that is yet", peer.URL+" did not say so when it was added, because it runs an old version. Update it there (sudo kild update), remove its card here and add it again. Then make the setup code.")
	}
	c, err := find(ctx, s.o.Store, byPeer(peerID))
	if err != nil {
		return nil, err
	}
	id := "kild_" + random(12) // stays with a new setup code
	if c != nil {
		id = c.ID
	}
	secret, expires := random(32), s.o.Now().Add(setOfferTTL.Get(s.o.Config, config.Instance)).UTC().Truncate(time.Second)
	s.mu.Lock()
	for k, o := range s.offers {
		if o.peer == peerID || !s.o.Now().Before(o.expires) { // one for each instance
			delete(s.offers, k)
		}
	}
	s.offers[id] = &offer{peer: peerID, instance: peer.InstanceID, by: p.User.ID, hash: domain.HashSecret(secret), expires: expires}
	s.mu.Unlock()
	if err := audit.RecordWith(ctx, s.o.Config, s.o.Store, audit.Entry{Action: "peer.signin.offered", TargetKind: "peer", TargetID: peer.ID, TargetName: peer.Name,
		Meta: map[string]any{"instanceId": peer.InstanceID, "clientId": id, "until": expires}}); err != nil {
		return nil, err
	}
	s.publish(ctx, peerID)
	code := sso.SetupCode{Issuer: s.issuerURL(), ClientID: id, Secret: secret}.String()
	return &Offer{Code: code, ExpiresAt: expires, Command: "kild peers main use " + code, Name: peer.Name, Page: peer.URL + "/settings/instances?main=true"}, nil
}

func (s *Service) publish(ctx context.Context, peerID string) {
	if s.o.Peers.Publish != nil {
		s.o.Peers.Publish(store.NewEvent(ctx, domain.TopicInstance, "peer.updated", peerID, nil))
	}
}

// change reads, changes and writes a client in one transaction.
func (s *Service) change(ctx context.Context, match func(*client) bool, fn func(tx store.Tx, c *client) error) error {
	return s.o.Store.Tx(ctx, func(tx store.Tx) error {
		c, err := find(ctx, tx, match)
		if err != nil {
			return err
		}
		if c == nil {
			return store.ErrNotFound
		}
		if err := fn(tx, c); err != nil {
			return err
		}
		return putClient(ctx, tx, c)
	})
}

// Allow says who may sign in there with their account here: everybody, or the people on the list.
func (s *Service) Allow(ctx context.Context, peerID string, everyone bool, people []string) error {
	peer, err := s.o.Peers.Get(ctx, peerID)
	if err != nil {
		return err
	}
	people = slices.Compact(slices.Sorted(slices.Values(people)))
	if everyone {
		people = nil
	}
	if found, err := s.o.Store.GetUsers(ctx, people); err != nil {
		return err
	} else if len(found) != len(people) {
		return problem(422, "no_such_person", "One of them is not here any more", "Somebody on the list has no account on this instance. Reload the page and pick again.")
	}
	err = s.change(ctx, byPeer(peerID), func(tx store.Tx, c *client) error {
		before := map[string]any{"everyone": !c.Picked, "people": c.People}
		c.Picked, c.People = !everyone, people
		return audit.RecordWith(ctx, s.o.Config, tx, audit.Entry{Action: "peer.signin.people", TargetKind: "peer", TargetID: peer.ID, TargetName: peer.Name,
			Before: before, After: map[string]any{"everyone": everyone, "people": people}})
	})
	if errors.Is(err, store.ErrNotFound) {
		return errNoClient(peer.Name)
	}
	if err == nil {
		s.publish(ctx, peerID)
	}
	return err
}

// Stop ends signing in on one instance with accounts of this one, and its setup code. Who is signed in
// there stays so until their session ends; whoever signs out everywhere is still signed out there too.
func (s *Service) Stop(ctx context.Context, peerID, name string) error {
	s.mu.Lock()
	had := false
	for k, o := range s.offers {
		if o.peer == peerID {
			delete(s.offers, k)
			had = true
		}
	}
	s.mu.Unlock()
	err := s.o.Store.Tx(ctx, func(tx store.Tx) error {
		if err := tx.DeleteRecord(ctx, kindClient, peerID); err != nil {
			return err
		}
		return audit.RecordWith(ctx, s.o.Config, tx, audit.Entry{Action: "peer.signin.off", TargetKind: "peer", TargetID: peerID, TargetName: name})
	})
	if errors.Is(err, store.ErrNotFound) && had {
		err = nil
	}
	if errors.Is(err, store.ErrNotFound) {
		return errNoClient(name)
	}
	if err == nil {
		s.publish(ctx, peerID)
	}
	return err
}

// States says how people of this instance sign in on each other one, by the id of its card: "on", "left" or
// "offered". Empty while this instance signs nobody in.
func (s *Service) States(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	if err := s.off(ctx); err != nil {
		if p := (*sso.Problem)(nil); errors.As(err, &p) {
			return out, nil
		}
		return nil, err
	}
	now := s.o.Now()
	s.mu.Lock()
	for _, o := range s.offers {
		if now.Before(o.expires) {
			out[o.peer] = "offered"
		}
	}
	s.mu.Unlock()
	list, err := clients(ctx, s.o.Store)
	for _, c := range list {
		if out[c.Peer] = "on"; !c.Left.IsZero() {
			out[c.Peer] = "left"
		}
	}
	return out, err
}

// ---- what admins see ----

// View is the issuing side as its admins see it.
type View struct {
	Enabled bool     `json:"enabled" doc:"peers.signin.issue."`
	Issuer  string   `json:"issuer,omitempty" doc:"The address the other instances know this one by."`
	Title   string   `json:"title,omitempty" doc:"Switched on, and yet nobody is signed in: what is wrong."`
	Detail  string   `json:"detail,omitempty" doc:"Why, and what to do."`
	Key     *KeyView `json:"key,omitempty"`
	Clients []Client `json:"clients" nullable:"false"`
	Untold  []Untold `json:"untold" nullable:"false" doc:"Who left here and may still be signed in on another instance, because that one could not be told yet."`
}

// Client is one instance that uses the sign-in, or has a setup code waiting for it.
type Client struct {
	PeerID     string     `json:"peerId"`
	State      string     `json:"state" enum:"offered,on,left" doc:"offered: a setup code waits. on: people sign in there with their account here. left: it said that it follows no longer."`
	OfferUntil *time.Time `json:"offerUntil,omitempty" doc:"A setup code can be entered there until then."`
	Everyone   bool       `json:"everyone" doc:"Everybody here may use it."`
	People     []string   `json:"people" nullable:"false" doc:"Who may, when not everyone: user ids."`
	Since      *time.Time `json:"since,omitempty"`
	By         string     `json:"by,omitempty" doc:"Who made its setup code."`
	AskedAt    *time.Time `json:"askedAt,omitempty" doc:"When it last asked this instance, since the server started."`
	SignedIn   int        `json:"signedIn" doc:"People who signed in there with their account here and may still be."`
	Until      *time.Time `json:"until,omitempty" doc:"When the last of these sessions ends at the latest."`
}

// Untold is somebody who left here and may still be signed in there.
type Untold struct {
	PeerID   string    `json:"peerId"`
	Instance string    `json:"instance"`
	URL      string    `json:"url"`
	Name     string    `json:"name" doc:"The person."`
	Since    time.Time `json:"since" doc:"When they signed out everywhere, or their account was disabled or deleted."`
	Until    time.Time `json:"until" doc:"No session there lives longer."`
	Error    string    `json:"error,omitempty" doc:"What the last try said."`
	Trying   bool      `json:"trying" doc:"It is asked again (peers.signin.logout.retry_for)."`
}

// Look is GET /v1/peers/issuer.
func (s *Service) Look(ctx context.Context) (*View, error) {
	out := &View{Enabled: SetIssue.Get(s.o.Config, config.Instance), Clients: []Client{}, Untold: []Untold{}}
	if s.o.BaseURL() != "" {
		out.Issuer = s.issuerURL()
	}
	if out.Enabled {
		if err := s.off(ctx); err != nil {
			p := (*sso.Problem)(nil)
			if !errors.As(err, &p) {
				return nil, err
			}
			out.Title, out.Detail = p.Title, p.Detail
		}
	}
	list, err := clients(ctx, s.o.Store)
	if err != nil {
		return nil, err
	}
	visits, err := visitsOf(ctx, s.o.Store, "")
	if err != nil {
		return nil, err
	}
	if out.Key, err = s.keyView(ctx); err != nil {
		return nil, err
	}
	now, names := s.o.Now(), map[string]string{}
	name := func(id string) string {
		if _, ok := names[id]; !ok {
			names[id] = ""
			if u, err := s.o.Store.GetUser(ctx, id); err == nil {
				names[id] = u.Name
			}
		}
		return names[id]
	}
	s.mu.Lock()
	offers, asked := map[string]*offer{}, map[string]time.Time{}
	for _, o := range s.offers {
		if now.Before(o.expires) {
			offers[o.peer] = o
		}
	}
	for id, at := range s.asked {
		asked[id] = at
	}
	s.mu.Unlock()
	for _, c := range list {
		v := Client{PeerID: c.Peer, State: "on", Everyone: !c.Picked, People: append([]string{}, c.People...), Since: &c.Since, By: name(c.By)}
		if !c.Left.IsZero() {
			v.State = "left"
		}
		if at, ok := asked[c.ID]; ok {
			v.AskedAt = &at
		}
		if o := offers[c.Peer]; o != nil {
			v.OfferUntil = &o.expires
			delete(offers, c.Peer)
		}
		for _, x := range visits {
			if x.Client == c.ID && x.GoneAt.IsZero() && now.Before(x.Until) {
				v.SignedIn++
				if v.Until == nil || x.Until.After(*v.Until) {
					v.Until = &x.Until
				}
			}
		}
		out.Clients = append(out.Clients, v)
	}
	for _, o := range offers {
		out.Clients = append(out.Clients, Client{PeerID: o.peer, State: "offered", OfferUntil: &o.expires, Everyone: true, People: []string{}, By: name(o.by)})
	}
	slices.SortFunc(out.Clients, func(a, b Client) int { return strings.Compare(a.PeerID, b.PeerID) })
	for _, x := range visits {
		if !x.GoneAt.IsZero() && now.Before(x.Until) {
			out.Untold = append(out.Untold, Untold{PeerID: x.Peer, Instance: x.Instance, URL: x.Base, Name: x.Name, Since: x.GoneAt, Until: x.Until, Error: x.Error, Trying: now.Before(s.lastTry(x))})
		}
	}
	slices.SortFunc(out.Untold, func(a, b Untold) int { return b.Until.Compare(a.Until) })
	return out, nil
}

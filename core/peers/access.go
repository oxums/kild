package peers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/tokens"
)

// Everybody signs in on the other instance themselves, through the browser
// sign-in it already has for the CLI (RFC 8628): this server starts it, the
// person compares the code and allows it over there, this server collects the
// token. It is theirs alone: nobody else on this instance can use it.

// access is one person's token on one peer.
type access struct {
	PeerID     string    `json:"peerId"`
	UserID     string    `json:"userId"`
	InstanceID string    `json:"instanceId"`
	TokenID    string    `json:"tokenId"` // over there
	Secret     string    `json:"secret"`  // sealed
	Scopes     []string  `json:"scopes"`
	Origin     string    `json:"origin"` // the page that may use it from the browser
	As         string    `json:"as"`     // who they are over there
	GotAt      time.Time `json:"gotAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
	SignedOut  bool      `json:"signedOut,omitempty"`
}

func tokenID(peer, user string) string { return peer + "." + user }

func (a *access) id() string { return tokenID(a.PeerID, a.UserID) }
func (a *access) ad() string { return KindToken + ":" + a.id() }

// Access is what a person may do on a peer, without the token.
type Access struct {
	SignedIn  bool      `json:"signedIn"`
	As        string    `json:"as,omitempty" doc:"Your account over there."`
	Scopes    []string  `json:"scopes" nullable:"false" doc:"instance:read, project:read, instance:update."`
	Origin    string    `json:"origin,omitempty" doc:"The address of this Kild that you signed in from. The other instance lets the browser ask it from pages of that address only."`
	ExpiresAt time.Time `json:"expiresAt,omitzero"`
}

func (s *Service) view(a *access) Access {
	if a == nil {
		return Access{Scopes: []string{}}
	}
	out := Access{SignedIn: !a.SignedOut && a.ExpiresAt.After(s.Now()), As: a.As, Scopes: a.Scopes, Origin: a.Origin, ExpiresAt: a.ExpiresAt}
	if out.Scopes == nil {
		out.Scopes = []string{}
	}
	return out
}

// Accesses are one person's, by peer. One query for all.
func (s *Service) Accesses(ctx context.Context, userID string) (map[string]Access, error) {
	out := map[string]Access{}
	err := each(ctx, s.st, store.RecordFilter{Kind: KindToken}, func(r *store.Record) {
		var a access
		if json.Unmarshal(r.Data, &a) == nil && a.UserID == userID {
			out[a.PeerID] = s.view(&a)
		}
	})
	return out, err
}

func (s *Service) access(ctx context.Context, peer, user string) (*access, error) {
	r, err := s.st.GetRecord(ctx, KindToken, tokenID(peer, user))
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var a access
	return &a, json.Unmarshal(r.Data, &a)
}

func putAccess(ctx context.Context, st interface {
	PutRecord(ctx context.Context, r *store.Record) error
}, a *access) error {
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return st.PutRecord(ctx, &store.Record{Kind: KindToken, ID: a.id(), Scope: "peer", ScopeID: a.PeerID, Data: b})
}

// ---- signing in ----

// Linking is a sign-in in progress.
type Linking struct {
	State     string    `json:"state" enum:"none,waiting,done,denied,expired,failed"`
	Code      string    `json:"code,omitempty" doc:"The other instance shows the same one. Allow it there only then."`
	URL       string    `json:"url,omitempty" doc:"Where you allow it, on the other instance."`
	ExpiresAt time.Time `json:"expiresAt,omitzero"`
	Problem   string    `json:"problem,omitempty" doc:"Why it failed, and what to do."`
}

type linking struct {
	mu   sync.Mutex
	view Linking
	stop context.CancelFunc
	at   string // the address of the peer, which is the origin of its pages
}

func (l *linking) set(state, problem string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.view.State, l.view.Problem = state, problem
}

// StartLink begins a person's sign-in on a peer. origin is the address of this
// Kild their browser uses: the other instance lets pages of that address ask it.
func (s *Service) StartLink(ctx context.Context, id, userID, origin string) (*Linking, error) {
	if err := s.off(); err != nil {
		return nil, err
	}
	if origin = tokens.PeerOrigin(origin); origin == "" {
		return nil, fail(422, "no_public_url", "This Kild does not know its own address", "The other instance has to know which page may ask it. Set it once: kild config set server.public_url https://kild.example.com")
	}
	p, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := s.is(ctx, p.URL, p.InstanceID); err != nil {
		return nil, err
	}
	var got struct {
		DeviceCode string `json:"device_code"`
		UserCode   string `json:"user_code"`
		ExpiresIn  int    `json:"expires_in"`
		Interval   int    `json:"interval"`
	}
	life := setTokenLife.Get(s.cfg, config.Instance)
	if err := s.ask(ctx, p.URL, question{method: http.MethodPost, path: "/v1/auth/device", out: &got, in: tokens.DeviceStart{ClientID: "kild-peer", ClientName: "Kild",
		Hostname: s.Name(), OS: runtime.GOOS, Arch: runtime.GOARCH, Version: s.Version, Scope: strings.Join(tokens.PeerScopes[:2], " "),
		Lifetime: int64(life / time.Second), PeerOrigin: origin, PeerAddress: p.URL}}); err != nil {
		return nil, err
	}
	if got.DeviceCode == "" || len(got.DeviceCode) > 512 {
		return nil, notKild(p.URL, "a sign-in this Kild does not understand", nil)
	}
	if !tokens.IsPeerCode(got.UserCode, origin, p.URL) {
		return nil, fail(502, "wrong_code", "Its code is for something else", "%s answered with a code that was not made for a sign-in from this page to that address, so it is not shown. Update the older of the two (sudo kild update) and try again. If both are up to date, somebody may control that server and pass on the sign-in of another Kild to get in there with your account: allow nothing, and look at that server first.", p.URL)
	}
	wait := time.Duration(min(max(got.Interval, 1), 60)) * time.Second
	ends := s.Now().Add(time.Duration(min(max(got.ExpiresIn, 30), 3600)) * time.Second)
	key := tokenID(id, userID)
	lctx, stop := context.WithDeadline(s.running(), ends)
	l := &linking{stop: stop, at: p.URL, view: Linking{State: "waiting", Code: got.UserCode, URL: approveURL(p.URL, got.UserCode), ExpiresAt: ends.UTC()}}
	s.mu.Lock()
	if old := s.links[key]; old != nil {
		old.stop()
	}
	s.links[key] = l
	s.mu.Unlock()
	first := l.view
	go func() {
		defer stop()
		s.collect(lctx, l, p, userID, origin, got.DeviceCode, wait)
		s.publish("peer.updated", id)
	}()
	return &first, nil
}

// Link is how a person's sign-in on a peer is going.
func (s *Service) Link(id, userID string) Linking {
	s.mu.Lock()
	l := s.links[tokenID(id, userID)]
	s.mu.Unlock()
	if l == nil {
		return Linking{State: "none"}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.view
}

// Asked answers the page at origin where somebody is about to allow a sign-in: does this Kild wait for
// that code, from there? Anybody can start a sign-in in this Kild's name.
func (s *Service) Asked(code, origin string) bool {
	if s.off() != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range s.links {
		l.mu.Lock()
		waits := l.at == origin && l.view.State == "waiting" && l.view.Code == code
		l.mu.Unlock()
		if waits {
			return true
		}
	}
	return false
}

type grant struct {
	AccessToken string    `json:"access_token"`
	TokenID     string    `json:"kild_token_id"`
	Scope       string    `json:"scope"`
	ExpiresAt   time.Time `json:"kild_expires_at"`
	User        struct {
		Email string `json:"email"`
	} `json:"kild_user"`
}

// collect polls until the person decided (RFC 8628 3.4, 3.5), then keeps the token.
func (s *Service) collect(ctx context.Context, l *linking, p *Peer, userID, origin, device string, wait time.Duration) {
	for {
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			l.set("expired", "Nobody allowed it in time. Start again.")
			return
		case <-t.C:
		}
		var g grant
		err := s.ask(ctx, p.URL, question{method: http.MethodPost, path: "/v1/tokens/exchange", out: &g,
			in: map[string]string{"grant_type": tokens.GrantDeviceCode, "device_code": device}})
		if err != nil {
			switch codeOf(err) {
			case "slow_down":
				wait += 5 * time.Second
			case "access_denied":
				if !strings.Contains(err.Error(), "denied in the browser") { // it was allowed, and something else is in the way
					l.set("failed", err.Error())
					return
				}
				l.set("denied", "It was denied over there, so nothing was shared. Start again if that was a mistake.")
				return
			case "expired_token", "invalid_grant":
				l.set("expired", "The code ran out, or it was used already. Start again.")
				return
			case "unauthorized_client", "not_kild", "too_big":
				l.set("failed", err.Error())
				return
			}
			continue // still waiting, or the network: the code runs out by itself
		}
		if err := s.keep(ctx, p, userID, origin, &g); err != nil {
			s.log.Warn("keeping the access to another instance", "peer", p.ID, "err", err)
			l.set("failed", err.Error())
			return
		}
		l.set("done", "")
		return
	}
}

func (s *Service) keep(ctx context.Context, p *Peer, userID, origin string, g *grant) error {
	ctx = context.WithoutCancel(ctx) // it exists over there now: kept here, or given back
	if g.AccessToken == "" || len(g.AccessToken) > 512 || !reToken.MatchString(g.TokenID) {
		return notKild(p.URL, "a token this Kild does not understand", nil)
	}
	a := &access{PeerID: p.ID, UserID: userID, InstanceID: p.InstanceID, TokenID: g.TokenID, Origin: origin, As: clean(g.User.Email, 120), GotAt: s.Now().UTC(), ExpiresAt: g.ExpiresAt}
	for _, sc := range strings.Fields(g.Scope) {
		if slices.Contains(tokens.PeerScopes, sc) {
			a.Scopes = append(a.Scopes, sc)
		}
	}
	defer s.lock(a.id())()
	sealed, err := s.seal(ctx, a.ad(), g.AccessToken)
	if err != nil {
		return err
	}
	a.Secret = sealed
	old, err := s.access(ctx, p.ID, userID)
	if err != nil {
		s.giveBack(ctx, p, []*access{a})
		return err
	}
	if err := s.store(ctx, p, a); err != nil {
		return err
	}
	if old != nil && old.TokenID != a.TokenID {
		s.giveBack(ctx, p, []*access{old})
	}
	s.learnName(ctx, p, g.AccessToken)
	return nil
}

var reToken = regexp.MustCompile(`^tok_[a-z0-9]{26}$`)

// learnName takes over what the instance calls itself, unless it was renamed here.
func (s *Service) learnName(ctx context.Context, p *Peer, token string) {
	var in struct{ Name string }
	if p.Renamed || s.ask(ctx, p.URL, question{method: http.MethodGet, path: "/v1/instance", header: bearer(token), out: &in}) != nil {
		return
	}
	if n := clean(in.Name, 60); n != "" && n != "Kild" { // what every instance is called until somebody names it
		if _, err := s.change(ctx, p.ID, func(p *Peer) error {
			if !p.Renamed {
				p.Name = n
			}
			return nil
		}); err != nil {
			s.log.Warn("naming another instance", "peer", p.ID, "err", err)
		}
	}
}

func bearer(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token}
}

// giveBack revokes tokens over there. The token is sent to the instance it is from and nobody else.
func (s *Service) giveBack(ctx context.Context, p *Peer, toks []*access) []Left {
	left := []Left{}
	if len(toks) == 0 {
		return left
	}
	_, who := s.is(ctx, p.URL, p.InstanceID)
	for _, a := range toks {
		if a.SignedOut || !a.ExpiresAt.After(s.Now()) {
			continue
		}
		err := who
		if err == nil {
			var secret string
			if secret, err = s.open(ctx, a.ad(), a.Secret); err == nil {
				err = s.ask(ctx, p.URL, question{method: http.MethodDelete, path: "/v1/me/tokens/" + a.TokenID, header: bearer(secret)})
			}
		}
		if err != nil && codeOf(err) != signedOut {
			left = append(left, Left{UserID: a.UserID, URL: p.URL + "/tokens", Why: err.Error()})
		}
	}
	return left
}

// ---- using it ----

// Token is a person's own token for a peer, for their browser's memory or their CLI.
type Token struct {
	URL        string    `json:"url"`
	InstanceID string    `json:"instanceId" doc:"Compare it with the instance in GET <url>/v1/health before you send the token."`
	Token      string    `json:"token"`
	Scopes     []string  `json:"scopes" nullable:"false"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

// Token hands a person their token, renewed when a third of its life is left.
func (s *Service) Token(ctx context.Context, id, userID string) (*Token, error) {
	if err := s.off(); err != nil {
		return nil, err
	}
	p, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	defer s.lock(tokenID(id, userID))() // two tabs must not both renew
	a, err := s.access(ctx, id, userID)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, fail(409, "not_signed_in", "You are not signed in there", "Everybody signs in on %s themselves. Choose Sign in on its card, or run: kild peers login %s", p.Name, p.URL)
	}
	now := s.Now()
	if !a.ExpiresAt.After(now) {
		return nil, errSignedOut(p.URL)
	}
	if a.SignedOut {
		return nil, errEnded(p.URL)
	}
	secret, err := s.open(ctx, a.ad(), a.Secret)
	if err != nil {
		return nil, err
	}
	if a.ExpiresAt.Sub(now) < a.ExpiresAt.Sub(a.GotAt)/3 {
		fresh, err := s.renew(ctx, p, a, secret)
		switch {
		case codeOf(err) == signedOut && err != nil:
			a.SignedOut = true
			if err := putAccess(ctx, s.st, a); err != nil {
				return nil, err
			}
			s.publish("peer.updated", id)
			return nil, errEnded(p.URL)
		case codeOf(err) == "not_found":
			return nil, err
		case err != nil:
			s.log.Info("renewing the access to another instance later", "peer", id, "err", err)
		default:
			secret = fresh
		}
	}
	return &Token{URL: p.URL, InstanceID: p.InstanceID, Token: secret, Scopes: a.Scopes, ExpiresAt: a.ExpiresAt}, nil
}

func (s *Service) renew(ctx context.Context, p *Peer, a *access, secret string) (string, error) {
	if _, err := s.is(ctx, p.URL, p.InstanceID); err != nil {
		return "", err
	}
	ctx = context.WithoutCancel(ctx) // from here on it may exist over there: never lose it to a closed tab
	var got struct {
		Token struct {
			ID        string    `json:"id"`
			ExpiresAt time.Time `json:"expiresAt"`
		} `json:"token"`
		Secret string `json:"secret"`
	}
	if err := s.ask(ctx, p.URL, question{method: http.MethodPost, path: "/v1/me/tokens/" + a.TokenID + "/rotate", header: bearer(secret), in: struct{}{}, out: &got}); err != nil {
		return "", err
	}
	if got.Secret == "" || len(got.Secret) > 512 || !reToken.MatchString(got.Token.ID) {
		return "", notKild(p.URL, "a token this Kild does not understand", nil)
	}
	sealed, err := s.seal(ctx, a.ad(), got.Secret)
	if err != nil {
		return "", err
	}
	a.Secret, a.TokenID, a.ExpiresAt, a.GotAt = sealed, got.Token.ID, got.Token.ExpiresAt, s.Now().UTC()
	return got.Secret, s.store(ctx, p, a)
}

// store keeps a, or gives it back when the peer was removed meanwhile.
func (s *Service) store(ctx context.Context, p *Peer, a *access) error {
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		if _, err := get(ctx, tx, p.ID); err != nil {
			return err
		}
		return putAccess(ctx, tx, a)
	})
	if err != nil {
		s.giveBack(context.WithoutCancel(ctx), p, []*access{a})
	}
	return err
}

// sweep drops the access of people who are no longer here, and gives it back. It also drops what a
// Remove that was cut short left behind.
func (s *Service) sweep(ctx context.Context) {
	all, err := s.List(ctx)
	if err != nil {
		s.log.Warn("reading the list of instances", "err", err)
		return
	}
	gone := map[string][]*access{}
	known := map[string]bool{}
	if err := each(ctx, s.st, store.RecordFilter{Kind: KindToken}, func(r *store.Record) {
		var a access
		if json.Unmarshal(r.Data, &a) != nil {
			return
		}
		here, asked := known[a.UserID]
		if !asked {
			_, err := s.st.GetUser(ctx, a.UserID)
			here = !errors.Is(err, store.ErrNotFound)
			known[a.UserID] = here
		}
		if !here || !slices.ContainsFunc(all, func(p *Peer) bool { return p.ID == a.PeerID }) {
			gone[a.PeerID] = append(gone[a.PeerID], &a)
		}
	}); err != nil {
		s.log.Warn("looking for access of people who left", "err", err)
		return
	}
	for id, list := range gone {
		if i := slices.IndexFunc(all, func(p *Peer) bool { return p.ID == id }); i >= 0 {
			s.giveBack(ctx, all[i], list)
		}
		for _, a := range list {
			_ = s.st.DeleteRecord(ctx, KindToken, a.id())
		}
	}
}

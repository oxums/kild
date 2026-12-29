package sso

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"net/url"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	"golang.org/x/oauth2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/peers"
	"github.com/lu2000luk/kild/core/store"
)

// This file is a person coming in through the main instance, and hearing that they signed out there.
//
// Its answer opens a session by itself in one case: the person connected their account before, and they
// are no admin here (or have confirmed in this browser). In every other case it is an arrival: the main
// instance has said who they are over there, and nobody is signed in here until they have proven to this
// instance who they are here (Settle).

// Arrival kinds.
const (
	ArrivalConnect = "connect" // no account here is connected to theirs yet
	ArrivalConfirm = "confirm" // an admin's account: this instance's password comes first
	ArrivalAgain   = "again"   // no arrival: somebody who is signed in through the main instance confirms
)

// arrival is a finished sign-in over there that is none here yet. It lives in memory, like the sign-ins
// under way, and its name only in the browser that came back with it.
type arrival struct {
	kind     string
	subject  string
	email    string // what the main instance says; shown, never matched
	name     string
	userID   string // of a confirm: whose account it is
	redirect string
	epoch    string
	signed   time.Time // when the main instance said so, by its clock
	asked    time.Time // when it was asked who came
	began    time.Time // when it had answered
	expires  time.Time
	meta     map[string]any // for the audit log
}

func (a *arrival) identity(userID string) *domain.SSOIdentity {
	return &domain.SSOIdentity{ProviderID: domain.SSOMain, Subject: a.subject, UserID: userID, Email: a.email}
}

func errNoDoor() *Problem {
	return problem(404, "no_main", "Sign in here", "This instance lets nobody in through another Kild at the moment. Sign in with your password for this instance.")
}

// mainDoor is the main instance when people may come in through it.
func (s *Service) mainDoor(ctx context.Context, ops store.Ops) (*domain.SSOProvider, *mainState, error) {
	pv, st, err := loadMain(ctx, ops)
	if errors.Is(err, store.ErrNotFound) || err == nil && (!pv.Enabled || st.End != nil || s.peers == nil || !peers.SetEnabled.Get(s.cfg, config.Instance)) {
		return nil, nil, errNoDoor()
	}
	return pv, st, err
}

// stillMain reads the main instance again where a sign-in takes effect. It was read before waiting for
// the other machine's answer, and a hostile one holds that back until it has been cut off. This look is
// also the only one that sees what kild peers main cut-off did on the host.
func (s *Service) stillMain(ctx context.Context, ops store.Ops, epoch string) (*domain.SSOProvider, *mainState, error) {
	pv, st, err := s.mainDoor(ctx, ops)
	if p := (*Problem)(nil); errors.As(err, &p) || err == nil && st.Epoch != epoch {
		return nil, nil, errMainGone()
	}
	return pv, st, err
}

// StartMain begins a sign-in through the main instance, as Start does for the others. It asks first
// whether it is there, so that nobody is sent to a page that does not load.
func (s *Service) StartMain(ctx context.Context, redirect string) (authURL, state string, err error) {
	pv, st, err := s.mainDoor(ctx, s.st)
	if err != nil {
		return "", "", err
	}
	if err := s.hello(ctx, pv, st); err != nil {
		code := "main_silent"
		if p := (*Problem)(nil); errors.As(err, &p) {
			code = p.Code
		}
		return "", "", problem(503, code, pv.Name+" lets nobody in here right now", shut(pv.Name, err))
	}
	f := &flow{provider: pv.ID, epoch: st.Epoch, verifier: randString(48), nonce: randString(24), redirect: SafeRedirect(redirect),
		redirectURI: st.Callback, expires: s.now().Add(setFlowTTL.Get(s.cfg, config.Instance))}
	state = randString(24)
	if err := s.begin(state, f); err != nil {
		return "", "", err
	}
	q := url.Values{"response_type": {"code"}, "client_id": {pv.ClientID}, "redirect_uri": {f.redirectURI}, "scope": {"openid email profile"},
		"state": {state}, "nonce": {f.nonce}, "code_challenge": {oauth2.S256ChallengeFromVerifier(f.verifier)}, "code_challenge_method": {"S256"},
		"max_age": {fmt.Sprint(int64(setMainMaxAge.Get(s.cfg, config.Instance) / time.Second))}}
	return pv.Issuer + "/authorize?" + q.Encode(), state, nil
}

// MainCallback finishes a sign-in through the main instance. confirmed says when the browser last proved
// to this instance that it is somebody (auth.Service.ConfirmedAt). The result has a session, or an
// arrival that the person settles first. Its Redirect is set with an error too.
func (s *Service) MainCallback(ctx context.Context, q url.Values, cookie string, confirmed func(*domain.User) time.Time, meta auth.Meta) (*Result, error) {
	f, err := s.take(q.Get("state"), cookie)
	if err != nil {
		return &Result{Redirect: "/"}, err
	}
	res := &Result{Redirect: f.redirect}
	if f.provider != domain.SSOMain {
		return res, problem(400, "sso_mixup", "Sign-in could not be completed", "The answer came back to a different provider than the one the sign-in started with. Start again.")
	}
	pv, _, err := s.stillMain(ctx, s.st, f.epoch)
	if err != nil {
		return res, err
	}
	if q.Get("iss") != pv.Issuer { // RFC 9207: a main instance always names itself
		return res, problem(400, "sso_mixup", "Sign-in could not be completed", "The answer does not come from "+pv.Name+". Start again; if it repeats, tell an admin.")
	}
	if e := q.Get("error"); e != "" {
		return res, problem(401, "sso_denied", pv.Name+" refused the sign-in", fmt.Sprintf("It answered %q (%s). Sign in with your password for this instance, or ask an admin of %s.", peers.Clean(e, 60), peers.Clean(q.Get("error_description"), 200), pv.Name))
	}
	asked := s.now()
	a, keys, err := s.mainExchange(ctx, pv, f, q.Get("code"))
	if err != nil {
		return res, err
	}
	now := s.now()
	a.redirect, a.epoch, a.asked, a.began, a.expires = f.redirect, f.epoch, asked, now, now.Add(setFlowTTL.Get(s.cfg, config.Instance))

	// Whether this browser confirmed is read before the transaction: it opens a sealed cookie.
	var at time.Time
	if ts, err := ssoStore(s.st); err == nil {
		if id, err := ts.GetSSOIdentity(ctx, domain.SSOMain, a.subject); err == nil {
			if u, err := s.st.GetUser(ctx, id.UserID); err == nil {
				at = confirmed(u)
			}
		}
	}
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		a.kind, a.userID, res.Principal, res.Cookie = "", "", nil, ""
		ts, _ := ssoStore(tx)
		pv, st, err := s.stillMain(ctx, tx, f.epoch)
		if err != nil {
			return err
		}
		if s.leftSince(a) {
			return errLeft(pv.Name)
		}
		if st.learn(keys.key, keys.all) {
			if err := putMain(ctx, tx, st); err != nil {
				return err
			}
		}
		id, err := ts.GetSSOIdentity(ctx, domain.SSOMain, a.subject)
		if errors.Is(err, store.ErrNotFound) {
			a.kind = ArrivalConnect
			return nil
		}
		if err != nil {
			return err
		}
		u, err := tx.GetUser(ctx, id.UserID)
		if err != nil {
			return err
		}
		p, secret, err := s.auth.OpenMainSession(ctx, tx, u, at, meta)
		if errors.Is(err, auth.ErrConfirm) {
			a.kind, a.userID = ArrivalConfirm, u.ID
			return nil
		}
		if err != nil {
			return err
		}
		res.Principal, res.Cookie = p, secret
		return s.cameIn(ctx, tx, pv, a, u, nil)
	})
	if err != nil {
		return &Result{Redirect: f.redirect}, err
	}
	if a.kind != "" {
		if res.Arrival, err = s.arrive(a); err == nil && s.leftSince(a) {
			res.Arrival, err = "", errLeft(pv.Name)
		}
	}
	return res, err
}

// cameIn keeps and audits that u came in through the main instance.
func (s *Service) cameIn(ctx context.Context, tx store.Tx, pv *domain.SSOProvider, a *arrival, u *domain.User, more map[string]any) error {
	ts, _ := ssoStore(tx)
	if err := ts.PutSSOIdentity(ctx, a.identity(u.ID)); err != nil {
		return err
	}
	meta := map[string]any{"main": pv.Name, "issuer": pv.Issuer, "subject": a.subject, "email": a.email}
	for k, v := range a.meta {
		meta[k] = v
	}
	for k, v := range more {
		meta[k] = v
	}
	return audit.RecordWith(audit.ThroughMain(ctx), s.cfg, tx, audit.Entry{Action: "auth.sso_signed_in", ActorID: u.ID, TargetKind: "sso_provider", TargetID: pv.ID, TargetName: pv.Name, Meta: meta})
}

// mainExchange turns the code into who the person is over there. What it says about groups, roles or a
// checked address is not even read.
func (s *Service) mainExchange(ctx context.Context, pv *domain.SSOProvider, f *flow, code string) (*arrival, *mainKeys, error) {
	base := strings.TrimSuffix(pv.Issuer, IssuerPath)
	secret, err := s.clientSecret(ctx, pv)
	if err != nil {
		return nil, nil, err
	}
	oc := &oauth2.Config{ClientID: pv.ClientID, ClientSecret: secret, RedirectURL: f.redirectURI,
		Endpoint: oauth2.Endpoint{TokenURL: pv.Issuer + "/token", AuthStyle: oauth2.AuthStyleInHeader}}
	asked := s.now()
	tok, err := oc.Exchange(context.WithValue(ctx, oauth2.HTTPClient, s.peers.Client(base)), code, oauth2.VerifierOption(f.verifier))
	if err != nil {
		if re := (*oauth2.RetrieveError)(nil); errors.As(err, &re) && re.ErrorCode == "invalid_grant" {
			return nil, nil, problem(401, "sso_exchange_failed", "The sign-in took too long", pv.Name+" takes its answer only once and only for a short time (peers.signin.code.ttl there). Start again from the sign-in page.")
		}
		return nil, nil, problem(502, "sso_exchange_failed", pv.Name+" did not finish the sign-in",
			fmt.Sprintf("Asking it who you are failed: %s. Sign in with your password for this instance; an admin sees what is wrong on the Instances page.", peers.Clean(err.Error(), 200)))
	}
	raw, _ := tok.Extra("id_token").(string)
	keys := &mainKeys{keys: func(ctx context.Context) ([]jose.JSONWebKey, error) { return s.fetchKeys(ctx, base) }}
	idt, err := s.mainVerifier(pv, keys).Verify(ctx, raw)
	bad := func(why string) error {
		return problem(401, "sso_bad_id_token", "The answer of "+pv.Name+" is not valid", why+" Nobody was signed in. Sign in with your password for this instance, and tell an admin if it repeats.")
	}
	switch {
	case keys.err != nil:
		return nil, nil, keys.err
	case err != nil && keys.key == nil:
		return nil, nil, bad("It is not signed with a key that " + pv.Name + " publishes.")
	case err != nil || len(idt.Audience) != 1:
		return nil, nil, bad("It was made for another instance or by another one.")
	case keys.typ != "" && !strings.EqualFold(keys.typ, "JWT"): // a logout token or a proof is no sign-in
		return nil, nil, bad("It is something else than a sign-in.")
	case idt.Nonce == "" || idt.Nonce != f.nonce:
		return nil, nil, problem(401, "sso_bad_nonce", "The answer is not for this sign-in", "It belongs to another one (a replay?). Start again from the sign-in page.")
	}
	var c struct {
		Email    string   `json:"email"`
		Name     string   `json:"name"`
		AuthTime int64    `json:"auth_time"`
		AMR      []string `json:"amr"`
		ID       string   `json:"jti"`
	}
	if idt.Claims(&c) != nil || idt.Subject == "" || len(idt.Subject) > 255 || peers.Clean(idt.Subject, 255) != idt.Subject {
		return nil, nil, bad("It does not say who you are.")
	}
	now, skew := s.now(), setMainSkew.Get(s.cfg, config.Instance)
	if idt.IssuedAt.Before(asked.Add(-skew)) || idt.IssuedAt.After(now.Add(skew)) {
		return nil, nil, clocksProblem(pv.Name, idt.IssuedAt, now, skew)
	}
	if !now.Before(idt.Expiry.Add(skew)) {
		return nil, nil, bad("It ran out before it came.")
	}
	// max_age was asked for, so auth_time has to be there (OpenID Connect Core 3.1.2.1). It is judged here.
	maxAge := setMainMaxAge.Get(s.cfg, config.Instance)
	if t := time.Unix(c.AuthTime, 0); c.AuthTime <= 0 || t.After(now.Add(skew)) || now.Sub(t) > maxAge+skew {
		return nil, nil, problem(401, "sso_signed_in_too_long_ago", "Sign in on "+pv.Name+" again", fmt.Sprintf("This instance wants a sign-in over there that is not older than %s (peers.signin.max_age), and %s did not say that yours is. Sign out there, sign in again and come back, or use your password for this instance.", maxAge, pv.Name))
	}
	a := &arrival{subject: idt.Subject, signed: idt.IssuedAt, email: peers.Clean(c.Email, 254), name: peers.Clean(c.Name, 100)}
	// amr says how somebody signed in over there. It is written down and otherwise believed for nothing:
	// a word from another machine is no second factor here.
	amr := []string{}
	for _, v := range c.AMR[:min(len(c.AMR), 8)] {
		amr = append(amr, peers.Clean(v, 20))
	}
	a.meta = map[string]any{"kid": peers.Clean(keys.key.KeyID, 100), "jti": peers.Clean(c.ID, 100), "amr": amr, "authTime": time.Unix(c.AuthTime, 0).UTC()}
	return a, keys, nil
}

func clocksProblem(name string, theirs, ours time.Time, skew time.Duration) *Problem {
	const f = "2006-01-02 15:04:05 MST"
	return problem(401, "clocks_differ", "The clocks of the two servers differ",
		fmt.Sprintf("On %s it is %s, here it is %s, and more than %s apart nothing it says can be trusted (peers.signin.clock_skew). Look at the one that is wrong, on that server: timedatectl, and turn its time sync on with: sudo timedatectl set-ntp true. Until then sign in with your password for this instance.",
			name, theirs.UTC().Format(f), ours.UTC().Format(f), skew))
}

// ---- arrivals ----

func (s *Service) arrive(a *arrival) (string, error) {
	id := randString(32)
	s.mu.Lock()
	defer s.mu.Unlock()
	most := setFlowMax.Get(s.cfg, config.Instance)
	if len(s.arrivals) >= most {
		now := s.now()
		for k, x := range s.arrivals {
			if now.After(x.expires) {
				delete(s.arrivals, k)
			}
		}
		if len(s.arrivals) >= most {
			return "", problem(503, "too_many_sign_ins", "Too many sign-ins in progress", "Try again in a minute (sso.flow.max_pending).")
		}
	}
	s.arrivals[id] = a
	return id, nil
}

func (s *Service) arrival(id string) *arrival {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.arrivals[id]
	if a == nil || s.now().After(a.expires) {
		return nil
	}
	return a
}

// MainWelcome is what the page shows that asks who somebody is here.
type MainWelcome struct {
	Kind      string           `json:"kind" enum:"connect,confirm,again" doc:"connect: no account here is connected yet. confirm: an admin proves who they are to this instance too. again: the same for somebody who is signed in."`
	Main      string           `json:"main" doc:"What the main instance is called."`
	Name      string           `json:"name,omitempty" doc:"Who they are over there."`
	Email     string           `json:"email,omitempty" doc:"Their address over there. This instance did not check it."`
	You       string           `json:"you,omitempty" doc:"The address of the account that is signed in here."`
	Ready     bool             `json:"ready" doc:"They just signed in here with another provider: that settles it, without a password."`
	Password  bool             `json:"password" doc:"The password for this instance settles it."`
	Providers []PublicProvider `json:"providers" nullable:"false" doc:"Signing in here with one of these settles it."`
	Create    bool             `json:"create" doc:"Somebody without an account here gets one, with a password they choose (peers.signin.create_accounts)."`
	Ask       []string         `json:"ask" nullable:"false" doc:"Who can give somebody an account here."`
	EveryMs   int64            `json:"everyMs" doc:"How long this browser remembers it (peers.signin.confirm_every)."`
}

func errNoArrival() *Problem {
	return problem(410, "arrival_gone", "Start again from the sign-in page",
		"This sign-in was finished already, took longer than sso.flow.ttl, or signing in through the main instance was switched off meanwhile.")
}

// proven says whether p signed in here after a came in, and not through the main instance: a password or
// another provider said who they are, just now and to this instance.
func proven(p *auth.Principal, a *arrival) bool {
	return p != nil && p.Session != nil && p.Session.Provider != domain.SSOMain && !p.Session.CreatedAt.Before(a.began.Truncate(time.Millisecond))
}

// Welcome describes the arrival in this browser, or with again what a signed-in person confirms with.
func (s *Service) Welcome(ctx context.Context, p *auth.Principal, id string, again bool) (*MainWelcome, error) {
	out := &MainWelcome{Kind: ArrivalAgain, Providers: []PublicProvider{}, Ask: []string{}, EveryMs: s.auth.ConfirmEvery().Milliseconds()}
	if pv, _, err := loadMain(ctx, s.st); err == nil {
		out.Main = pv.Name
	}
	var a *arrival
	userID := ""
	switch {
	case !again:
		if a = s.arrival(id); a == nil {
			return nil, errNoArrival()
		}
		out.Kind, out.Name, out.Email, out.Ready, userID = a.kind, a.name, a.email, proven(p, a), a.userID
	case p == nil || p.Session == nil:
		return nil, auth.ErrUnauthenticated
	default:
		userID = p.User.ID
	}
	if p != nil && p.User != nil {
		out.You = p.User.Email
	}
	only := s.SSOOnly(ctx)
	public, err := s.Public(ctx)
	if err != nil {
		return nil, err
	}
	if out.Kind == ArrivalConnect {
		out.Password, out.Providers = true, public // the owner's password counts in SSO-only mode too
		out.Create = setMainCreate.Get(s.cfg, config.Instance) && !only
		out.Ask, err = s.whoInvites(ctx)
		return out, err
	}
	u, err := s.st.GetUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	out.Password = u.PasswordHash != "" && (!only || s.breaksGlass(u))
	ids, err := s.Identities(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	for _, pr := range public { // of an account that is known, only what it is linked to
		for _, i := range ids {
			if i.ProviderID == pr.ID {
				out.Providers = append(out.Providers, pr)
				break
			}
		}
	}
	return out, nil
}

// whoInvites names people who can give somebody an account here, the owner first.
func (s *Service) whoInvites(ctx context.Context) ([]string, error) {
	out := []string{}
	for page := (store.Page{Limit: 500}); ; {
		l, err := s.st.ListUsers(ctx, page)
		if err != nil {
			return out, err
		}
		for _, u := range l.Items {
			switch {
			case u.DisabledAt != nil || u.Name == "":
			case u.Role == domain.InstanceOwner:
				out = append([]string{u.Name}, out...)
			case u.Role == domain.InstanceAdmin:
				out = append(out, u.Name)
			}
		}
		if l.Next == "" {
			return out[:min(len(out), 3)], nil // enough to know whom to ask
		}
		page.After = l.Next
	}
}

// SettleInput is what a person proves who they are with.
type SettleInput struct {
	Again    bool   // they are signed in, and only confirm
	Email    string // of the account here (connect)
	Password string // for this instance
	Create   bool   // make an account here, with Password as its password
}

// Settled is what came of it. The browser remembers it (auth.Service.ConfirmCookie).
type Settled struct {
	User     *domain.User
	Session  *domain.Session // a new one; nil: this browser had one of this person already
	Cookie   string
	Redirect string
	Tried    string // with an error: whose password was tried, for the audit log
}

// Settle finishes an arrival: the person proves to this instance who they are here, with their password
// for it or by having just signed in with another provider. It is a POST from this instance's own page:
// a link cannot do it, so no other site connects an account for somebody.
func (s *Service) Settle(ctx context.Context, p *auth.Principal, id string, in SettleInput, meta auth.Meta) (*Settled, error) {
	if in.Again {
		if p == nil || p.Session == nil {
			return nil, auth.ErrUnauthenticated
		}
		if err := s.auth.Confirm(ctx, p.User, in.Password); err != nil {
			return &Settled{Tried: p.User.Email}, err
		}
		u, err := s.st.GetUser(ctx, p.User.ID)
		return &Settled{User: u}, err
	}
	a := s.arrival(id)
	if a == nil {
		return nil, errNoArrival()
	}
	if _, _, err := s.stillMain(ctx, s.st, a.epoch); err != nil { // before a password is asked for nothing
		return nil, err
	}
	u, hash, tried, err := s.whoHere(ctx, p, a, in, meta)
	if err != nil {
		return &Settled{Tried: tried}, err
	}
	out := &Settled{Redirect: a.redirect}
	replaced := false
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		ts, _ := ssoStore(tx)
		pv, _, err := s.stillMain(ctx, tx, a.epoch)
		if err != nil {
			return err
		}
		if s.leftSince(a) {
			return errLeft(pv.Name)
		}
		switch id, err := ts.GetSSOIdentity(ctx, domain.SSOMain, a.subject); {
		case err != nil && !errors.Is(err, store.ErrNotFound):
			return err
		case err != nil && a.kind == ArrivalConfirm: // somebody disconnected it meanwhile
			return errNoArrival()
		case err == nil && (in.Create || id.UserID != u.ID):
			return problem(409, "identity_taken", "That account is connected to somebody else", "Your account on "+pv.Name+" already signs in to another account of this instance. Disconnect it there first (Team, Linked accounts), or use that one.")
		}
		more := map[string]any{}
		if in.Create {
			u = &domain.User{Email: strings.ToLower(a.email), Name: a.name, Role: domain.InstanceUser}
			if _, err := tx.GetUserByEmail(ctx, u.Email); err == nil {
				return problem(409, "address_taken", "There is an account with this address here", "Kild does not connect it because of the address: anybody could have typed that over there. Sign in with "+u.Email+" and your password for this instance instead. If the account is not yours, ask an admin here.")
			} else if !errors.Is(err, store.ErrNotFound) {
				return err
			}
			if err := s.auth.NewUserTx(ctx, tx, u, hash); err != nil {
				return err
			}
			if err := tx.PutRecord(ctx, &store.Record{Kind: KindUnproven, ID: u.ID, Scope: "user", ScopeID: u.ID}); err != nil {
				return err
			}
			more["newAccount"] = true
		} else {
			checked := u.PasswordHash
			if u, err = tx.GetUser(ctx, u.ID); err != nil {
				return err
			}
			if in.Password != "" && u.PasswordHash != checked {
				return auth.ErrInvalidCredentials // they set a new one while this one was checked, and that ended every session
			}
		}
		if u.DisabledAt != nil {
			return auth.ErrDisabled
		}
		if a.kind == ArrivalConnect {
			if replaced, err = s.connect(ctx, tx, pv, a, u); err != nil {
				return err
			}
			more["connected"] = true
		}
		now := s.now()
		if err := s.auth.MainMay(u, now); err != nil {
			return err
		}
		out.User = u
		if p != nil && p.Session != nil && p.User.ID == u.ID && p.Session.Provider != domain.SSOMain {
			return ts.PutSSOIdentity(ctx, a.identity(u.ID)) // signed in here already, and not through the main instance: that stays
		}
		np, secret, err := s.auth.OpenMainSession(ctx, tx, u, now, meta)
		if err != nil {
			return err
		}
		out.Session, out.Cookie = np.Session, secret
		return s.cameIn(ctx, tx, pv, a, u, more)
	})
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	delete(s.arrivals, id)
	s.mu.Unlock()
	if s.onConnected != nil && a.kind == ArrivalConnect && !in.Create {
		s.onConnected(context.WithoutCancel(ctx), out.User, a.email, replaced)
	}
	return out, nil
}

// whoHere is the person who settles a, proven to this instance. For a new account it is nobody yet, and
// the hash of the password they chose. tried is whose password was looked at.
func (s *Service) whoHere(ctx context.Context, p *auth.Principal, a *arrival, in SettleInput, meta auth.Meta) (u *domain.User, hash, tried string, err error) {
	switch {
	case a.kind == ArrivalConnect && in.Create:
		if !setMainCreate.Get(s.cfg, config.Instance) {
			return nil, "", "", problem(403, "sso_no_account", "No account for you here", "This instance gives nobody an account by itself (peers.signin.create_accounts). Ask one of its admins for an invite.")
		}
		if s.SSOOnly(ctx) {
			return nil, "", "", problem(403, "sso_only", "Sign in with single sign-on", "This instance only allows single sign-on, so a password chosen here would not work. Sign in with a provider button on the sign-in page first.")
		}
		if m, err := mail.ParseAddress(a.email); err != nil || m.Address != a.email {
			return nil, "", "", problem(422, "no_address", "Your account over there has no address", "An account here needs one. Add it on the main instance and come back, or ask an admin here for an invite.")
		}
		if err := s.auth.CheckPassword(in.Password, a.name, a.email); err != nil {
			return nil, "", "", err
		}
		hash, err = s.auth.HashPassword(in.Password) // before the transaction: hashing is slow
		return nil, hash, "", err
	case a.kind == ArrivalConnect && in.Password != "":
		u, err = s.auth.CheckLogin(ctx, in.Email, in.Password, meta.IP)
		return u, "", in.Email, err
	case a.kind == ArrivalConfirm && in.Password != "":
		if u, err = s.st.GetUser(ctx, a.userID); err != nil {
			return nil, "", "", err
		}
		// As at the sign-in form, wrong attempts count for the address they come from: a main instance that
		// guesses locks nobody else out.
		tried = u.Email
		u, err = s.auth.CheckLogin(ctx, tried, in.Password, meta.IP)
		return u, "", tried, err
	case proven(p, a) && (a.kind == ArrivalConnect || p.User.ID == a.userID):
		return p.User, "", "", nil
	case proven(p, a):
		return nil, "", "", problem(409, "other_account", "You signed in here as somebody else", "Your account on the main instance is connected to another account here than "+p.User.Email+". Sign in with that one.")
	}
	return nil, "", "", problem(422, "prove_first", "Say who you are here first", "Enter your password for this instance. Without one, sign in here with your other provider and come back to this page.")
}

// connect ties a's account over there to u, instead of another one that was connected.
func (s *Service) connect(ctx context.Context, tx store.Tx, pv *domain.SSOProvider, a *arrival, u *domain.User) (replaced bool, err error) {
	ts, _ := ssoStore(tx)
	ids, err := ts.ListSSOIdentities(ctx, u.ID)
	if err != nil {
		return false, err
	}
	was := ""
	for _, i := range ids {
		if i.ProviderID == domain.SSOMain && i.Subject != a.subject { // one each
			if err := ts.DeleteSSOIdentity(ctx, i.ProviderID, i.Subject); err != nil {
				return false, err
			}
			if err := auth.EndMainSessions(ctx, tx, u.ID); err != nil {
				return false, err
			}
			replaced, was = true, i.Subject
		}
	}
	ctx = store.WithActor(ctx, u.ID)
	if err := tx.Emit(store.NewEvent(ctx, domain.TopicUser(u.ID), "sso.identity.linked", pv.ID, map[string]any{"providerId": pv.ID, "login": a.email})); err != nil {
		return false, err
	}
	meta := map[string]any{"subject": a.subject, "email": a.email, "issuer": pv.Issuer}
	if replaced {
		meta["insteadOf"] = was
	}
	return replaced, audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "auth.identity_linked", ActorID: u.ID, TargetKind: "sso_provider", TargetID: pv.ID, TargetName: pv.Name, Meta: meta})
}

// addressUnproven says whether the account began with an address that only the main instance named.
func addressUnproven(ctx context.Context, ops store.Ops, userID string) (bool, error) {
	_, err := ops.GetRecord(ctx, KindUnproven, userID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// ---- signing out over there ----

const (
	// LogoutLife is how long a logout token lives at most (OpenID Connect Back-Channel Logout 4).
	LogoutLife = 2 * time.Minute
	// LogoutType is what it says it is, so that nothing else passes for one (RFC 8725 3.11).
	LogoutType = "logout+jwt"
)

// logoutKeys are the keys that logout tokens are checked with. Those come from outside, so the main
// instance is asked at most once per peers.signin.key.refetch, whatever they name.
type logoutKeys struct {
	epoch string
	keys  []jose.JSONWebKey
	asked time.Time
	seen  map[string]goodbye // by token id
}

// goodbye is a logout token that came.
type goodbye struct {
	subject string
	came    time.Time
	at      time.Time // when it was signed
	until   time.Time // it could be sent again until then
}

// leftSince says whether a's person signed out over there after the answer that made a. That message ended
// their sessions here, and this one was still being opened. Asked where it is opened, in the transaction:
// a message that comes later finds the session.
func (s *Service) leftSince(a *arrival) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range s.logout.seen {
		if l.subject == a.subject && (l.at.After(a.signed) || l.came.After(a.asked)) { // it signs whole seconds, so the same one says nothing
			return true
		}
	}
	return false
}

func errLeft(name string) error {
	return problem(401, "main_signed_out", "You signed out on "+name, "That was while you were on the way, so nobody was signed in here. Start again from the sign-in page.")
}

// MainLogout ends the sessions here of somebody who signed out everywhere on the main instance, or was
// disabled or deleted there. raw is the token it signed about that.
func (s *Service) MainLogout(ctx context.Context, raw string) error {
	bad := func(why string) error {
		return problem(400, "invalid_request", "This logout message is not valid", why+" No session was ended.")
	}
	pv, st, err := loadMain(ctx, s.st)
	if errors.Is(err, store.ErrNotFound) || err == nil && !pv.Enabled {
		return errNoDoor() // whoever came that way was signed out with it
	}
	if err != nil {
		return err
	}
	keys := &mainKeys{keys: func(ctx context.Context) ([]jose.JSONWebKey, error) { return s.keysForLogout(ctx, pv, st) }}
	tok, err := s.mainVerifier(pv, keys).VerifyLogout(ctx, raw)
	if keys.err != nil {
		return keys.err // not its fault: it is sent again
	}
	if err != nil {
		return bad(peers.Clean(err.Error(), 200) + ".")
	}
	now, skew := s.now(), setMainSkew.Get(s.cfg, config.Instance)
	switch {
	case !strings.EqualFold(keys.typ, LogoutType):
		return bad("It is not typed " + LogoutType + ".")
	case len(tok.Audience) != 1 || tok.Subject == "":
		return bad("It does not name one instance and one person.")
	case tok.Expiry.Sub(tok.IssuedAt) > LogoutLife:
		return bad("It would live longer than two minutes.")
	case tok.IssuedAt.After(now.Add(skew)) || !now.Before(tok.Expiry.Add(skew)):
		return bad(clocksProblem(pv.Name, tok.IssuedAt, now, skew).Detail)
	}
	s.mu.Lock()
	for id, l := range s.logout.seen {
		if now.After(l.until) {
			delete(s.logout.seen, id)
		}
	}
	_, used := s.logout.seen[tok.TokenID]
	full := len(s.logout.seen) >= setFlowMax.Get(s.cfg, config.Instance)
	if !used && !full {
		if s.logout.seen == nil {
			s.logout.seen = map[string]goodbye{}
		}
		s.logout.seen[tok.TokenID] = goodbye{subject: tok.Subject, came: now, at: tok.IssuedAt, until: tok.Expiry.Add(skew)}
		for id, a := range s.arrivals {
			if a.subject == tok.Subject {
				delete(s.arrivals, id)
			}
		}
	}
	s.mu.Unlock()
	switch {
	case used:
		return bad("It was used already.")
	case full:
		return problem(503, "too_many_sign_ins", "Too many logout messages", "Send it again in a minute.")
	}
	n := 0
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		n = 0
		ts, _ := ssoStore(tx)
		if _, now, err := loadMain(ctx, tx); err != nil || now.Epoch != st.Epoch {
			return err
		}
		id, err := ts.GetSSOIdentity(ctx, domain.SSOMain, tok.Subject)
		if errors.Is(err, store.ErrNotFound) {
			return nil // nobody here to sign out
		}
		if err != nil {
			return err
		}
		if n, err = ts.DeleteSSOSessions(ctx, domain.SSOMain, id.UserID, ""); err != nil || n == 0 {
			return err
		}
		return audit.RecordWith(audit.ThroughMain(ctx), s.cfg, tx, audit.Entry{Action: "auth.signed_out", ActorID: id.UserID, TargetKind: "user", TargetID: id.UserID,
			Meta: map[string]any{"method": "main", "main": pv.Name, "sessions": n, "kid": peers.Clean(keys.key.KeyID, 100), "jti": peers.Clean(tok.TokenID, 100)}})
	})
	if err == nil && n > 0 && s.onEnded != nil {
		s.onEnded()
	}
	return err
}

func (s *Service) keysForLogout(ctx context.Context, pv *domain.SSOProvider, st *mainState) ([]jose.JSONWebKey, error) {
	s.mu.Lock()
	if s.logout.epoch != st.Epoch {
		s.logout = logoutKeys{epoch: st.Epoch}
	}
	have, now := s.logout.keys, s.now()
	due := now.Sub(s.logout.asked) >= setMainRefetch.Get(s.cfg, config.Instance)
	if due {
		s.logout.asked = now // before asking: whoever comes meanwhile takes what is there
	}
	s.mu.Unlock()
	if !due {
		if len(have) == 0 {
			return nil, problem(503, "keys_not_read", "The keys of "+pv.Name+" are not known yet", "This server reads them at most every peers.signin.key.refetch. Send it again after that.")
		}
		return have, nil
	}
	keys, err := s.fetchKeys(context.WithoutCancel(ctx), strings.TrimSuffix(pv.Issuer, IssuerPath)) // the client has a time limit
	if err != nil {
		if len(have) > 0 {
			return have, nil
		}
		return nil, err
	}
	s.mu.Lock()
	if s.logout.epoch == st.Epoch {
		s.logout.keys = keys
	}
	s.mu.Unlock()
	return keys, nil
}

// MainStateCookie and ArrivalCookie are named and scoped so that, over https, no other site under the
// same domain can plant them: an app next to this dashboard could otherwise put its own sign-in into
// somebody's browser and have them connect it to their account.
func MainStateCookie(secure bool, value string, maxAge time.Duration) *http.Cookie {
	return hostCookie("kild_main_state", secure, value, maxAge, http.SameSiteLaxMode) // the way back is a link from another site
}

// ArrivalCookie names the arrival in this browser. Only this instance's own page needs it.
func ArrivalCookie(secure bool, value string, maxAge time.Duration) *http.Cookie {
	return hostCookie("kild_arrival", secure, value, maxAge, http.SameSiteStrictMode)
}

func hostCookie(name string, secure bool, value string, maxAge time.Duration, same http.SameSite) *http.Cookie {
	if secure {
		name = "__Host-" + name
	}
	age := int(maxAge.Seconds())
	if value == "" {
		age = -1
	}
	return &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: age, HttpOnly: true, Secure: secure, SameSite: same}
}

package peerauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/peers"
	"github.com/lu2000luk/kild/core/sso"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/tokens"
)

// The five addresses other servers and browsers use: discovery, keys, register, authorize, token.

// Discovery is the OpenID Connect discovery document. An ordinary client library works with it, which is
// how the tests check that nothing here is of our own making.
func (s *Service) Discovery(ctx context.Context) (map[string]any, error) {
	if err := s.off(ctx); err != nil {
		return nil, err
	}
	iss := s.issuerURL()
	return map[string]any{
		"issuer": iss, "authorization_endpoint": iss + "/authorize", "token_endpoint": iss + "/token", "jwks_uri": iss + "/keys",
		"response_types_supported": []string{"code"}, "response_modes_supported": []string{"query"}, "grant_types_supported": []string{"authorization_code"},
		"subject_types_supported": []string{"public"}, "id_token_signing_alg_values_supported": []string{string(jose.ES256)},
		"token_endpoint_auth_methods_supported": []string{"client_secret_basic", "client_secret_post"}, "code_challenge_methods_supported": []string{"S256"},
		"scopes_supported": []string{"openid", "email", "profile"},
		"claims_supported": []string{"iss", "sub", "aud", "exp", "iat", "auth_time", "nonce", "amr", "jti", "email", "email_verified", "name"},
		"authorization_response_iss_parameter_supported": true, "request_uri_parameter_supported": false,
		"backchannel_logout_supported": true, "backchannel_logout_session_supported": false,
	}, nil
}

func refuse(status int, code, what, why, fix string) *tokens.ExchangeError {
	return &tokens.ExchangeError{Status: status, Code: code, What: what, Why: why, Fix: fix}
}

// refusal is any error as one of the OAuth endpoints says it.
func refusal(err error) error {
	if p := (*sso.Problem)(nil); errors.As(err, &p) {
		return refuse(p.Status, p.Code, p.Title, p.Detail, "see the Instances page of that instance.")
	}
	return err
}

// ---- register: the other server's own question ----

// Register answers the server of an instance that follows this one or is about to. With the secret of a
// setup code it gets the lasting one; with that one it hears that it is still known. Either way this
// instance proves which one it is.
func (s *Service) Register(ctx context.Context, q sso.Hello) (*sso.HelloAnswer, error) {
	if len(q.Nonce) < 16 || len(q.Nonce) > 200 {
		return nil, refuse(400, "invalid_request", "The question has no nonce", "It is what the answer is tied to.", "ask with a Kild.")
	}
	now, hash := s.o.Now(), domain.HashSecret(q.Secret)
	c, err := find(ctx, s.o.Store, byID(q.ClientID))
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	o := s.offers[q.ClientID]
	if o != nil && (!same(o.hash, hash) || !now.Before(o.expires)) {
		o = nil
	}
	s.mu.Unlock()
	switch {
	case o == nil && c == nil:
		return nil, refuse(401, "unknown_client", "The main instance does not know this one", "The setup code was used already, ran out or was withdrawn, or an admin over there stopped signing people in here.",
			"make a new setup code on the main instance: Instances, the menu of the card of this one, \"Let people sign in there\".")
	case o == nil && !same(c.Secret, hash) && !same(c.Next, hash):
		return nil, refuse(401, "invalid_client", "The keys do not fit", "One of the two servers was restored from a backup, or the setup code was used already or ran out.",
			"make a new setup code on the main instance and enter it here. Everybody stays connected.")
	}
	if err := s.off(ctx); err != nil {
		return nil, refusal(err)
	}
	peerID, instance := "", ""
	if o != nil {
		peerID, instance = o.peer, o.instance
	} else {
		peerID, instance = c.Peer, c.Instance
	}
	peer, err := s.o.Peers.Get(ctx, peerID)
	if err != nil {
		if peers.CodeOf(err) != "not_found" {
			return nil, err
		}
		return nil, refuse(401, "unknown_client", "It is not on the Instances page of the main instance any more", "An admin there took the card away.", "add it there again and make a new setup code.")
	}
	if q.Instance != instance {
		return nil, refuse(403, "wrong_instance", "This setup code is for "+peer.Name+" ("+peer.URL+")", "A code made for one instance opens no other.", "make one on the card of the instance it is for.")
	}
	if want := peer.URL + sso.CallbackPath(domain.SSOMain); q.Callback != want {
		return nil, refuse(403, "callback_changed", peer.Name+" would send people back to "+peers.Clean(strings.TrimSuffix(q.Callback, sso.CallbackPath(domain.SSOMain)), 120)+", and its card here says "+peer.URL,
			"People go back to the address of the card and nowhere else.", "if that instance has a new address, remove its card here, add it again with the new one and make a setup code. If the card is right, set server.public_url over there to "+peer.URL+", or sso.redirect_base_url when that is set.")
	}
	out := &sso.HelloAnswer{Issuer: s.issuerURL(), Instance: s.o.Peers.Self(ctx), Name: s.o.Peers.Name()}
	if out.Proof, _, err = s.sign(ctx, sso.ProofType, sso.Proof{Issuer: out.Issuer, Audience: q.ClientID, Instance: out.Instance, Nonce: q.Nonce}); err != nil {
		return nil, err
	}
	if q.Check {
		return out, nil
	}
	if err := s.keep(ctx, o, c, q, hash, out); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.asked[q.ClientID] = now
	s.mu.Unlock()
	return out, nil
}

// keep writes what a question changes: a used setup code, a new secret, the first use of the last one,
// that it left or came back, how long its sessions live. Most questions change nothing.
func (s *Service) keep(ctx context.Context, o *offer, c *client, q sso.Hello, hash string, out *sso.HelloAnswer) error {
	lives := min(max(q.SessionSeconds, 0), int64(366*24*time.Hour/time.Second))
	if o == nil && !q.NewSecret && c.Next != hash && q.Leave == !c.Left.IsZero() && (q.Leave || lives == c.Lives) {
		return nil
	}
	now := s.o.Now().UTC()
	err := s.o.Store.Tx(context.WithoutCancel(ctx), func(tx store.Tx) error {
		c, err := find(ctx, tx, byID(q.ClientID))
		if err != nil {
			return err
		}
		peerID := ""
		if o != nil {
			peerID = o.peer
			if err := s.take(q.ClientID, o); err != nil {
				return err
			}
			if c == nil {
				c = &client{Peer: o.peer, ID: q.ClientID}
			}
			c.Instance, c.Callback, c.Since, c.By = o.instance, q.Callback, now, o.by
			out.Secret = random(32)
			c.Secret, c.Next, c.Left = domain.HashSecret(out.Secret), "", time.Time{}
		} else {
			if c == nil || !same(c.Secret, hash) && !same(c.Next, hash) {
				return refuse(401, "unknown_client", "The main instance does not know this one", "An admin over there stopped it just now.", "make a new setup code on the main instance.")
			}
			peerID = c.Peer
			if c.Next == hash {
				c.Secret, c.Next = hash, ""
			}
			switch {
			case q.Leave && c.Left.IsZero():
				c.Left = now
			case !q.Leave:
				c.Left = time.Time{}
			}
			if q.NewSecret && !q.Leave {
				out.Secret = random(32)
				c.Next = domain.HashSecret(out.Secret)
			}
		}
		if !q.Leave {
			c.Lives = lives
		}
		if err := putClient(ctx, tx, c); err != nil {
			return err
		}
		if err := tx.Emit(store.NewEvent(ctx, domain.TopicInstance, "peer.updated", peerID, nil)); err != nil || o == nil {
			return err
		}
		return audit.RecordWith(ctx, s.o.Config, tx, audit.Entry{Action: "peer.signin.used", ActorID: "system", TargetKind: "peer", TargetID: o.peer, TargetName: q.Callback,
			Meta: map[string]any{"instanceId": o.instance, "clientId": q.ClientID, "offeredBy": o.by}})
	})
	return err
}

// take ends a setup code. An error: somebody was faster.
func (s *Service) take(clientID string, o *offer) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.offers[clientID] != o {
		return refuse(401, "invalid_client", "This setup code was used already", "It works once.", "make a new one on the main instance.")
	}
	delete(s.offers, clientID)
	return nil
}

// ---- authorize: somebody's browser ----

// grant is what a code stands for.
type grant struct {
	client    string // its id
	callback  string
	challenge string
	nonce     string
	who       *auth.Principal
	expires   time.Time
}

// Asked is where a browser that came to authorize goes.
type Asked struct {
	To     string // back to the other instance, with a code or with an error it explains
	SignIn bool   // to the sign-in page first
	Again  bool   // though somebody is signed in: that was too long ago
}

var (
	reChallenge = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	reVerifier  = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
)

// Authorize answers a browser that another instance sent here. An error is for a page of this instance:
// when it is not certain who asks, nobody is sent anywhere (RFC 9700 4.11.2).
func (s *Service) Authorize(ctx context.Context, p *auth.Principal, q url.Values) (*Asked, error) {
	c, err := find(ctx, s.o.Store, byID(q.Get("client_id")))
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, problem(400, "unknown_client", "Nobody signs in there through this instance",
			"The instance you came from is not one that people here may sign in on, or not any more. Go back to it and sign in with the password you have there. An admin here can let people sign in there on the Instances page.")
	}
	if len(q["redirect_uri"]) != 1 || q.Get("redirect_uri") != c.Callback {
		return nil, problem(400, "wrong_address", "This sign-in would lead somewhere else",
			"It asks to send you to "+peers.Clean(q.Get("redirect_uri"), 120)+", which is not the address of the instance it names. If that instance has a new address, an admin makes a new setup code for it on the Instances page here. Otherwise somebody tries to get at your account: close this page.")
	}
	back := func(v url.Values) *Asked {
		if st := q.Get("state"); st != "" {
			v.Set("state", st)
		}
		v.Set("iss", s.issuerURL()) // RFC 9207
		return &Asked{To: c.Callback + "?" + v.Encode()}
	}
	no := func(code, why string) (*Asked, error) {
		return back(url.Values{"error": {code}, "error_description": {why}}), nil
	}
	if err := s.off(ctx); err != nil {
		if p := (*sso.Problem)(nil); errors.As(err, &p) {
			return no("unauthorized_client", p.Title)
		}
		return nil, err
	}
	maxAge := int64(-1)
	if v := q.Get("max_age"); v != "" {
		if maxAge, err = strconv.ParseInt(v, 10, 32); err != nil || maxAge < 0 {
			return no("invalid_request", "max_age is not a number of seconds")
		}
	}
	for _, k := range []string{"client_id", "response_type", "scope", "state", "nonce", "code_challenge", "code_challenge_method", "max_age", "prompt"} {
		if len(q[k]) > 1 || len(q.Get(k)) > 512 {
			return no("invalid_request", k+" is there twice or too long")
		}
	}
	switch {
	case q.Has("request") || q.Has("request_uri"):
		return no("request_not_supported", "send the parameters themselves")
	case q.Get("response_type") != "code":
		return no("unsupported_response_type", "only response_type=code")
	case !slices.Contains(strings.Fields(q.Get("scope")), "openid"):
		return no("invalid_scope", "scope has to contain openid")
	case q.Get("code_challenge_method") != "S256" || !reChallenge.MatchString(q.Get("code_challenge")):
		return no("invalid_request", "PKCE with code_challenge_method=S256 is required")
	}
	switch {
	case p != nil && p.Session == nil:
		return nil, problem(403, "needs_browser", "Only a signed-in browser can do this", "An access token signs nobody in on another instance, whoever it belongs to. Open the page in a browser.")
	case p != nil && p.ThroughMain():
		return nil, problem(403, "follows", "This session came from another instance", "It signs nobody in on a third one. Sign in here with your password for this instance.")
	case p == nil && q.Get("prompt") == "none":
		return no("login_required", "nobody is signed in here")
	case p == nil:
		return &Asked{SignIn: true}, nil
	}
	if slices.Contains(strings.Fields(q.Get("prompt")), "login") {
		maxAge = 0 // the same thing (OpenID Connect Core 3.1.2.1)
	}
	now := s.o.Now()
	// Never less than a minute: that is what the way back from the sign-in page may take.
	if old := now.Sub(p.Session.CreatedAt); maxAge >= 0 && old > max(time.Duration(maxAge)*time.Second, time.Minute) {
		if q.Get("prompt") == "none" {
			return no("login_required", "the sign-in here is older than max_age")
		}
		return &Asked{SignIn: true, Again: true}, nil
	}
	if !c.lets(p.User.ID) {
		if q.Get("prompt") == "none" {
			return no("access_denied", "not everybody may sign in there")
		}
		// On a page of this instance: the other one learns the names of those who may, and of nobody else.
		ask, err := s.admins(ctx)
		if err != nil {
			return nil, err
		}
		there := "that instance"
		if peer, err := s.o.Peers.Get(ctx, c.Peer); err == nil {
			there = peer.Name
		}
		return nil, problem(403, "not_allowed_there", "You may not sign in on "+there+" with your account here", fmt.Sprintf("The admins here picked who may. Ask %s, or go back and sign in with the password you have there.", ask))
	}
	s.catchUp(ctx, c, p.User.ID)
	now = s.o.Now()
	code := random(32)
	g := &grant{client: c.ID, callback: c.Callback, challenge: q.Get("code_challenge"), nonce: q.Get("nonce"), who: p, expires: now.Add(setCodeTTL.Get(s.o.Config, config.Instance))}
	s.mu.Lock()
	for _, m := range []map[string]*grant{s.codes, s.used} {
		for k, g := range m {
			if now.After(g.expires) {
				delete(m, k)
			}
		}
	}
	full := len(s.codes) >= setMaxCodes.Get(s.o.Config, config.Instance)
	if !full {
		s.codes[domain.HashSecret(code)] = g
	}
	s.mu.Unlock()
	if full {
		return no("temporarily_unavailable", "too many sign-ins at once, try again in a minute")
	}
	return back(url.Values{"code": {code}}), nil
}

// admins are who can let somebody use the sign-in, for a sentence.
func (s *Service) admins(ctx context.Context) (string, error) {
	var names []string
	for page := (store.Page{Limit: 500}); ; {
		l, err := s.o.Store.ListUsers(ctx, page)
		if err != nil {
			return "", err
		}
		for _, u := range l.Items {
			if u.DisabledAt == nil && u.Name != "" && (u.Role == domain.InstanceOwner || u.Role == domain.InstanceAdmin) {
				names = append(names, u.Name)
			}
		}
		if page.After = l.Next; l.Next == "" {
			break
		}
	}
	if len(names) == 0 {
		return "an admin of " + s.o.Peers.Name(), nil
	}
	return strings.Join(names[:min(len(names), 3)], " or "), nil
}

// ---- token: the other server fetches what the code stands for ----

// TokenAnswer is OpenID Connect's token response.
type TokenAnswer struct {
	AccessToken string `json:"access_token" doc:"Demanded by the standard. It opens nothing: no route of this server takes it."`
	TokenType   string `json:"token_type"`
	ExpiresIn   int    `json:"expires_in"`
	IDToken     string `json:"id_token"`
}

type claims struct {
	Issuer        string   `json:"iss"`
	Subject       string   `json:"sub"` // the person's id here, which is never given out twice
	Audience      string   `json:"aud"`
	Expiry        int64    `json:"exp"`
	IssuedAt      int64    `json:"iat"`
	ID            string   `json:"jti"`
	AuthTime      int64    `json:"auth_time,omitempty"`
	Nonce         string   `json:"nonce,omitempty"`
	AMR           []string `json:"amr,omitempty"`
	Email         string   `json:"email,omitempty"`
	EmailVerified *bool    `json:"email_verified,omitempty"`
	Name          string   `json:"name,omitempty"`
	Events        any      `json:"events,omitempty"` // logout.go
}

// Token gives the server of an instance the signed answer for a code. The client comes from the
// Authorization header (basic) or the form; never from both.
func (s *Service) Token(ctx context.Context, clientID, secret string, basic bool, form url.Values) (*TokenAnswer, error) {
	for k, v := range form {
		if len(v) > 1 {
			return nil, refuse(400, "invalid_request", k+" is there twice", "Then two readers could see two different requests.", "send every field once.")
		}
	}
	if !basic {
		clientID, secret = form.Get("client_id"), form.Get("client_secret")
	} else if form.Has("client_secret") || form.Has("client_id") && form.Get("client_id") != clientID {
		return nil, refuse(400, "invalid_request", "The client names itself twice", "The Authorization header and the form both do.", "use one of them.")
	}
	c, err := find(ctx, s.o.Store, byID(clientID))
	if err != nil {
		return nil, err
	}
	if hash := domain.HashSecret(secret); c == nil || !same(c.Secret, hash) && !same(c.Next, hash) {
		return nil, refuse(401, "invalid_client", "The keys do not fit", "This instance does not know the other one, or its secret is another one now.", "make a new setup code on the main instance and enter it on the other one.")
	}
	if err := s.off(ctx); err != nil {
		return nil, refusal(err)
	}
	if form.Get("grant_type") != "authorization_code" {
		return nil, refuse(400, "unsupported_grant_type", "Only grant_type=authorization_code", "There are no other ways to get a token here.", "send the code from the callback.")
	}
	// However it goes on, the code is gone: one that somebody else holds too is worth nothing after this.
	id, now := domain.HashSecret(form.Get("code")), s.o.Now()
	s.mu.Lock()
	g, again := s.codes[id], s.used[id]
	delete(s.codes, id)
	if g != nil {
		x := *g
		x.expires = now.Add(setTokenTTL.Get(s.o.Config, config.Instance)) // how long a second use is noticed
		s.used[id] = &x
	}
	s.mu.Unlock()
	bad := func(what, why string) error {
		return refuse(400, "invalid_grant", what, why, "start again from the sign-in page.")
	}
	switch {
	case g == nil && again != nil:
		if err := s.twice(ctx, again); err != nil {
			return nil, err
		}
		return nil, bad("This code was used already", "It works once. Because somebody else may have it, the person is signed out there.")
	case g == nil:
		return nil, bad("This code is not known", "It ran out, or this server was restarted meanwhile.")
	case g.client != c.ID:
		return nil, bad("This code is for another instance", "Each code is for the one that asked for it.")
	case !now.Before(g.expires):
		return nil, bad("This code ran out", "It works for "+setCodeTTL.Get(s.o.Config, config.Instance).String()+" (peers.signin.code.ttl).")
	case form.Get("redirect_uri") != g.callback:
		return nil, bad("The address is another one", "redirect_uri has to be the one the sign-in began with.")
	case !fits(form.Get("code_verifier"), g.challenge):
		return nil, bad("The verifier does not fit", "Whoever fetches the answer is not who began the sign-in (PKCE).")
	}
	// The person may have been disabled, or signed out, or taken off the list since the browser was here.
	u := g.who.User
	if err := s.o.Auth.Revalidate(ctx, g.who); errors.Is(err, auth.ErrUnauthenticated) || errors.Is(err, auth.ErrDisabled) {
		return nil, bad("The person is not signed in here any more", "They signed out, or their account was disabled, while they were on the way.")
	} else if err != nil {
		return nil, err
	}
	if !c.lets(u.ID) {
		return nil, bad("The person may not use this sign-in any more", "An admin of the main instance took them off the list just now.")
	}
	if u, err = s.o.Store.GetUser(ctx, u.ID); err != nil {
		return nil, err
	}
	ttl, unproven := setTokenTTL.Get(s.o.Config, config.Instance), false
	idc := claims{Issuer: s.issuerURL(), Subject: u.ID, Audience: c.ID, IssuedAt: now.Unix(), Expiry: now.Add(ttl).Unix(), ID: random(16),
		AuthTime: g.who.Session.CreatedAt.Unix(), Nonce: g.nonce, Email: u.Email, EmailVerified: &unproven, Name: u.Name}
	if g.who.Session.Provider == "" {
		idc.AMR = []string{"pwd"} // RFC 8176. Kild has no second factor, and what another provider asked for it does not know.
	}
	raw, kid, err := s.sign(ctx, "JWT", idc)
	if err != nil {
		return nil, err
	}
	if err := s.visited(ctx, c, g.who.Session, u, idc.ID, kid); errors.Is(err, errLeftMeanwhile) {
		return nil, bad("The person is not signed in here any more", "They signed out, or their account was disabled, while they were on the way.")
	} else if err != nil {
		return nil, err
	}
	return &TokenAnswer{AccessToken: random(32), TokenType: "Bearer", ExpiresIn: int(ttl / time.Second), IDToken: raw}, nil
}

func fits(verifier, challenge string) bool {
	sum := sha256.Sum256([]byte(verifier))
	return reVerifier.MatchString(verifier) && same(base64.RawURLEncoding.EncodeToString(sum[:]), challenge)
}

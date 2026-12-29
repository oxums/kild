package api

// One sign-in for several Kilds (D388), both sides of it:
//   - /v1/peers/issuer and /v1/peers/{id}/signin: this instance signs people in on other ones (core/peerauth).
//   - /v1/peers/main and /v1/peers/signin: people come in here through another one (core/sso/main.go). The
//     way back from it is the callback every provider has, /v1/sso/main/callback.
//
// Live, on the instance topic: peer.main_changed, peer.main_silent and peer.signin_cut_off here, and
// peer.updated for the card of an instance that uses the sign-in of this one.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/peerauth"
	"github.com/lu2000luk/kild/core/sso"
	"github.com/lu2000luk/kild/core/tokens"
)

const (
	issuerTokenPath = sso.IssuerPath + "/token"
	mainConfirmPath = "/v1/peers/main/confirm"
)

func (s *Server) initIssuer() {
	s.issuer = peerauth.New(peerauth.Options{Store: s.st, Config: s.cfg, Auth: s.Auth, Peers: s.peers, Jobs: s.jobs, Logger: s.log,
		BaseURL: func() string { return s.team.sso.BaseURL(nil) }})
}

// ---- telling people ----

func init() {
	for _, t := range []notify.EventType{
		{Name: "peer.main_changed", Group: "Instances", Title: "Who signs people in here changed", Description: "An admin chose a main instance, switched it off or cut it off, or the main instance stopped signing people in here.", Severity: notify.Warning},
		{Name: "peer.account_connected", Group: "Instances", Title: "Your account was connected", Description: "Your account here was connected to one on the main instance, which can sign you in from then on. Only you are told, in your inbox.", Severity: notify.Warning},
	} {
		notify.RegisterEvent(t)
	}
}

// mainChanged is sso.Options.OnMain: every admin hears that who gets in here changed.
func (s *Server) mainChanged(ctx context.Context, what, name, by string) {
	by = cmp.Or(by, "An admin")
	n := notify.Notification{Event: "peer.main_changed", Severity: notify.Warning, Link: "/settings/instances", Fields: map[string]string{"Main instance": name}}
	switch what {
	case "used":
		n.Title = "People sign in here with accounts of " + name
		n.Body = by + " chose it as the main instance. Whoever runs it can sign in here as anyone who connects an account. If that is not right, switch it off on the Instances page."
	case "off":
		n.Title = "Nobody signs in here through " + name + " any more"
		n.Body = by + " switched it off. Everybody signs in with the password they have here."
	case "cut_off":
		n.Title = name + " was cut off"
		n.Body = by + " ended every session that came through it, and what was made in them. The Instances page says how much that was."
	default:
		n.Title = name + " signs nobody in here any more"
		n.Body = "It ended this itself. Everybody signs in with the password they have here."
	}
	if err := (lazyNotify{s}).Send(context.WithoutCancel(ctx), n); err != nil {
		s.log.Warn("telling admins about the main instance", "what", what, "err", err)
	}
}

// mainConnected is sso.Options.OnConnected: the person hears it, so nobody else can do it unnoticed.
func (s *Server) mainConnected(ctx context.Context, u *domain.User, there string, replaced bool) {
	name, _, _ := sso.Follows(ctx, s.st)
	n := notify.Notification{Event: "peer.account_connected", Severity: notify.Warning, UserIDs: []string{u.ID}, Link: "/team?section=account",
		Title: "Your account was connected to " + cmp.Or(there, "an account") + " on " + name,
		Body:  "It can sign you in here from now on. If that was not you, disconnect it on your account page and tell an admin."}
	if replaced {
		n.Body = "It can sign you in here from now on, and the account that was connected before cannot any more. If that was not you, disconnect it on your account page and tell an admin."
	}
	if err := (lazyNotify{s}).Send(ctx, n); err != nil {
		s.log.Warn("telling somebody that their account was connected", "user", u.ID, "err", err)
	}
}

// ---- routes ----

func (s *Server) registerPeerAuth() {
	s.registerIssuer()
	s.registerMain()
}

// registerIssuer: this instance signs people in on others.
func (s *Server) registerIssuer() {
	tags := []string{"Single sign-on"}
	type issuerOut struct{ Body *peerauth.View }
	look := func(ctx context.Context) (*issuerOut, error) {
		v, err := s.issuer.Look(ctx)
		if err != nil {
			return nil, s.fail(err)
		}
		return &issuerOut{v}, nil
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-sign-in-for-others", Method: http.MethodGet, Path: sso.IssuerPath, Tags: tags,
		Summary: "Signing people in on other instances (admins)", Description: "Whether this is the main instance, which others use its sign-in, who may, and who left here without another instance having heard it yet. Live: peer.updated on the instance topic."},
		func(ctx context.Context, _ *empty) (*issuerOut, error) {
			if _, err := s.instanceAdmin(ctx, authz.Read); err != nil {
				return nil, s.fail(err)
			}
			return look(ctx)
		})

	type issuerSetIn struct {
		Body struct {
			Enabled bool `json:"enabled"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "set-sign-in-for-others", Method: http.MethodPatch, Path: sso.IssuerPath, Tags: tags,
		Summary: "Make this the main instance, or stop (admins)", Description: "The setting peers.signin.issue, checked first: an instance that uses a main one itself cannot be one, and it has to know its own address (server.public_url). Off: nobody signs in on the others with an account of this one; everybody still does with the password they have there. Audited."},
		func(ctx context.Context, in *issuerSetIn) (*issuerOut, error) {
			p, err := s.instanceAdmin(ctx, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			key, ref := peerauth.SetIssue.Key, config.Ref{Scope: config.ScopeInstance}
			if lock := s.cfg.Resolve(key, config.Instance).Locked; lock != "" {
				return nil, problem(http.StatusConflict, "setting_locked", "Set outside Kild", fmt.Sprintf("%s is set by %s; change it there.", key, lock))
			}
			if in.Body.Enabled {
				if err := s.issuer.Enable(ctx); err != nil {
					return nil, s.fail(err)
				}
			}
			if peerauth.SetIssue.Get(s.cfg, config.Instance) != in.Body.Enabled {
				if err := s.changeSetting(ctx, ref, key, in.Body.Enabled, p.User.ID); err != nil {
					return nil, s.fail(err)
				}
				s.publishSetting(ctx, ref, key)
				s.auditQuiet(ctx, audit.Entry{Action: "peer.signin.issue", TargetKind: "instance", TargetID: s.instanceID(ctx), TargetName: s.instanceName(ctx), After: map[string]any{"enabled": in.Body.Enabled}})
			}
			return look(ctx)
		})

	huma.Register(s.api, huma.Operation{OperationID: "rotate-sign-in-key", Method: http.MethodPost, Path: sso.IssuerPath + "/rotate", Tags: tags,
		Summary: "Change the sign-in key now (admins)", Description: "For the day somebody else may have it. From then on the old key signs nobody in, on any instance: each of them reads the keys at every sign-in, and forgets it the next time it asks this one, at the latest when somebody opens its sign-in page or its Instances page. Nobody has to do anything there. Otherwise it changes by itself every peers.signin.key.rotate. Audited."},
		func(ctx context.Context, _ *empty) (*issuerOut, error) {
			if _, err := s.instanceAdmin(ctx, authz.Manage); err != nil {
				return nil, s.fail(err)
			}
			if err := s.issuer.Rotate(ctx); err != nil {
				return nil, s.fail(err)
			}
			return look(ctx)
		})

	type offerPath struct {
		ID string `path:"id" doc:"The instance on the page (peer_…)."`
	}
	type offerOut struct {
		CacheControl string `header:"Cache-Control"`
		Body         *peerauth.Offer
	}
	huma.Register(s.api, huma.Operation{OperationID: "offer-sign-in", Method: http.MethodPost, Path: "/v1/peers/{id}/signin/offer", Tags: tags,
		Summary: "Let people sign in there with their account here (admins)", Description: "Answers with a setup code. It switches nothing on: an admin of the other instance enters it there. It works once, for peers.signin.offer.ttl, and for no other instance. A new one replaces the one before; what an earlier code set up goes on working until the new one was used. Audited."},
		func(ctx context.Context, in *offerPath) (*offerOut, error) {
			p, err := s.instanceAdmin(ctx, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			o, err := s.issuer.Offer(ctx, p, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &offerOut{CacheControl: "no-store", Body: o}, nil
		})

	type signInPeopleIn struct {
		ID   string `path:"id"`
		Body struct {
			Everyone bool     `json:"everyone" doc:"Everybody who has an account here."`
			People   []string `json:"people,omitempty" maxItems:"10000" doc:"User ids. Only they may, when everyone is false."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "set-sign-in-people", Method: http.MethodPatch, Path: "/v1/peers/{id}/signin", Tags: tags,
		Summary: "Who may sign in there with their account here (admins)", Description: "Counts from the next sign-in on. Also limits whose name and address the other instance learns. Audited."},
		func(ctx context.Context, in *signInPeopleIn) (*issuerOut, error) {
			if _, err := s.instanceAdmin(ctx, authz.Manage); err != nil {
				return nil, s.fail(err)
			}
			if err := s.issuer.Allow(ctx, in.ID, in.Body.Everyone, in.Body.People); err != nil {
				return nil, s.fail(err)
			}
			return look(ctx)
		})

	type signInStopIn struct {
		ID      string `path:"id"`
		Confirm bool   `query:"confirm" doc:"true, to confirm."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "stop-sign-in", Method: http.MethodDelete, Path: "/v1/peers/{id}/signin", Tags: tags,
		Summary: "Stop signing people in there (admins)", Description: "Nobody comes in there with an account of this instance any more, and a setup code that waits is void. Who is signed in there stays so until the session ends, at the latest when the answer says. Starting again takes a new setup code. Needs confirm=true. Audited."},
		func(ctx context.Context, in *signInStopIn) (*issuerOut, error) {
			if _, err := s.instanceAdmin(ctx, authz.Manage); err != nil {
				return nil, s.fail(err)
			}
			x, err := s.peers.Get(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if !in.Confirm {
				return nil, problem(http.StatusPreconditionRequired, "confirmation_required", "Confirmation required",
					"Everybody needs the password they have on "+x.Name+" to sign in there from now on, and starting again takes a new setup code. Repeat the request with ?confirm=true.")
			}
			if err := s.issuer.Stop(ctx, in.ID, x.Name); err != nil {
				return nil, s.fail(err)
			}
			return look(ctx)
		})

	// ---- what the other servers and people's browsers ask: plain handlers ----

	s.mux.HandleFunc("GET "+sso.IssuerPath+"/.well-known/openid-configuration", s.issuerDiscovery)
	s.mux.HandleFunc("GET "+sso.IssuerPath+"/keys", s.issuerKeys)
	s.mux.HandleFunc("POST "+sso.IssuerPath+"/register", s.issuerRegister)
	s.mux.HandleFunc("GET "+sso.IssuerPath+"/authorize", s.issuerAuthorize)
	s.mux.HandleFunc("POST "+issuerTokenPath, s.issuerToken)

	reg := s.api.OpenAPI().Components.Schemas
	schema := func(t reflect.Type, name string) map[string]*huma.MediaType {
		return map[string]*huma.MediaType{"application/json": {Schema: reg.Schema(t, true, name)}}
	}
	object := map[string]*huma.MediaType{"application/json": {Schema: &huma.Schema{Type: "object", AdditionalProperties: true}}}
	refused := func(d string) *huma.Response {
		return &huma.Response{Description: d, Content: schema(reflect.TypeFor[exchangeErr](), "TokenExchangeError")}
	}
	str := func(name, doc string, required bool) *huma.Param {
		return &huma.Param{Name: name, In: "query", Description: doc, Required: required, Schema: &huma.Schema{Type: "string"}}
	}
	oapi := s.api.OpenAPI()
	oapi.AddOperation(&huma.Operation{OperationID: "sign-in-discovery", Method: http.MethodGet, Path: sso.IssuerPath + "/.well-known/openid-configuration", Tags: tags, Security: public,
		Summary: "OpenID Connect discovery of this instance", Description: "Public. This instance as an OpenID Connect provider, for the Kilds its admins picked and for nobody else: there is no way to register another client. 403 issuer_off while it signs nobody in on others.",
		Responses: map[string]*huma.Response{"200": {Description: "The discovery document", Content: object}, "403": refused("It signs nobody in on others")}})
	oapi.AddOperation(&huma.Operation{OperationID: "sign-in-keys", Method: http.MethodGet, Path: sso.IssuerPath + "/keys", Tags: tags, Security: public,
		Summary: "The public keys of what this instance signs", Description: "Public. A JSON Web Key Set (ES256). The next key is in it peers.signin.key.overlap before it signs.",
		Responses: map[string]*huma.Response{"200": {Description: "The keys", Content: object}}})
	oapi.AddOperation(&huma.Operation{OperationID: "sign-in-register", Method: http.MethodPost, Path: sso.IssuerPath + "/register", Tags: tags, Security: public,
		Summary: "An instance that uses this sign-in asks (servers)", Description: "Asked by the server of the other Kild. With the secret of a setup code it gets its lasting one; with that one it hears that it is still known. The answer is signed, so it proves which instance gave it.",
		RequestBody: &huma.RequestBody{Required: true, Content: schema(reflect.TypeFor[sso.Hello](), "Hello")},
		Responses:   map[string]*huma.Response{"200": {Description: "It is known here", Content: schema(reflect.TypeFor[sso.HelloAnswer](), "HelloAnswer")}, "401": refused("Not known here, or another secret"), "403": refused("Another instance or address than the setup code was made for")}})
	oapi.AddOperation(&huma.Operation{OperationID: "sign-in-authorize", Method: http.MethodGet, Path: sso.IssuerPath + "/authorize", Tags: tags,
		Summary: "Somebody signs in on another instance (browser)", Description: "OpenID Connect authorization endpoint: response_type=code and PKCE with S256 only. Needs a session of this instance; a token gets no answer here. Goes back to the address registered for the client, with a code that works once for peers.signin.code.ttl.",
		Parameters: []*huma.Param{str("client_id", "", true), str("redirect_uri", "Exactly the registered one.", true), str("response_type", "code", true), str("scope", "Contains openid.", true),
			str("code_challenge", "", true), str("code_challenge_method", "S256", true), str("state", "", false), str("nonce", "", false), str("max_age", "Seconds since the sign-in here, at most.", false), str("prompt", "none: never show a page.", false)},
		Responses: map[string]*huma.Response{"303": {Description: "Back to the other instance, or to the sign-in page first"}, "400": {Description: "A page that says what is wrong: nobody is sent to an address that is not registered"}}})
	form := &huma.Schema{Type: "object", Properties: map[string]*huma.Schema{}, Required: []string{"grant_type", "code", "redirect_uri", "code_verifier"}}
	for _, k := range []string{"grant_type", "code", "redirect_uri", "code_verifier", "client_id", "client_secret"} {
		form.Properties[k] = &huma.Schema{Type: "string"}
	}
	oapi.AddOperation(&huma.Operation{OperationID: "sign-in-token", Method: http.MethodPost, Path: issuerTokenPath, Tags: tags, Security: public,
		Summary: "Exchange a sign-in code (servers)", Description: "OpenID Connect token endpoint for the server of the other Kild, which shows its client secret (HTTP Basic or in the form). A code works once: a second use signs the person out over there. The access token in the answer opens nothing; no route takes it.",
		RequestBody: &huma.RequestBody{Required: true, Content: map[string]*huma.MediaType{"application/x-www-form-urlencoded": {Schema: form}}},
		Responses:   map[string]*huma.Response{"200": {Description: "The signed answer about the person", Content: schema(reflect.TypeFor[peerauth.TokenAnswer](), "IssuerTokenAnswer")}, "400": refused("The code does not count (error says why)"), "401": refused("The client secret does not fit")}})
}

// writeIssuerErr answers another server the way OAuth does (RFC 6749 5.2), with Kild's own words beside it.
func (s *Server) writeIssuerErr(w http.ResponseWriter, err error) {
	var xe *tokens.ExchangeError
	if !errors.As(err, &xe) {
		if pr, ok := errors.AsType[interface {
			error
			Problem() (int, string, string, string)
		}](err); ok {
			status, code, title, detail := pr.Problem()
			xe = &tokens.ExchangeError{Status: status, Code: code, What: title, Why: detail}
		} else {
			s.log.Error("signing somebody in between instances", "err", err)
			xe = &tokens.ExchangeError{Status: http.StatusInternalServerError, Code: "server_error", What: "It failed on that server", Why: "It has been logged there.", Fix: "try again; if it keeps failing, an admin of that instance looks at its log (journalctl -u kild)."}
		}
	}
	if xe.Status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Basic realm="kild"`)
	}
	writeExchangeErr(w, xe)
}

func writeNoStore(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store") // RFC 6749 5.1
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) issuerDiscovery(w http.ResponseWriter, r *http.Request) {
	d, err := s.issuer.Discovery(r.Context())
	if err != nil {
		s.writeIssuerErr(w, err)
		return
	}
	writeNoStore(w, d)
}

func (s *Server) issuerKeys(w http.ResponseWriter, r *http.Request) {
	k, err := s.issuer.Keys(r.Context())
	if err != nil {
		s.writeIssuerErr(w, err)
		return
	}
	writeNoStore(w, k)
}

func (s *Server) issuerRegister(w http.ResponseWriter, r *http.Request) {
	var q sso.Hello
	if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
		s.writeIssuerErr(w, &tokens.ExchangeError{Status: http.StatusBadRequest, Code: "invalid_request", What: "The question is not readable", Why: "It is not the JSON object a Kild sends.", Fix: "ask with a Kild."})
		return
	}
	a, err := s.issuer.Register(r.Context(), q)
	if err != nil {
		s.writeIssuerErr(w, err)
		return
	}
	writeNoStore(w, a)
}

func (s *Server) issuerToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.writeIssuerErr(w, &tokens.ExchangeError{Status: http.StatusBadRequest, Code: "invalid_request", What: "The form cannot be read", Why: err.Error(), Fix: "send application/x-www-form-urlencoded fields."})
		return
	}
	id, secret, basic := r.BasicAuth()
	if basic { // both halves are form-encoded in there (RFC 6749 2.3.1)
		var e1, e2 error
		id, e1 = url.QueryUnescape(id)
		secret, e2 = url.QueryUnescape(secret)
		if e1 != nil || e2 != nil {
			id, secret = "", ""
		}
	}
	a, err := s.issuer.Token(r.Context(), id, secret, basic, r.PostForm)
	if err != nil {
		s.writeIssuerErr(w, err)
		return
	}
	writeNoStore(w, a)
}

// issuerAuthorize is where another instance sends somebody's browser.
func (s *Server) issuerAuthorize(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer") // the address has the way back in it (RFC 9700 4.2.4)
	a, err := s.issuer.Authorize(r.Context(), principalFrom(r.Context()), r.URL.Query())
	switch {
	case err != nil:
		var p *Problem
		if !errors.As(s.fail(err), &p) {
			p = problem(http.StatusInternalServerError, "internal", "This did not work", "Something went wrong on this server. It has been logged. Go back and try again.")
		}
		accessPage(w, p.Status, p.Title, p.Detail)
	case a.SignIn:
		q := url.Values{"next": {r.URL.RequestURI()}}
		if a.Again {
			q.Set("again", "true")
		}
		http.Redirect(w, r, "/signin?"+q.Encode(), http.StatusSeeOther)
	default:
		http.Redirect(w, r, a.To, http.StatusSeeOther) // 303: whatever it was, it goes on as a GET (RFC 9700 4.12)
	}
}

// registerMain: people come in here through another instance.
func (s *Server) registerMain() {
	tags := []string{"Single sign-on"}
	type mainOut struct{ Body *sso.MainView }
	// Without the end of the request: whoever switches it off may have come through it, and their session, and
	// with it the request (whileSignedIn), is over by the time they get the answer.
	status := func(ctx context.Context, p *auth.Principal) (*mainOut, error) {
		m, err := s.team.sso.MainStatus(context.WithoutCancel(ctx), p)
		if err != nil {
			return nil, s.fail(err)
		}
		return &mainOut{m}, nil
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-main-instance", Method: http.MethodGet, Path: "/v1/peers/main", Tags: tags,
		Summary: "The instance whose accounts sign people in here (admins)", Description: "Whether there is one, whether it answers, and how much came in through it. Live: peer.main_changed, peer.main_silent and peer.signin_cut_off on the instance topic."},
		func(ctx context.Context, _ *empty) (*mainOut, error) {
			p, err := s.instanceAdmin(ctx, authz.Read)
			if err != nil {
				return nil, s.fail(err)
			}
			return status(ctx, p)
		})

	type mainUseIn struct {
		Body struct {
			Code  string `json:"code,omitempty" maxLength:"8192" doc:"The setup code an admin of the main instance made for this one. Empty: switch the main instance on again that was switched off here."`
			Check bool   `json:"check,omitempty" doc:"Only say what would happen: nothing is saved and the code still works."`
		}
	}
	type mainUseOut struct {
		Body struct {
			Plan *sso.MainPlan `json:"plan,omitempty" doc:"What the setup code does."`
			Main *sso.MainView `json:"main"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "set-main-instance", Method: http.MethodPut, Path: "/v1/peers/main", Tags: tags,
		Summary: "Let people sign in here with accounts of another instance (admins)",
		Description: "Whoever runs that instance can then sign in here as anyone who connects an account, except where peers.signin.admins asks for this instance's own password. Nobody gets rights here through it: roles and groups it names are not read, and an address finds no account. " +
			"Signing in here with a password goes on working. Audited, and every admin is told."},
		func(ctx context.Context, in *mainUseIn) (*mainUseOut, error) {
			p, err := s.instanceAdmin(ctx, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &mainUseOut{}
			switch {
			case in.Body.Code != "":
				out.Body.Plan, err = s.team.sso.UseMain(ctx, requestFrom(ctx), p, in.Body.Code, in.Body.Check)
			case !in.Body.Check:
				err = s.team.sso.MainOn(ctx, p)
			}
			if err != nil {
				return nil, s.fail(err)
			}
			m, err := status(ctx, p)
			if err != nil {
				return nil, err
			}
			out.Body.Main = m.Body
			return out, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "switch-off-main-instance", Method: http.MethodDelete, Path: "/v1/peers/main", Tags: tags,
		Summary: "Stop signing people in through the main instance (admins)", Description: "At once, and without asking it. Every session that came through it ends, your own too if it is one. Who is connected stays so for the day it is switched on again. For an instance that is not trusted any more: POST /v1/peers/main/cut-off. Audited, and every admin is told."},
		func(ctx context.Context, _ *empty) (*mainOut, error) {
			p, err := s.instanceAdmin(ctx, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := s.team.sso.MainOff(ctx, p); err != nil {
				return nil, s.fail(err)
			}
			return status(ctx, p)
		})

	type mainCutIn struct {
		Confirm bool `query:"confirm" doc:"true, to confirm."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "cut-off-main-instance", Method: http.MethodPost, Path: "/v1/peers/main/cut-off", Tags: tags,
		Summary: "Cut the main instance off (admins)", Description: "For one that is not trusted any more. In one act and without asking it: nobody comes in through it, every session that did ends, and so do the access tokens, terminal links and tunnels made in them, every access that another Kild's Instances page has here, and sign-ins under way. It comes back only with a new setup code, and everybody connects their account once more. " +
			"The same on the server itself, when no session can be trusted: kild peers main cut-off. The audit log of these sessions: GET /v1/audit?actorKind=main. Needs confirm=true. Audited, and every admin is told."},
		func(ctx context.Context, in *mainCutIn) (*mainOut, error) {
			p, err := s.instanceAdmin(ctx, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			if !in.Confirm {
				m, err := s.team.sso.MainStatus(ctx, p)
				if err != nil {
					return nil, s.fail(err)
				}
				return nil, problem(http.StatusPreconditionRequired, "confirmation_required", "Confirmation required",
					fmt.Sprintf("This ends %s, %s made in them and %s of other instances' pages. Accounts, rights and passwords stay%s. Repeat the request with ?confirm=true.",
						count(m.Sessions, "session"), count(m.Made, "access token, terminal link or tunnel", "access tokens, terminal links and tunnels"), count(m.Accesses, "access", "accesses"), alsoMade(m.Accounts)))
			}
			if _, err := s.team.sso.CutOff(context.WithoutCancel(ctx), p); err != nil { // a closed tab does not stop it
				return nil, s.fail(err)
			}
			return status(ctx, p)
		})

	type mainPeopleOut struct {
		Body struct {
			Items []sso.MainPerson `json:"items" nullable:"false"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-main-people", Method: http.MethodGet, Path: "/v1/peers/main/people", Tags: tags,
		Summary: "Who has connected an account of the main instance (admins)", Description: "And when each of them last came in that way."},
		func(ctx context.Context, _ *empty) (*mainPeopleOut, error) {
			p, err := s.instanceAdmin(ctx, authz.Read)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &mainPeopleOut{}
			if out.Body.Items, err = s.team.sso.MainPeople(ctx, p); err != nil {
				return nil, s.fail(err)
			}
			return out, nil
		})

	// ---- the sign-in page ----

	type mainDoorOut struct {
		CacheControl string `header:"Cache-Control"`
		Body         *sso.MainDoor
	}
	huma.Register(s.api, huma.Operation{OperationID: "main-sign-in", Method: http.MethodGet, Path: "/v1/peers/signin", Tags: tags, Security: public,
		Summary: "Can people sign in here through the main instance right now?", Description: "Public, for the sign-in page. This server asks the main instance, at most every peers.signin.check_every, and waits for peers.signin.check_timeout. The form for the password works whatever this says."},
		func(ctx context.Context, _ *empty) (*mainDoorOut, error) {
			d, err := s.team.sso.MainDoor(ctx, true)
			if err != nil {
				return nil, s.fail(err)
			}
			return &mainDoorOut{CacheControl: "no-store", Body: d}, nil
		})

	type mainWelcomeIn struct {
		Again bool `query:"again" doc:"You are signed in, and only confirm who you are to this instance."`
	}
	type mainWelcomeOut struct {
		CacheControl string `header:"Cache-Control"`
		Body         *sso.MainWelcome
	}
	huma.Register(s.api, huma.Operation{OperationID: "describe-main-sign-in", Method: http.MethodGet, Path: mainConfirmPath, Tags: tags, Security: public,
		Summary: "What is still missing to sign in through the main instance", Description: "For the browser that just came back from the main instance: it said who somebody is there, and nobody is signed in here yet. Says how they prove who they are here."},
		func(ctx context.Context, in *mainWelcomeIn) (*mainWelcomeOut, error) {
			w, err := s.team.sso.Welcome(ctx, principalFrom(ctx), s.arrivalOf(requestFrom(ctx)), in.Again)
			if err != nil {
				return nil, s.fail(err)
			}
			return &mainWelcomeOut{CacheControl: "no-store", Body: w}, nil
		})

	type mainConfirmIn struct {
		Body struct {
			Again    bool   `json:"again,omitempty" doc:"You are signed in, and confirm with the password you have on this instance."`
			Email    string `json:"email,omitempty" maxLength:"320" doc:"To connect an account: the address you sign in with here."`
			Password string `json:"password,omitempty" doc:"For this instance. Empty when you just signed in here with another provider: then that settles it."`
			Create   bool   `json:"create,omitempty" doc:"Make an account here (peers.signin.create_accounts), with password as its password."`
		}
	}
	type mainConfirmOut struct {
		SetCookie []http.Cookie `header:"Set-Cookie"`
		Body      struct {
			Session  SessionView `json:"session"`
			Redirect string      `json:"redirect,omitempty" doc:"Where they wanted to go."`
			Until    time.Time   `json:"until" doc:"This browser is not asked again before (peers.signin.confirm_every)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "confirm-main-sign-in", Method: http.MethodPost, Path: mainConfirmPath, Tags: tags, Security: public,
		Summary: "Prove to this instance who you are", Description: "Connects your account here with the one on the main instance, lets an admin in who came through it, or, with again, answers 403 confirm_password: after it a session that came through the main instance may do what outlives it for peers.signin.confirm_every. " +
			"Only this instance's own page can send it. Failed attempts are limited like those of the sign-in form. Audited."},
		func(ctx context.Context, in *mainConfirmIn) (*mainConfirmOut, error) {
			r, p := requestFrom(ctx), principalFrom(ctx)
			done, err := s.team.sso.Settle(ctx, p, s.arrivalOf(r), sso.SettleInput{Again: in.Body.Again, Email: in.Body.Email, Password: in.Body.Password, Create: in.Body.Create}, s.Auth.MetaOf(r))
			if err != nil {
				if done != nil && done.Tried != "" {
					s.auditSignIn(ctx, done.Tried, nil, err)
				}
				return nil, s.fail(err)
			}
			confirmed, at, err := s.Auth.ConfirmCookie(r, done.User)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &mainConfirmOut{SetCookie: []http.Cookie{confirmed}}
			if done.Session != nil {
				p = &auth.Principal{User: done.User, Session: done.Session}
				out.SetCookie = append(out.SetCookie, s.Auth.SessionCookie(r, done.Cookie, done.Session.ExpiresAt))
			}
			if in.Body.Again {
				s.auditQuiet(ctx, audit.Entry{Action: "auth.confirmed", TargetKind: "user", TargetID: p.User.ID, TargetName: p.User.Email, Meta: map[string]any{"method": "password"}})
			} else {
				out.SetCookie = append(out.SetCookie, *sso.ArrivalCookie(s.Auth.Secure(r), "", 0))
			}
			now := *p
			now.ConfirmedAt = at
			out.Body.Session, out.Body.Redirect, out.Body.Until = s.sessionView(ctx, &now), done.Redirect, at.Add(s.Auth.ConfirmEvery())
			return out, nil
		})

	// ---- plain handlers ----

	s.mux.HandleFunc("GET /v1/peers/signin/start", s.mainStart)
	s.mux.HandleFunc("POST "+sso.MainLogoutPath, s.mainLogout)
	reg := s.api.OpenAPI().Components.Schemas
	refused := &huma.Response{Description: "Nobody was signed out (error says why)", Content: map[string]*huma.MediaType{"application/json": {Schema: reg.Schema(reflect.TypeFor[exchangeErr](), true, "TokenExchangeError")}}}
	oapi := s.api.OpenAPI()
	oapi.AddOperation(&huma.Operation{OperationID: "start-main-sign-in", Method: http.MethodGet, Path: "/v1/peers/signin/start", Tags: tags, Security: public,
		Summary: "Sign in here through the main instance (browser)", Description: "Where the main instance's Open leads, and the button on the sign-in page. Somebody who is signed in here already goes straight on. When the main instance does not answer they get the sign-in page, which still leads to where they wanted to go. It changes nothing and leads nowhere outside this instance.",
		Parameters: []*huma.Param{{Name: "to", In: "query", Description: "A path on this instance (default /).", Schema: &huma.Schema{Type: "string"}}},
		Responses:  map[string]*huma.Response{"303": {Description: "To the main instance, to the path, or to the sign-in page"}}})
	oapi.AddOperation(&huma.Operation{OperationID: "main-signed-out", Method: http.MethodPost, Path: sso.MainLogoutPath, Tags: tags, Security: public,
		Summary: "The main instance says that somebody left (servers)", Description: "OpenID Connect Back-Channel Logout: signs the person out here who signed out everywhere on the main instance, or was disabled or deleted there. The token is signed with its key, works once and for two minutes at most.",
		RequestBody: &huma.RequestBody{Required: true, Content: map[string]*huma.MediaType{"application/x-www-form-urlencoded": {Schema: &huma.Schema{Type: "object", Required: []string{"logout_token"}, Properties: map[string]*huma.Schema{"logout_token": {Type: "string"}}}}}},
		Responses:   map[string]*huma.Response{"200": {Description: "Nobody with that account is signed in here through it any more"}, "400": refused, "404": refused}})
}

// alsoMade ends the sentence on what a cut-off leaves with the accounts that people made here themselves.
func alsoMade(n int) string {
	if n == 0 {
		return ""
	}
	return ", also " + count(n, "account that somebody made that way and whose address nobody checked", "accounts that people made that way and whose addresses nobody checked")
}

// count is "1 session" or "3 sessions".
func count(n int, one string, many ...string) string {
	if n == 1 {
		return "1 " + one
	}
	if len(many) > 0 {
		return fmt.Sprint(n, " ", many[0])
	}
	return fmt.Sprint(n, " ", one, "s")
}

// toSignIn shows the sign-in page with what went wrong on the way through the main instance.
func toSignIn(w http.ResponseWriter, r *http.Request, next string, err error) {
	q := url.Values{"sso_error": {explain(err)}, "via": {domain.SSOMain}}
	if next != "" && next != "/" {
		q.Set("next", next)
	}
	http.Redirect(w, r, "/signin?"+q.Encode(), http.StatusSeeOther)
}

// mainStart sends a browser to the main instance. The flow begins here and not over there, so its state is
// this instance's own and nobody can be handed a finished sign-in.
func (s *Server) mainStart(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	to := sso.SafeRedirect(r.URL.Query().Get("to"))
	if p := principalFrom(r.Context()); p != nil && p.Session != nil {
		http.Redirect(w, r, to, http.StatusSeeOther)
		return
	}
	authURL, state, err := s.team.sso.StartMain(r.Context(), to)
	if err != nil {
		toSignIn(w, r, to, s.fail(err))
		return
	}
	http.SetCookie(w, sso.MainStateCookie(s.Auth.Secure(r), state, s.team.sso.FlowTTL()))
	http.Redirect(w, r, authURL, http.StatusSeeOther)
}

// mainCallback is where the main instance sends the browser back to.
func (s *Server) mainCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	gone := sso.MainStateCookie(s.Auth.Secure(r), "", 0)
	http.SetCookie(w, gone)
	res, err := s.team.sso.MainCallback(r.Context(), r.URL.Query(), cookieOf(r, gone), func(u *domain.User) time.Time { return s.Auth.ConfirmedAt(r, u) }, s.Auth.MetaOf(r))
	switch {
	case err != nil:
		err = s.fail(err)
		// Whoever reads the log after a cut-off sees what was still tried. A callback that belongs to no
		// sign-in is left out: anybody can make up as many as they like.
		if reason := codeOf(err); reason != "sso_state_mismatch" {
			s.auditQuiet(r.Context(), audit.Entry{Action: "auth.sign_in_failed", ActorID: "system", TargetKind: "sso_provider", TargetID: domain.SSOMain, Meta: map[string]any{"method": "main", "reason": reason}})
		}
		toSignIn(w, r, res.Redirect, err)
	case res.Arrival != "":
		http.SetCookie(w, sso.ArrivalCookie(s.Auth.Secure(r), res.Arrival, s.team.sso.FlowTTL()))
		http.Redirect(w, r, "/signin/connect", http.StatusSeeOther)
	default:
		c := s.Auth.SessionCookie(r, res.Cookie, res.Principal.Session.ExpiresAt)
		http.SetCookie(w, &c)
		http.Redirect(w, r, res.Redirect, http.StatusSeeOther)
	}
}

// cookieOf is what r's browser has under the name of c. Over https that name begins with __Host-, and the one
// without it is not looked at: another site under the same domain could have planted that.
func cookieOf(r *http.Request, c *http.Cookie) string {
	if got, err := r.Cookie(c.Name); err == nil {
		return got.Value
	}
	return ""
}

func (s *Server) arrivalOf(r *http.Request) string {
	return cookieOf(r, sso.ArrivalCookie(s.Auth.Secure(r), "", 0))
}

func codeOf(err error) string {
	var p *Problem
	if errors.As(err, &p) {
		return p.Code
	}
	return "error"
}

// mainLogout hears from the main instance that somebody left there.
func (s *Server) mainLogout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store") // OpenID Connect Back-Channel Logout 2.8
	if err := r.ParseForm(); err != nil {
		s.writeIssuerErr(w, &tokens.ExchangeError{Status: http.StatusBadRequest, Code: "invalid_request", What: "The form cannot be read", Why: err.Error(), Fix: "send application/x-www-form-urlencoded fields."})
		return
	}
	if err := s.team.sso.MainLogout(r.Context(), r.PostForm.Get("logout_token")); err != nil {
		s.writeIssuerErr(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// peerSignIns are the two marks of the cards: which one is the main instance, and where people sign in with
// their account here.
func (s *Server) peerSignIns(ctx context.Context) (func(*PeerView), error) {
	there, err := s.issuer.States(ctx)
	if err != nil {
		return nil, err
	}
	main, err := sso.MainInstance(ctx, s.st)
	return func(v *PeerView) {
		v.Main, v.SignIn = main != "" && v.Peer.InstanceID == main, there[v.Peer.ID]
	}, err
}

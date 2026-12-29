package access

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"crypto/rand"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/challenge"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/router/edge"
	"github.com/lu2000luk/kild/core/router/gate"
	"github.com/lu2000luk/kild/core/share"
	"github.com/lu2000luk/kild/core/store"
)

// The sign-in pages under <reserved>/access/ (core/challenge passes them on
// with what the router told it: the service, the project, the client
// address the gate trusted, the host).
//
//	GET  login     the card with the policy's ways in (silent renewal first)
//	POST password  the shared password
//	POST email     sends a code (the same answer for every address)
//	POST code      checks the code
//	GET  kild, sso to Kild's own host, which hands the sign-in back (handoff)
//	GET  callback  the handoff's one-time code
//	POST logout    ends this browser's session
//	GET  jwks.json the project's keys for X-Kild-Identity
//	GET/POST share a share link's pass (and its password)
//	tcp/*          signing kild-tcp in (tcp.go)

// FormCookie is set with the sign-in page and sent back with each form: it
// ties the form to this browser (login CSRF) and shows cookies work.
const FormCookie = "kild_access_form"

func init() {
	notify.RegisterEvent(notify.EventType{Name: "access.code", Group: "Access", Title: "Sign-in code",
		Description: "A one-time code emailed to someone signing in to a protected service.", Severity: notify.Info})
}

// target is the service a visit is for, as the head revision has it.
type target struct {
	v        challenge.Visit
	env      string
	res      *domain.Resource
	name     string
	policy   Policy
	on       bool
	state    *stateRecord
	project  *projectRecord
	cfg      gate.AccessConfig
	link     *share.Link
	accent   string
	keys     []gate.Key
	chain    config.Chain
	maxAge   int
	nowUnix  int64
	clientIP string
}

// EnvOf finds a resource's environment (set by the API: its index).
type EnvOf func(ctx context.Context, resourceID string) (string, error)

// ServeVisit is challenge.AccessPages.
func (s *Service) ServeVisit(envOf EnvOf) func(w http.ResponseWriter, r *http.Request, v challenge.Visit) {
	return func(w http.ResponseWriter, r *http.Request, v challenge.Visit) {
		ctx := r.Context()
		if v.Path == "/jwks.json" && r.Method == http.MethodGet {
			keys, err := s.JWKS(ctx, v.Project)
			if err != nil {
				http.Error(w, "Kild: the keys could not be read; try again.", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "public, max-age=300")
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
			return
		}
		t, err := s.target(ctx, envOf, v)
		if err != nil {
			s.render(w, http.StatusServiceUnavailable, &target{v: v}, "Sign-in is unavailable", "Kild could not read this service's access settings ("+err.Error()+"). Try again in a moment.", page{Retry: v.Reserved + "/access/login"})
			return
		}
		if s.serveTCP(w, r, t, v) {
			return
		}
		back := func(rd string) string {
			if rd = challenge.SafeRedirect(rd, v.Reserved); rd == "/" {
				return v.CookiePath + "/" // a TCP address's own page, not Kild's dashboard above it
			}
			return rd
		}
		rd := back(r.URL.Query().Get("rd"))
		if r.Method == http.MethodPost {
			r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
			if err := r.ParseForm(); err != nil {
				s.render(w, http.StatusBadRequest, t, "That did not work", "The form could not be read ("+err.Error()+"). Go back and try once more.", page{Retry: t.login(rd)})
				return
			}
			rd = back(r.PostForm.Get("rd"))
			if !s.formOK(r) {
				s.render(w, http.StatusBadRequest, t, "Cookies are needed", "This site remembers that you signed in with a cookie, and your browser did not send back the one it was given. Allow cookies for this site (or leave a private mode that blocks them), then try again.", page{Retry: t.login(rd)})
				return
			}
		}
		switch {
		case v.Path == "/share" || v.Path == "/share/":
			s.serveShare(w, r, t, rd)
		case v.Path == "/tcp/authorize" && (r.Method == http.MethodGet || r.Method == http.MethodPost):
			s.tcpAuthorize(w, r, t)
		case !t.on:
			// The policy was removed (or never applied here): nothing to sign in to.
			http.Redirect(w, r, rd, http.StatusSeeOther)
		case v.Path == "/login" && r.Method == http.MethodGet:
			s.login(w, r, t, rd)
		case v.Path == "/password" && r.Method == http.MethodPost:
			s.password(w, r, t, rd)
		case v.Path == "/email" && r.Method == http.MethodPost:
			s.email(w, r, t, rd)
		case v.Path == "/code" && r.Method == http.MethodPost:
			s.code(w, r, t, rd)
		case (v.Path == "/kild" || v.Path == "/sso") && r.Method == http.MethodGet:
			s.toHandoff(w, r, t, rd, strings.TrimPrefix(v.Path, "/"))
		case v.Path == "/callback" && r.Method == http.MethodGet:
			s.callback(w, r, t, rd)
		case v.Path == "/logout" && r.Method == http.MethodPost:
			http.SetCookie(w, t.cookie(gate.AccessCookie, "", -1))
			s.render(w, http.StatusOK, t, "You are signed out", "You signed out of "+t.name+" in this browser.", page{Link: t.login("/"), LinkText: "Sign in again"})
		default:
			s.render(w, http.StatusNotFound, t, "Nothing here", "This is not one of Kild's sign-in pages.", page{Link: v.CookiePath + "/", LinkText: "Go to the front page"})
		}
	}
}

func (t *target) login(rd string) string {
	return t.v.Reserved + "/access/login?rd=" + url.QueryEscape(rd)
}

func (t *target) cookie(name, value string, maxAge int) *http.Cookie {
	c := &http.Cookie{Name: name, Value: value, Path: t.v.CookiePath + "/", HttpOnly: true, Secure: t.v.HTTPS, SameSite: http.SameSiteLaxMode, MaxAge: maxAge}
	if maxAge < 0 {
		c.MaxAge = -1
	}
	return c
}

// target reads what a visit needs: the head revision, the policy, the
// service's state, the defaults above it and the project's keys.
func (s *Service) target(ctx context.Context, envOf EnvOf, v challenge.Visit) (*target, error) {
	t := &target{v: v, name: "this site", chain: v.Chain, nowUnix: s.now().Unix(), clientIP: v.ClientIP}
	t.accent = edge.SetPagesAccent.Get(s.cfg, v.Chain)
	env, err := envOf(ctx, v.Resource)
	if err != nil {
		return nil, fmt.Errorf("the service is not known (%v)", err)
	}
	t.env = env
	t.chain = edge.ChainEnv(v.Workspace, v.Project, env)
	rev, err := s.st.GetRevision(ctx, env, 0)
	if err != nil {
		return nil, err
	}
	t.res = rev.Document.Resources[v.Resource]
	if t.res != nil {
		t.name = t.res.Name
	}
	keys, err := s.keys(ctx, []string{v.Project})
	if err != nil || len(keys[v.Project]) == 0 {
		return nil, fmt.Errorf("the signing keys could not be read (%v)", err)
	}
	t.keys = keys[v.Project]
	if t.project, _, err = getJSON[projectRecord](ctx, s.st, KindProject, v.Project); err != nil {
		return nil, err
	}
	if t.state, _, err = getJSON[stateRecord](ctx, s.st, KindState, v.Resource); err != nil {
		return nil, err
	}
	d, _, err := s.defaultFor(ctx, v.Project, env, t.project)
	if err != nil {
		return nil, err
	}
	t.policy, t.on = Effective(t.res, d)
	t.on = t.on && Flag.On(s.cfg, t.chain)
	leeway := int(SetClockLeeway.Get(s.cfg, config.Instance) / time.Second)
	t.cfg = s.compile(t.policy, t.state, v.Resource, t.chain, leeway)
	if t.policy.Methods.Kild != nil || t.policy.Methods.SSO != nil {
		t.cfg.NotBefore = max(t.cfg.NotBefore, t.project.MembersAt)
	}
	t.maxAge = t.cfg.MaxAge
	return t, nil
}

// issue sets the session cookie and returns to rd.
func (s *Service) issue(w http.ResponseWriter, r *http.Request, t *target, rd string, sess gate.Session) {
	sess.Scope, sess.Policy, sess.Issued = t.cfg.Scope, t.cfg.Policy, s.now().Unix()
	exp := time.Unix(sess.Issued+int64(t.maxAge), 0)
	http.SetCookie(w, t.cookie(gate.AccessCookie, gate.Sign(t.keys[0], sess.String(), exp), t.maxAge))
	http.SetCookie(w, t.cookie(FormCookie, "", -1))
	if sess.Method != "share" {
		e := audit.Entry{Action: "access.signin", TargetKind: "service", TargetID: t.v.Resource, TargetName: t.name, ProjectID: t.v.Project, WorkspaceID: t.v.Workspace,
			Meta: map[string]string{"method": sess.Method, "subject": sess.Subject, "email": sess.Email, "address": t.clientIP}}
		if sess.Method == MethodKild || sess.Method == MethodSSO {
			e.ActorID = sess.Subject
		}
		if err := audit.RecordWith(r.Context(), s.cfg, s.st, e); err != nil {
			s.log.Warn("access: audit sign-in", "err", err)
		}
	}
	http.Redirect(w, r, rd, http.StatusSeeOther)
}

// formOK checks the form cookie against the form's field.
func (s *Service) formOK(r *http.Request) bool {
	ck, err := r.Cookie(FormCookie)
	return err == nil && ck.Value != "" && subtle.ConstantTimeCompare([]byte(ck.Value), []byte(r.PostForm.Get("form"))) == 1
}

func (s *Service) newForm(w http.ResponseWriter, t *target) string {
	n := randomHex(16)
	http.SetCookie(w, t.cookie(FormCookie, n, 3600))
	return n
}

// login shows the card, after a silent renewal where one can be had: a
// Kild or single sign-on session that only needs the central session
// checked again (a membership change), or an emailed-code session whose
// address is still allowed.
func (s *Service) login(w http.ResponseWriter, r *http.Request, t *target, rd string) {
	now := s.now()
	if ck, err := r.Cookie(gate.AccessCookie); err == nil {
		if payload, _, ok := gate.Verify(t.keys, ck.Value, now); ok {
			if old, ok := gate.ParseSession(payload); ok && old.Scope == t.cfg.Scope && old.Policy == t.cfg.Policy && old.Issued >= t.state.SignedOutAt {
				switch {
				case (old.Method == MethodKild && t.policy.Methods.Kild != nil || old.Method == MethodSSO && t.policy.Methods.SSO != nil) && s.PublicURL() != "":
					s.toHandoff(w, r, t, rd, old.Method)
					return
				case old.Method == MethodEmail && t.policy.Methods.Email != nil && Allowed(t.policy.Methods.Email.Allow, old.Email):
					s.issue(w, r, t, rd, gate.Session{Subject: old.Subject, Email: old.Email, Method: MethodEmail})
					return
				}
			}
		}
	}
	// A linked Cap guards the password form: a visitor holding no clearance
	// is challenged first, then comes back here.
	if t.policy.Methods.Password && s.Challenged != nil && s.Challenged(r.Context(), t.v.Workspace, t.v.Project) {
		cfg := &gate.Config{Keys: t.keys, Resource: t.v.Resource}
		g := router.GateRequest{Header: r.Header, IP: t.clientIP}
		if !gate.Cleared(cfg, router.Rule{}, g, now) {
			http.Redirect(w, r, t.v.Reserved+"/challenge?rd="+url.QueryEscape(t.login(rd)), http.StatusFound)
			return
		}
	}
	s.card(w, http.StatusOK, t, rd, "", "")
}

// card renders the sign-in card with the policy's ways in.
func (s *Service) card(w http.ResponseWriter, status int, t *target, rd, notice, email string) {
	form := s.newForm(w, t)
	m := t.policy.Methods
	var b strings.Builder
	hidden := `<input type="hidden" name="rd" value="` + html.EscapeString(rd) + `"><input type="hidden" name="form" value="` + form + `">`
	action := func(p string) string { return html.EscapeString(t.v.Reserved + "/access/" + p) }
	b.WriteString(`<div class="acc">`)
	if notice != "" {
		b.WriteString(`<p class="note" role="status">` + html.EscapeString(notice) + `</p>`)
	}
	if m.Kild != nil {
		b.WriteString(`<a class="btn" href="` + action("kild") + `?rd=` + url.QueryEscape(rd) + `">Continue with Kild</a>`)
	}
	if m.SSO != nil {
		b.WriteString(`<a class="btn" href="` + action("sso") + `?rd=` + url.QueryEscape(rd) + `">Continue with single sign-on</a>`)
	}
	if m.Email != nil {
		if email != "" {
			b.WriteString(`<form method="post" action="` + action("code") + `">` + hidden +
				`<input type="hidden" name="email" value="` + html.EscapeString(email) + `">` +
				`<label>Code sent to ` + html.EscapeString(email) + `<input name="code" inputmode="numeric" autocomplete="one-time-code" pattern="[0-9]{6}" maxlength="6" required autofocus></label>` +
				`<button>Sign in</button></form>`)
		} else {
			b.WriteString(`<form method="post" action="` + action("email") + `">` + hidden +
				`<label>Email<input name="email" type="email" autocomplete="email" required></label><button>Email me a code</button></form>`)
		}
	}
	if m.Password {
		b.WriteString(`<form method="post" action="` + action("password") + `">` + hidden +
			`<label>Password<input name="password" type="password" autocomplete="current-password" required></label><button>Continue</button></form>`)
	}
	if len(m.List()) == 0 || len(m.List()) == 1 && m.Tailscale != nil {
		b.WriteString(`<p class="note">This service lets in ` + html.EscapeString(strings.Join(outsideWays(m), " and ")) + ` only; there is nothing to sign in with here.</p>`)
	}
	b.WriteString(`</div>`)
	s.render(w, status, t, "Sign in to "+t.name, "This service is private. Sign in to continue.", page{Body: b.String()})
}

func outsideWays(m Methods) []string {
	var out []string
	if m.Tailscale != nil {
		out = append(out, "people on its tailnet")
	}
	if len(m.Addresses) > 0 {
		out = append(out, "some networks")
	}
	if m.Tokens {
		out = append(out, "programs with a machine token")
	}
	if len(out) == 0 {
		out = []string{"no one"}
	}
	return out
}

// limit counts a wrong attempt from an address on a service (GCRA, the
// gate's limiter): false when it is over access.password.attempts per window.
func (s *Service) limit(t *target, what string, take bool) bool {
	n := SetPasswordAttempts.Get(s.cfg, t.chain)
	win := SetPasswordWindow.Get(s.cfg, t.chain)
	key := gate.KeyOf("access", what, t.v.Resource, t.clientIP)
	var v gate.Verdict
	if take {
		v = s.attempts.Take(key, win/time.Duration(n), n, s.now(), 0)
	} else {
		v = s.attempts.Peek(key, win/time.Duration(n), n, s.now())
	}
	if !v.Allowed {
		s.mu.Lock()
		k := t.v.Resource + "|" + t.clientIP
		first := s.now().Sub(s.limited[k]) > win
		if len(s.limited) > 10_000 { // shortcut: forget all at once rather than track age; a burst may be audited twice
			clear(s.limited)
		}
		if first {
			s.limited[k] = s.now()
		}
		s.mu.Unlock()
		if first { // a burst of failures is audited once per window
			_ = audit.RecordWith(context.Background(), s.cfg, s.st, audit.Entry{Action: "access.signin.limited", TargetKind: "service", TargetID: t.v.Resource,
				TargetName: t.name, ProjectID: t.v.Project, WorkspaceID: t.v.Workspace, Meta: map[string]string{"what": what, "address": t.clientIP}})
		}
	}
	return v.Allowed
}

func equalSecret(a, b string) bool {
	ha, hb := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

func (s *Service) password(w http.ResponseWriter, r *http.Request, t *target, rd string) {
	if !t.policy.Methods.Password || t.state.Password == "" {
		s.card(w, http.StatusBadRequest, t, rd, "This service does not take a password (its owner has not set one).", "")
		return
	}
	if !s.limit(t, "password", false) {
		s.card(w, http.StatusTooManyRequests, t, rd, "Too many wrong passwords from your network. Wait a few minutes, then try again.", "")
		return
	}
	want, err := s.st.Sealer().Open(r.Context(), s.st, passwordAD(t.v.Resource), t.state.Password)
	if err != nil {
		s.render(w, http.StatusServiceUnavailable, t, "Sign-in is unavailable", "Kild could not open this service's password. Try again; if it lasts, the service's owner should set the password again in its Access settings.", page{Retry: t.login(rd)})
		return
	}
	if !equalSecret(r.PostForm.Get("password"), string(want)) {
		s.limit(t, "password", true)
		s.card(w, http.StatusUnauthorized, t, rd, "That password is not right. Check it and try again.", "")
		return
	}
	s.issue(w, r, t, rd, gate.Session{Subject: "password", Method: MethodPassword})
}

// codeRecord is an emailed code on its way.
type codeRecord struct {
	Hash     string `json:"hash,omitempty"` // of the code; "" once void
	Expires  int64  `json:"expires"`
	SentAt   int64  `json:"sentAt"`
	Attempts int    `json:"attempts"`
	Window   int64  `json:"window"` // attempts count until then (a resend keeps them)
}

func codeID(rid, email string) string {
	h := sha256.Sum256([]byte(rid + "|" + strings.ToLower(email)))
	return hex.EncodeToString(h[:16])
}

func digest(code string) string {
	h := sha256.Sum256([]byte(code))
	return hex.EncodeToString(h[:])
}

func sixDigits() string {
	n, _ := rand.Int(rand.Reader, big.NewInt(1_000_000))
	return fmt.Sprintf("%06d", n.Int64())
}

// email sends a code when the address may sign in, and answers the same
// way whether it may or not (OWASP: no account enumeration); the mail goes
// out after the answer, so the time taken does not tell either.
func (s *Service) email(w http.ResponseWriter, r *http.Request, t *target, rd string) {
	addr := strings.ToLower(strings.TrimSpace(r.PostForm.Get("email")))
	if t.policy.Methods.Email == nil || addr == "" || len(addr) > 254 || !strings.Contains(addr, "@") {
		s.card(w, http.StatusBadRequest, t, rd, "Type the email address you sign in with.", "")
		return
	}
	if code, err := s.newCode(r.Context(), t, addr, Allowed(t.policy.Methods.Email.Allow, addr)); err != nil {
		s.log.Warn("access: emailed code", "service", t.v.Resource, "err", err)
	} else if code != "" {
		s.sendCode(t, addr, code)
	}
	s.card(w, http.StatusOK, t, rd, "If "+addr+" may sign in here, a 6-digit code is on its way. It works for "+SetCodeLifetime.Get(s.cfg, t.chain).String()+".", addr)
}

// newCode stores a fresh code ("" when the last one is too recent or the
// address may not sign in: the answer is the same, nothing is sent). Both
// kinds of address take the same read, so the time taken tells little.
func (s *Service) newCode(ctx context.Context, t *target, addr string, allowed bool) (string, error) {
	now := s.now()
	code := sixDigits()
	sent := false
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		id := codeID(t.v.Resource, addr)
		c, _, err := getJSON[codeRecord](ctx, tx, KindCode, id)
		if err != nil {
			return err
		}
		if !allowed || c.SentAt > 0 && now.Sub(time.Unix(c.SentAt, 0)) < SetCodeResend.Get(s.cfg, t.chain) {
			return nil
		}
		life := SetCodeLifetime.Get(s.cfg, t.chain)
		if now.Unix() >= c.Window { // a new window of attempts
			c.Attempts, c.Window = 0, now.Add(life).Unix()
		}
		if c.Attempts >= SetCodeAttempts.Get(s.cfg, t.chain) {
			return nil // void until the window ends
		}
		c.Hash, c.Expires, c.SentAt = digest(code), now.Add(life).Unix(), now.Unix()
		sent = true
		return putJSON(ctx, tx, KindCode, id, t.v.Project, c)
	})
	if !sent {
		code = ""
	}
	return code, err
}

func (s *Service) sendCode(t *target, addr, code string) {
	if s.mail == nil || !s.mail.EmailConfigured() {
		s.log.Warn("access: an emailed code could not be sent: SMTP is not set up (notify.smtp.host, notify.smtp.from)", "service", t.v.Resource)
		return
	}
	n := notify.Notification{Event: "access.code", Severity: notify.Info, Title: code + " is your code for " + t.name,
		Body: "Type " + code + " on the sign-in page of " + t.name + " (" + t.v.Host + "). It works for " + SetCodeLifetime.Get(s.cfg, t.chain).String() +
			" and only once. If you did not ask for it, ignore this email."}
	s.sendWait.Add(1)
	go func() {
		defer s.sendWait.Done()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := s.mail.SendEmail(ctx, addr, n); err != nil {
			s.log.Warn("access: send code", "service", t.v.Resource, "err", err)
		}
	}()
}

// WaitSends waits for codes being mailed (tests, shutdown).
func (s *Service) WaitSends() { s.sendWait.Wait() }

func (s *Service) code(w http.ResponseWriter, r *http.Request, t *target, rd string) {
	addr := strings.ToLower(strings.TrimSpace(r.PostForm.Get("email")))
	given := strings.TrimSpace(r.PostForm.Get("code"))
	if t.policy.Methods.Email == nil || addr == "" {
		s.card(w, http.StatusBadRequest, t, rd, "Ask for a code first.", "")
		return
	}
	now := s.now()
	ok := false
	err := s.st.Tx(r.Context(), func(tx store.Tx) error {
		id := codeID(t.v.Resource, addr)
		c, rec, err := getJSON[codeRecord](ctx(r), tx, KindCode, id)
		if err != nil || rec == nil {
			return err
		}
		if c.Hash == "" || now.Unix() >= c.Expires || c.Attempts >= SetCodeAttempts.Get(s.cfg, t.chain) {
			return nil
		}
		if subtle.ConstantTimeCompare([]byte(digest(given)), []byte(c.Hash)) == 1 && Allowed(t.policy.Methods.Email.Allow, addr) {
			ok = true
			c.Hash = "" // single use
		} else {
			c.Attempts++
			if c.Attempts >= SetCodeAttempts.Get(s.cfg, t.chain) {
				c.Hash = ""
			}
		}
		return putJSON(ctx(r), tx, KindCode, id, t.v.Project, c)
	})
	if err != nil {
		s.render(w, http.StatusServiceUnavailable, t, "Sign-in is unavailable", "Kild could not check the code ("+err.Error()+"). Try again in a moment.", page{Retry: t.login(rd)})
		return
	}
	if !ok {
		s.card(w, http.StatusUnauthorized, t, rd, "That code is not right, or it expired or was used too many times. Check it, or ask for a new one.", addr)
		return
	}
	s.issue(w, r, t, rd, gate.Session{Subject: addr, Email: addr, Method: MethodEmail})
}

func ctx(r *http.Request) context.Context { return r.Context() }

// toHandoff sends the visitor to Kild's own host, which checks its central
// session and hands the sign-in back with a one-time code.
func (s *Service) toHandoff(w http.ResponseWriter, r *http.Request, t *target, rd, method string) {
	base := strings.TrimRight(s.PublicURL(), "/")
	if base == "" {
		s.render(w, http.StatusServiceUnavailable, t, "Sign-in is unavailable", "Signing in with a Kild account needs Kild's own address, and server.public_url is not set. The site's owner can set it in Settings › Server (or kild config set server.public_url https://kild.example.com).", page{})
		return
	}
	if method == MethodKild && t.policy.Methods.Kild == nil || method == MethodSSO && t.policy.Methods.SSO == nil {
		s.card(w, http.StatusBadRequest, t, rd, "This service does not take that way in.", "")
		return
	}
	proto := "http"
	if t.v.HTTPS {
		proto = "https"
	}
	q := url.Values{"resource": {t.v.Resource}, "host": {t.v.Host}, "proto": {proto}, "rd": {rd}, "method": {method}}
	if t.v.CookiePath != "" {
		q.Set("base", t.v.CookiePath)
	}
	http.Redirect(w, r, base+HandoffPath+"?"+q.Encode(), http.StatusFound)
}

// HandoffPath is where Kild's own host hands sign-ins over (the API mounts it).
const HandoffPath = "/v1/access/handoff"

// handoffRecord is a sign-in on its way to a service host.
type handoffRecord struct {
	Resource string `json:"resource"`
	Host     string `json:"host"`
	Subject  string `json:"subject"`
	Email    string `json:"email"`
	Method   string `json:"method"`
	Expires  int64  `json:"expires"`
}

// Person is who is signed in to Kild, as the API found them.
type Person struct {
	UserID, Email string
	Member        bool   // may read the service's environment
	SSOProvider   string // the provider the session came through ("": not SSO)
}

// HandoffError says why a person may not sign in, and what to do.
type HandoffError struct{ Title, Detail string }

func (e *HandoffError) Error() string { return e.Title + ": " + e.Detail }

// Handoff checks that a person may open the service with method, and
// returns a one-time code for host (single use, access.handoff.lifetime).
// base is a TCP address's path on Kild's own host ("" elsewhere).
func (s *Service) Handoff(ctx context.Context, envID, rid, host, base, method string, who Person) (string, error) {
	env, err := s.st.GetEnvironment(ctx, envID)
	if err != nil {
		return "", err
	}
	rev, err := s.st.GetRevision(ctx, envID, 0)
	if err != nil {
		return "", err
	}
	res := rev.Document.Resources[rid]
	if res == nil {
		return "", &HandoffError{"No such service", "The service was deleted."}
	}
	d, _, err := s.DefaultFor(ctx, env.ProjectID, envID)
	if err != nil {
		return "", err
	}
	p, on := Effective(res, d)
	if !on {
		return "", &HandoffError{"Nothing to sign in to", res.Name + " is public now."}
	}
	host = strings.ToLower(host)
	if (base != "" || !slices.Contains(hostsOf(res), host)) && (s.TCPHost == nil || !s.TCPHost(ctx, envID, rid, host, base)) {
		return "", &HandoffError{"Unknown address", host + " is not one of " + res.Name + "'s domains, so Kild will not send a sign-in there."}
	}
	switch {
	case method == MethodKild && p.Methods.Kild != nil:
		if !who.Member {
			return "", &HandoffError{"Not a member", "You are signed in to Kild as " + who.Email + ", who is not a member of this project. Ask a project owner to add you, or sign in with another account."}
		}
		if len(p.Methods.Kild.Allow) > 0 && !Allowed(p.Methods.Kild.Allow, who.Email) {
			return "", &HandoffError{"Not on the list", who.Email + " is not among the accounts this service lets in. Ask its owner to add you in its Access settings."}
		}
	case method == MethodSSO && p.Methods.SSO != nil:
		if who.SSOProvider == "" || p.Methods.SSO.Provider != "" && who.SSOProvider != p.Methods.SSO.Provider {
			return "", &HandoffError{"Single sign-on needed", "This service lets in people signed in through single sign-on. Sign out of Kild, then sign in with your identity provider."}
		}
		if len(p.Methods.SSO.Allow) > 0 && !Allowed(p.Methods.SSO.Allow, who.Email) {
			return "", &HandoffError{"Not on the list", who.Email + " is not among the accounts this service lets in. Ask its owner to add you in its Access settings."}
		}
	default:
		return "", &HandoffError{"Not a way in", "This service does not take that way of signing in."}
	}
	code := randomHex(24)
	rec := handoffRecord{Resource: rid, Host: host + base, Subject: who.UserID, Email: who.Email, Method: method,
		Expires: s.now().Add(SetHandoffLifetime.Get(s.cfg, config.Instance)).Unix()}
	if err := putJSON(ctx, s.st, KindHandoff, digest(code), env.ProjectID, rec); err != nil {
		return "", err
	}
	return code, nil
}

// hostsOf lists a service's web hosts (its domains, lower case).
func hostsOf(r *domain.Resource) []string {
	var s struct {
		Config struct {
			Domains []struct {
				Host string `json:"host"`
				Kind string `json:"kind"`
			} `json:"domains"`
		} `json:"config"`
	}
	_ = json.Unmarshal(r.Spec, &s)
	var out []string
	for _, d := range s.Config.Domains {
		if d.Host != "" && d.Kind != "tcp" && d.Kind != "udp" {
			out = append(out, strings.ToLower(strings.TrimSuffix(d.Host, ".")))
		}
	}
	return out
}

// callback takes the handoff's code: once, before it expires, on the host
// it was made for, for the service it was made for.
func (s *Service) callback(w http.ResponseWriter, r *http.Request, t *target, rd string) {
	code := r.URL.Query().Get("code")
	var h *handoffRecord
	err := s.st.Tx(r.Context(), func(tx store.Tx) error {
		id := digest(code)
		rec, got, err := getJSON[handoffRecord](r.Context(), tx, KindHandoff, id)
		if err != nil || got == nil {
			return err
		}
		h = rec
		return tx.DeleteRecord(r.Context(), KindHandoff, id) // single use, whatever happens next
	})
	host := strings.ToLower(t.v.Host) + t.v.CookiePath
	switch {
	case err != nil:
		s.render(w, http.StatusServiceUnavailable, t, "Sign-in is unavailable", "Kild could not finish signing you in ("+err.Error()+"). Try again.", page{Retry: t.login(rd)})
		return
	case code == "" || h == nil || h.Expires <= s.now().Unix() || h.Resource != t.v.Resource || h.Host != host:
		s.render(w, http.StatusForbidden, t, "This sign-in link has been used", "Sign-in links work once, for a few seconds, on the site they were made for. Start again.", page{Retry: t.login(rd)})
		return
	}
	s.issue(w, r, t, rd, gate.Session{Subject: h.Subject, Email: h.Email, Method: h.Method})
}

// ---- share links ----

func (s *Service) serveShare(w http.ResponseWriter, r *http.Request, t *target, rd string) {
	if s.shares == nil {
		http.NotFound(w, r)
		return
	}
	l, err := s.shares.ByHost(r.Context(), t.env, t.v.Host)
	if err != nil {
		s.render(w, http.StatusGone, t, "This link no longer works", "It was revoked, or it expired. Ask the person who sent it for a new one.", page{})
		return
	}
	t.link = l
	now := s.now()
	switch {
	case !now.Before(l.ExpiresAt):
		s.render(w, http.StatusGone, t, "This link has expired", "Ask the person who sent it for a new one.", page{})
		return
	case l.MaxUses > 0 && l.Uses >= l.MaxUses:
		s.render(w, http.StatusGone, t, "This link has been used up", "It let in the visitors it was made for. Ask the person who sent it for a new one.", page{})
		return
	}
	if l.HasPassword {
		if r.Method != http.MethodPost {
			s.sharePassword(w, http.StatusOK, t, rd, "")
			return
		}
		if !s.limit(t, "share", false) {
			s.sharePassword(w, http.StatusTooManyRequests, t, rd, "Too many wrong passwords from your network. Wait a few minutes, then try again.")
			return
		}
		want, err := s.shares.Password(r.Context(), l)
		if err != nil {
			s.render(w, http.StatusServiceUnavailable, t, "This link is unavailable", "Kild could not open its password. Try again in a moment.", page{})
			return
		}
		if !equalSecret(r.PostForm.Get("password"), want) {
			s.limit(t, "share", true)
			s.sharePassword(w, http.StatusUnauthorized, t, rd, "That password is not right. Check it and try again.")
			return
		}
	}
	l, err = s.shares.Use(r.Context(), l.ID)
	if err != nil {
		var p *share.Problem
		if errors.As(err, &p) {
			s.render(w, p.Status, t, p.Title, p.Detail, page{})
			return
		}
		s.render(w, http.StatusServiceUnavailable, t, "This link is unavailable", "Kild could not count the visit ("+err.Error()+"). Try again.", page{})
		return
	}
	t.cfg.Scope, t.cfg.Policy = "share:"+l.ID, shareDigest(l)
	t.maxAge = max(60, int(l.ExpiresAt.Sub(s.now())/time.Second)+60)
	s.issue(w, r, t, rd, gate.Session{Subject: "share", Method: "share"})
}

func (s *Service) sharePassword(w http.ResponseWriter, status int, t *target, rd, notice string) {
	form := s.newForm(w, t)
	var b strings.Builder
	b.WriteString(`<div class="acc">`)
	if notice != "" {
		b.WriteString(`<p class="note" role="status">` + html.EscapeString(notice) + `</p>`)
	}
	b.WriteString(`<form method="post" action="` + html.EscapeString(t.v.Reserved+"/access/share") + `"><input type="hidden" name="rd" value="` + html.EscapeString(rd) +
		`"><input type="hidden" name="form" value="` + form + `"><label>Password<input name="password" type="password" autocomplete="off" required autofocus></label><button>Open</button></form></div>`)
	s.render(w, status, t, "This link has a password", "Whoever shared "+t.name+" with you also has its password.", page{Body: b.String()})
}

// ---- rendering ----

type page struct {
	Body           string
	Retry          string
	Link, LinkText string
}

// The card: the router pages' look (router.KildPage), with compact forms and
// a springy press, as the challenge page.
const cardCSS = `<style>
.acc{margin-top:clamp(18px,3vw,30px);display:flex;flex-direction:column;gap:12px;max-width:340px;animation:pop .42s cubic-bezier(.34,1.56,.64,1)}
.acc form{display:flex;flex-direction:column;gap:8px;margin:0}
.acc label{display:flex;flex-direction:column;gap:6px;font-size:.85em;color:#a1a1aa}
.acc input{font:inherit;font-size:1rem;color:#f4f4f5;background:#111112;border:1px solid #3f3f46;border-radius:10px;padding:.6em .75em;outline:none;transition:border-color .15s,box-shadow .15s}
.acc input:focus{border-color:{{accent}};box-shadow:0 0 0 3px color-mix(in srgb,{{accent}} 30%,transparent)}
.acc button,.acc .btn{font:inherit;text-align:center;color:#111112;background:{{accent}};border:0;border-radius:999px;padding:.6em 1.1em;text-decoration:none;cursor:pointer;transition:transform .25s cubic-bezier(.34,1.56,.64,1)}
.acc .btn{background:#f4f4f5}
.acc button:active,.acc .btn:active{transform:scale(.96)}
.acc .note{margin:0;color:#d4d4d8;font-size:.9em;min-height:1.4em}
.acc a.plain{color:{{accent}};background:none;padding:0}
</style>`

func (s *Service) render(w http.ResponseWriter, status int, t *target, title, text string, p page) {
	accent := t.accent
	if accent == "" {
		accent = router.DefaultAccent
	}
	body := strings.ReplaceAll(cardCSS, "{{accent}}", accent) + p.Body
	if p.Retry != "" {
		body += `<div class="acc"><a class="btn" href="` + html.EscapeString(p.Retry) + `">Try again</a></div>`
	}
	if p.Link != "" {
		body += `<div class="acc"><a class="btn" href="` + html.EscapeString(p.Link) + `">` + html.EscapeString(p.LinkText) + `</a></div>`
	}
	name := t.name
	if name == "" {
		name = "Kild"
	}
	out := router.KildPage("access", title, text, body, "Protected by Kild", name, accent)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, out)
}

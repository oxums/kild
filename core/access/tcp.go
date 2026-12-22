package access

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"html"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/challenge"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/router/gate"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Signing kild-tcp in to a protected service's TCP addresses (D327), with
// the OAuth device grant (RFC 8628) on the address itself:
//
//	POST tcp/device     a code to show and a secret to wait with
//	POST tcp/token      asks whether someone allowed it yet
//	GET  tcp/authorize  the page that shows the code, the device and where it
//	                    asks from, to someone signed in the ordinary way
//	POST tcp/authorize  Allow or Deny
//
// The program gets a session like the browser's, of its own scope: it opens
// TCP addresses only, and a browser's cookie does not open them. It lasts as
// long as the browser's sign-in it came from. Requests wait in memory: they
// are made by strangers, so they must not write to the database, and a
// restart costs one more try.

var (
	SetDeviceLifetime = config.NewDuration("access.device.lifetime", 10*time.Minute,
		config.Desc("kild-tcp sign-in window", "How long a sign-in kild-tcp started waits for someone to allow it in a browser. Keep it short: it is the time a stranger has to talk someone into allowing theirs."),
		config.UnitOf("ms"), config.Range(60_000, 3_600_000), scopes, config.GroupOf("Access"))
	SetDevicePoll = config.NewDuration("access.device.poll_interval", 2*time.Second,
		config.Desc("kild-tcp sign-in poll", "How often a waiting kild-tcp asks whether it was allowed."),
		config.UnitOf("ms"), config.Range(1000, 60_000), config.In(config.ScopeInstance), config.IsAdvanced(), config.GroupOf("Access"))
	SetDeviceMax = config.NewInt("access.device.max_pending", 1000,
		config.Desc("Waiting kild-tcp sign-ins", "How many sign-ins may wait at once on the whole instance (they are kept in memory); more are refused until some finish."),
		config.Range(10, 100_000), config.In(config.ScopeInstance), config.IsAdvanced(), config.GroupOf("Access"))
	SetDevicePerAddress = config.NewInt("access.device.max_per_address", 10,
		config.Desc("Waiting kild-tcp sign-ins per network address", "One more from the same network address replaces its oldest, so a stranger can't fill access.device.max_pending."),
		config.Range(1, 1000), config.In(config.ScopeInstance), config.IsAdvanced(), config.GroupOf("Access"))
)

const deviceGrant = "urn:ietf:params:oauth:grant-type:device_code"

// TCPScope is a service's sessions for its TCP addresses.
func TCPScope(rid string) string { return "tcp:" + rid }

// TCPCheck is the access check of a service's TCP addresses: its policy for
// the whole service (a TCP port has no paths or domains to leave out). nil:
// public. false: the policy could not be read. Membership is left to the
// caller, which asks for each connection, so a change of members elsewhere in
// the project does not sign programs out.
func (s *Service) TCPCheck(ctx context.Context, m deploy.RouteMeta, res *domain.Resource) (json.RawMessage, bool) {
	raw := s.RouteCheck(ctx, &ingressv1.HttpRoute{Id: "tcp:", ResourceId: m.ResourceID}, m, res)
	if raw == nil {
		return nil, true
	}
	var c gate.AccessConfig
	if json.Unmarshal(raw, &c) != nil || c.Policy == "unread" {
		return nil, false
	}
	c.Scope, c.Hosts, c.Paths, c.Bypass, c.Identity, c.NotBefore = TCPScope(m.ResourceID), nil, nil, nil, nil, 0
	if st := s.project(ctx, m.ProjectID).states[m.ResourceID]; st != nil {
		c.NotBefore = st.SignedOutAt
	}
	raw, _ = json.Marshal(c)
	return raw, true
}

// device is a sign-in waiting to be allowed.
type device struct {
	resource, userCode string
	name, os, ip       string
	net                string // ip, or the /64 of an IPv6 one: a host usually has a whole one
	expires            time.Time
	made, polled       time.Time
	every              time.Duration
	denied             bool
	token              string // the session, once allowed
	until              time.Time
	account            string
}

type devices struct {
	mu   sync.Mutex
	wait map[string]*device // by digest of the device code
}

// RFC 8628 §6.1: letters that spell no words and are hard to confuse.
const userCodeLetters = "BCDFGHJKLMNPQRSTVWXZ"

func newUserCode() string {
	b := make([]byte, 0, 9)
	for i := range 8 {
		if i == 4 {
			b = append(b, '-')
		}
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(userCodeLetters))))
		b = append(b, userCodeLetters[n.Int64()])
	}
	return string(b)
}

// userCode reads a code as typed: any case, with or without the dash.
func userCode(v string) string {
	var b strings.Builder
	for _, c := range strings.ToUpper(v) {
		if strings.ContainsRune(userCodeLetters, c) {
			if b.Len() == 4 {
				b.WriteByte('-')
			}
			b.WriteRune(c)
		}
	}
	return b.String()
}

// label cleans what a program says about itself for the page.
func label(v, or string) string {
	v = strings.TrimSpace(strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, v))
	if r := []rune(v); len(r) > 60 {
		v = string(r[:60])
	}
	if v == "" {
		return or
	}
	return v
}

func (d *devices) add(code string, n *device, now time.Time, limit, perAddress int) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.wait == nil {
		d.wait = map[string]*device{}
	}
	same, oldest := 0, ""
	for id, o := range d.wait {
		if !now.Before(o.expires) {
			delete(d.wait, id)
		} else if o.net == n.net {
			same++
			if oldest == "" || o.made.Before(d.wait[oldest].made) {
				oldest = id
			}
		}
	}
	if same >= perAddress {
		delete(d.wait, oldest)
	}
	if len(d.wait) >= limit {
		return false
	}
	d.wait[digest(code)] = n
	return true
}

// find is the waiting sign-in with a user code. Callers hold mu.
func (d *devices) find(rid, code string, now time.Time) *device {
	for _, o := range d.wait {
		if o.resource == rid && o.userCode == code && now.Before(o.expires) {
			return o
		}
	}
	return nil
}

func answerJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func oauthError(w http.ResponseWriter, status int, code, detail string) {
	answerJSON(w, status, map[string]string{"error": code, "error_description": detail})
}

// browserWays reports whether a person can sign in on a page.
func browserWays(m Methods) bool {
	return m.Kild != nil || m.SSO != nil || m.Email != nil || m.Password
}

// tcpDevice starts a sign-in.
func (s *Service) tcpDevice(w http.ResponseWriter, r *http.Request, t *target) {
	switch {
	case !t.on:
		oauthError(w, http.StatusBadRequest, "not_needed", t.name+" is public: connect without signing in.")
		return
	case !browserWays(t.policy.Methods):
		oauthError(w, http.StatusBadRequest, "unauthorized_client", t.name+" lets in "+strings.Join(outsideWays(t.policy.Methods), " and ")+" only; there is nothing to sign in with in a browser. For a machine token, set KILD_TCP_TOKEN.")
		return
	}
	now, code := s.now(), randomHex(32)
	life := SetDeviceLifetime.Get(s.cfg, t.chain)
	d := &device{resource: t.v.Resource, userCode: newUserCode(), name: label(r.PostForm.Get("name"), "an unnamed device"), os: label(r.PostForm.Get("os"), ""),
		ip: t.clientIP, made: now, polled: now, expires: now.Add(life), every: SetDevicePoll.Get(s.cfg, config.Instance)}
	_, d.net = router.Bucket(router.Action{}, t.clientIP, nil, 64)
	if !s.dev.add(code, d, now, SetDeviceMax.Get(s.cfg, config.Instance), SetDevicePerAddress.Get(s.cfg, config.Instance)) {
		w.Header().Set("Retry-After", "60")
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "Too many sign-ins are waiting on this Kild (access.device.max_pending). Try again in a minute.")
		return
	}
	proto := "http://"
	if t.v.HTTPS {
		proto = "https://"
	}
	page := proto + t.v.Host + t.v.Reserved + "/access/tcp/authorize"
	answerJSON(w, http.StatusOK, map[string]any{"device_code": code, "user_code": d.userCode, "verification_uri": page,
		"verification_uri_complete": page + "?code=" + d.userCode, "expires_in": int(life / time.Second), "interval": max(1, int(d.every/time.Second))})
}

// tcpToken answers a waiting program (RFC 8628 §3.5).
func (s *Service) tcpToken(w http.ResponseWriter, r *http.Request, t *target) {
	if g := r.PostForm.Get("grant_type"); g != deviceGrant {
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "Send grant_type="+deviceGrant+".")
		return
	}
	now, id := s.now(), digest(r.PostForm.Get("device_code"))
	s.dev.mu.Lock()
	defer s.dev.mu.Unlock()
	d := s.dev.wait[id]
	switch {
	case d == nil || d.resource != t.v.Resource || !now.Before(d.expires):
		delete(s.dev.wait, id)
		oauthError(w, http.StatusBadRequest, "expired_token", "This sign-in expired, was used already, or Kild restarted meanwhile. Start again.")
	case d.denied:
		delete(s.dev.wait, id)
		oauthError(w, http.StatusBadRequest, "access_denied", "Someone pressed Deny in the browser.")
	case d.token != "":
		delete(s.dev.wait, id) // single use
		answerJSON(w, http.StatusOK, map[string]any{"access_token": d.token, "token_type": "Bearer", "expires_in": max(0, int(d.until.Sub(now)/time.Second)), "account": d.account})
	case now.Sub(d.polled) < d.every-250*time.Millisecond: // a little early is the network's doing
		d.every += 5 * time.Second
		d.polled = now
		oauthError(w, http.StatusBadRequest, "slow_down", "Ask less often.")
	default:
		d.polled = now
		oauthError(w, http.StatusBadRequest, "authorization_pending", "Nobody has allowed it yet.")
	}
}

const tcpCSS = `<style>.acc .code{font:600 1.7rem/1.2 ui-monospace,monospace;letter-spacing:.08em;margin:0;color:#f4f4f5}
.acc dl{display:grid;grid-template-columns:auto 1fr;gap:4px 14px;margin:0;font-size:.9em}.acc dt{color:#a1a1aa}.acc dd{margin:0;color:#e4e4e7;overflow-wrap:anywhere}
.acc .two{display:flex;flex-direction:row;gap:8px}.acc .two button{flex:1}.acc .deny{background:#3f3f46;color:#f4f4f5}</style>`

// tcpAuthorize shows a waiting sign-in to someone signed in, and takes their
// answer.
func (s *Service) tcpAuthorize(w http.ResponseWriter, r *http.Request, t *target) {
	if !t.on {
		s.render(w, http.StatusOK, t, "Nothing to sign in to", t.name+" is public, so kild-tcp connects without a sign-in. Go back to it.", page{})
		return
	}
	in := r.URL.Query()
	if r.Method == http.MethodPost {
		in = r.PostForm
	}
	code, here := userCode(in.Get("code")), t.v.Reserved+"/access/tcp/authorize"
	now := s.now()
	sess, why := gate.SessionOf(t.keys, &t.cfg, r.Header, now)
	if why != "" {
		http.Redirect(w, r, t.login(here+"?code="+url.QueryEscape(code)), http.StatusSeeOther)
		return
	}
	account := sess.Email
	if account == "" {
		account = "someone with the password"
	}
	s.dev.mu.Lock()
	var d device
	found := s.dev.find(t.v.Resource, code, now)
	if found != nil {
		d = *found
	}
	answered := found != nil && (found.denied || found.token != "")
	allow := in.Get("answer") == "allow"
	if r.Method == http.MethodPost && found != nil && !answered {
		if allow {
			out := sess
			out.Scope = TCPScope(t.v.Resource)
			found.until = time.Unix(sess.Issued+int64(t.maxAge), 0)
			found.token, found.account = gate.Sign(t.keys[0], out.String(), found.until), account
		} else {
			found.denied = true
		}
	}
	s.dev.mu.Unlock()

	e := html.EscapeString
	switch {
	case found == nil:
		var b strings.Builder
		b.WriteString(`<div class="acc">`)
		if code != "" {
			b.WriteString(`<p class="note" role="status">No sign-in waits with the code ` + e(code) + `. It may have expired: start again in kild-tcp.</p>`)
		}
		b.WriteString(`<form method="get" action="` + e(here) + `"><label>Code kild-tcp shows<input name="code" autocomplete="off" autocapitalize="characters" spellcheck="false" maxlength="12" placeholder="BCDF-GHJK" required autofocus></label><button>Continue</button></form></div>`)
		s.render(w, http.StatusOK, t, "Connect kild-tcp", "Type the code kild-tcp shows to let it open "+t.name+".", page{Body: b.String()})
	case answered:
		s.render(w, http.StatusOK, t, "Already answered", "This sign-in was allowed or denied before. Go back to kild-tcp; if it still waits, start again there.", page{})
	case r.Method == http.MethodPost:
		s.auditDevice(r, t, sess, d, allow)
		if !allow {
			s.render(w, http.StatusOK, t, "Denied", "kild-tcp on "+d.name+" was not let in. If you did not start it, someone else tried to use your sign-in: tell the owner of "+t.name+".", page{})
			return
		}
		s.render(w, http.StatusOK, t, "You can close this tab", "kild-tcp on "+d.name+" is signed in to "+t.name+". It continues by itself.", page{})
	default:
		form := s.newForm(w, t)
		device := d.name
		if d.os != "" {
			device += " (" + d.os + ")"
		}
		from := d.ip
		if d.ip == t.clientIP {
			from += ", the same network as this browser"
		} else {
			from += ", another network than this browser's"
		}
		body := tcpCSS + `<div class="acc"><p class="code">` + e(d.userCode) + `</p><dl><dt>Device</dt><dd>` + e(device) + `</dd><dt>From</dt><dd>` + e(from) + `</dd><dt>As</dt><dd>` + e(account) + `</dd></dl>` +
			`<form method="post" action="` + e(here) + `"><input type="hidden" name="form" value="` + form + `"><input type="hidden" name="code" value="` + e(d.userCode) + `">` +
			`<div class="two"><button class="deny" name="answer" value="deny">Deny</button><button name="answer" value="allow">Allow</button></div></form></div>`
		s.render(w, http.StatusOK, t, "Let kild-tcp open "+t.name+"?", "Allow it only if you started it yourself just now and it shows this code. Someone who sent you this link would get in as you.", page{Body: body})
	}
}

func (s *Service) auditDevice(r *http.Request, t *target, sess gate.Session, d device, allow bool) {
	e := audit.Entry{Action: "access.device.deny", TargetKind: "service", TargetID: t.v.Resource, TargetName: t.name, ProjectID: t.v.Project, WorkspaceID: t.v.Workspace,
		Meta: map[string]string{"method": sess.Method, "subject": sess.Subject, "email": sess.Email, "address": t.clientIP, "device": d.name, "deviceAddress": d.ip}}
	if allow {
		e.Action = "access.device.allow"
	}
	if sess.Method == MethodKild || sess.Method == MethodSSO {
		e.ActorID = sess.Subject
	}
	if err := audit.RecordWith(r.Context(), s.cfg, s.st, e); err != nil {
		s.log.Warn("access: audit kild-tcp sign-in", "err", err)
	}
}

// serveTCP answers tcp/device and tcp/token; false: it is neither. They come
// from a program, so they carry no form cookie.
func (s *Service) serveTCP(w http.ResponseWriter, r *http.Request, t *target, v challenge.Visit) bool {
	if v.Path != "/tcp/device" && v.Path != "/tcp/token" {
		return false
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		oauthError(w, http.StatusMethodNotAllowed, "invalid_request", "Send a POST.")
		return true
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "The form could not be read ("+err.Error()+").")
		return true
	}
	if v.Path == "/tcp/device" {
		s.tcpDevice(w, r, t)
	} else {
		s.tcpToken(w, r, t)
	}
	return true
}

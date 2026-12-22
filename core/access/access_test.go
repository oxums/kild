package access

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/challenge"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/previews"
	"github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/router/gate"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/share"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

type mailbox struct {
	mu   sync.Mutex
	smtp bool
	sent map[string][]string // address -> codes
}

func (m *mailbox) EmailConfigured() bool { return m.smtp }
func (m *mailbox) SendEmail(_ context.Context, to string, n notify.Notification) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent[to] = append(m.sent[to], regexp.MustCompile(`^\d{6}`).FindString(n.Title))
	return nil
}
func (m *mailbox) codes(to string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.sent[to]...)
}

type fixture struct {
	t        *testing.T
	ctx      context.Context
	st       store.Store
	cfg      *config.Resolver
	svc      *Service
	mail     *mailbox
	key      gate.Key
	now      time.Time
	ws, pid  string
	env, rid string
	serve    func(w http.ResponseWriter, r *http.Request, v challenge.Visit)
}

const host = "app.example.com"

func newFixture(t *testing.T, p *Policy) *fixture {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	master, _, _, err := secrets.LoadMasterKey(dir, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	keys, err := secrets.New(master)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.NewResolver(config.NewMemStore(), nil)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "k.db"), Config: cfg, Secrets: keys})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ws := &domain.Workspace{Name: "Team"}
	if err := st.CreateWorkspace(ctx, ws, ""); err != nil {
		t.Fatal(err)
	}
	pr := &domain.Project{WorkspaceID: ws.ID, Name: "shop"}
	if err := st.CreateProject(ctx, pr); err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, ctx: ctx, st: st, cfg: cfg, mail: &mailbox{smtp: true, sent: map[string][]string{}}, key: gate.NewKey("k1"),
		now: time.Unix(1_800_000_000, 0), ws: ws.ID, pid: pr.ID, rid: "res_web"}
	f.env = f.newEnv("production", p)
	shares := share.New(st, cfg, slog.New(slog.DiscardHandler))
	shares.Now = func() time.Time { return f.now }
	f.svc = New(st, cfg, slog.New(slog.DiscardHandler), f.mail, func(context.Context, []string) (map[string][]gate.Key, error) {
		return map[string][]gate.Key{f.pid: {f.key}}, nil
	}, shares)
	f.svc.SetNow(func() time.Time { return f.now })
	f.svc.PublicURL = func() string { return "https://kild.example.com" }
	f.serve = f.svc.ServeVisit(func(context.Context, string) (string, error) { return f.env, nil })
	return f
}

// newEnv makes an environment whose head holds the web service with policy
// p (res_web in the first environment, res_<name> in others).
func (f *fixture) newEnv(name string, p *Policy) string {
	f.t.Helper()
	cfg := map[string]any{"domains": []map[string]string{{"host": host}}}
	if p != nil {
		cfg["access"] = p
	}
	spec, _ := json.Marshal(map[string]any{"source": map[string]string{"image": "nginx:1"}, "config": cfg})
	e := &domain.Environment{ProjectID: f.pid, Name: name}
	rid := f.rid
	if f.env != "" {
		rid = "res_" + strings.ReplaceAll(name, "-", "")
	}
	doc := &domain.Document{SchemaVersion: 1, Resources: map[string]*domain.Resource{rid: {Kind: domain.KindService, Name: "Web", Spec: spec}}}
	if err := f.st.CreateEnvironment(f.ctx, e, doc); err != nil {
		f.t.Fatal(err)
	}
	return e.ID
}

// setPolicy replaces the head's policy (nil: removes config.access).
func (f *fixture) setPolicy(p *Policy) {
	f.t.Helper()
	rev, err := f.st.GetRevision(f.ctx, f.env, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	var spec map[string]any
	_ = json.Unmarshal(rev.Document.Resources[f.rid].Spec, &spec)
	c := spec["config"].(map[string]any)
	if p == nil {
		delete(c, "access")
	} else {
		c["access"] = p
	}
	rev.Document.Resources[f.rid].Spec, _ = json.Marshal(spec)
	if _, err := f.st.AppendRevision(f.ctx, f.env, rev.Number, rev.Document, "policy"); err != nil {
		f.t.Fatal(err)
	}
	f.svc.Invalidate()
}

// visit sends one request to the sign-in pages as the router forwards it.
func (f *fixture) visit(method, path string, form url.Values, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	f.t.Helper()
	return f.visitHost(host, "203.0.113.9", method, path, form, cookies...)
}

func (f *fixture) visitHost(h, ip, method, target string, form url.Values, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	f.t.Helper()
	var r *http.Request
	if form != nil {
		r = httptest.NewRequest(method, "https://"+h+"/.kild/access"+target, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		r = httptest.NewRequest(method, "https://"+h+"/.kild/access"+target, nil)
	}
	for _, c := range cookies {
		r.AddCookie(c)
	}
	p, _, _ := strings.Cut(target, "?")
	w := httptest.NewRecorder()
	f.serve(w, r, challenge.Visit{Project: f.pid, Resource: f.rid, ClientIP: ip, Reserved: "/.kild", Workspace: f.ws, Host: h, Path: p, HTTPS: true})
	return w
}

// form loads the sign-in card and returns its form nonce cookie and value.
func (f *fixture) form() (*http.Cookie, url.Values) {
	f.t.Helper()
	w := f.visit("GET", "/login?rd=%2F", nil)
	for _, c := range w.Result().Cookies() {
		if c.Name == FormCookie {
			return c, url.Values{"form": {c.Value}}
		}
	}
	f.t.Fatalf("no form cookie: %d %s", w.Code, w.Body.String())
	return nil, nil
}

func cookie(w *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == name && c.MaxAge >= 0 {
			return c
		}
	}
	return nil
}

func (f *fixture) routeCheck(envID string) *gate.AccessConfig {
	f.t.Helper()
	rev, err := f.st.GetRevision(f.ctx, envID, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	var rid string
	for id := range rev.Document.Resources {
		rid = id
	}
	raw := f.svc.RouteCheck(f.ctx, &ingressv1.HttpRoute{Id: rid, ResourceId: rid}, deploy.RouteMeta{ProjectID: f.pid, EnvironmentID: envID, ResourceID: rid}, rev.Document.Resources[rid])
	if raw == nil {
		return nil
	}
	var c gate.AccessConfig
	if err := json.Unmarshal(raw, &c); err != nil {
		f.t.Fatal(err)
	}
	return &c
}

func (f *fixture) setPassword(pw string) {
	f.t.Helper()
	if err := f.svc.SetPassword(f.ctx, f.st, f.pid, f.rid, pw); err != nil {
		f.t.Fatal(err)
	}
}

func pwPolicy() *Policy { return &Policy{Protected: true, Methods: Methods{Password: true}} }

func emailPolicy(allow ...string) *Policy {
	return &Policy{Protected: true, Methods: Methods{Email: &AllowMethod{Allow: allow}}}
}

// Edge case 1: rd pointing off the host becomes /.
func TestLoginRedirectSafe(t *testing.T) {
	f := newFixture(t, pwPolicy())
	f.setPassword("correct horse")
	for rd, want := range map[string]string{
		"https://evil.example/":  "/",
		"//evil.example/x":       "/",
		"/\\evil.example":        "/",
		"http:/evil.example":     "/",
		"javascript:alert(1)":    "/",
		"/.kild/challenge/x":     "/",
		"":                       "/",
		"/dash?tab=2":            "/dash?tab=2",
		"/a%2F%2Fevil.example/b": "/a%2F%2Fevil.example/b",
	} {
		ck, form := f.form()
		form.Set("password", "correct horse")
		form.Set("rd", rd)
		w := f.visit("POST", "/password", form, ck)
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != want {
			t.Errorf("rd %q: %d to %q, want %q", rd, w.Code, w.Header().Get("Location"), want)
		}
	}
}

// Edge case 2 (core half): with the policy removed the route is public and
// the sign-in page just sends people on.
func TestPolicyRemoved(t *testing.T) {
	f := newFixture(t, pwPolicy())
	f.setPassword("correct horse")
	before := f.routeCheck(f.env)
	if before == nil {
		t.Fatal("a protected service has an access check")
	}
	f.setPolicy(nil)
	if c := f.routeCheck(f.env); c != nil {
		t.Fatalf("removed policy: no check, got %+v", c)
	}
	if w := f.visit("GET", "/login?rd=%2Fx", nil); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/x" {
		t.Fatalf("login on a public service passes on: %d %q", w.Code, w.Header().Get("Location"))
	}
	// Put back and changed: the digest differs, so old sessions mean nothing.
	f.setPolicy(&Policy{Protected: true, Methods: Methods{Password: true}, Bypass: []string{"/healthz"}})
	if c := f.routeCheck(f.env); c == nil || c.Policy == before.Policy {
		t.Fatalf("a changed policy has a new digest: %+v vs %+v", c, before)
	}
	// A new password changes the digest too.
	c1 := f.routeCheck(f.env)
	f.now = f.now.Add(time.Second)
	f.setPassword("another horse")
	if c2 := f.routeCheck(f.env); c2.Policy == c1.Policy {
		t.Fatal("a new password must end sessions signed in with the old one")
	}
}

// Edge case 3 (core half): a membership change raises notBefore for Kild
// and SSO sessions only, and signing everyone out raises it for all.
func TestMembershipChangeRevokes(t *testing.T) {
	f := newFixture(t, &Policy{Protected: true, Methods: Methods{Kild: &AllowMethod{}, Password: true}})
	c0 := f.routeCheck(f.env)
	f.now = f.now.Add(time.Minute)
	if err := f.svc.MembersChanged(f.ctx, f.pid); err != nil {
		t.Fatal(err)
	}
	c1 := f.routeCheck(f.env)
	if c1.NotBefore != f.now.Unix() || c1.NotBefore <= c0.NotBefore {
		t.Fatalf("notBefore after a membership change: %d (was %d)", c1.NotBefore, c0.NotBefore)
	}
	// A password-only policy is not touched by membership.
	f.setPolicy(pwPolicy())
	if c := f.routeCheck(f.env); c.NotBefore != 0 {
		t.Fatalf("password-only: notBefore %d", c.NotBefore)
	}
	f.now = f.now.Add(time.Minute)
	if err := f.svc.SignOutAll(f.ctx, f.st, f.pid, f.rid); err != nil {
		t.Fatal(err)
	}
	if c := f.routeCheck(f.env); c.NotBefore != f.now.Unix()+1 {
		t.Fatalf("sign everyone out: notBefore %d", c.NotBefore)
	}
	// The removed member's renewal fails at the handoff.
	f.setPolicy(&Policy{Protected: true, Methods: Methods{Kild: &AllowMethod{}}})
	_, err := f.svc.Handoff(f.ctx, f.env, f.rid, host, "", MethodKild, Person{UserID: "usr_1", Email: "ana@example.com", Member: false})
	var he *HandoffError
	if !asHandoff(err, &he) || he.Title != "Not a member" {
		t.Fatalf("a former member is refused: %v", err)
	}
}

func asHandoff(err error, out **HandoffError) bool {
	h, ok := err.(*HandoffError)
	*out = h
	return ok
}

// Edge case 6: five wrong codes void the code; a resend keeps the count and
// is rate limited.
func TestEmailCodeAttempts(t *testing.T) {
	f := newFixture(t, emailPolicy("@example.com"))
	ask := func() *httptest.ResponseRecorder {
		ck, form := f.form()
		form.Set("email", "Ana@Example.com")
		w := f.visit("POST", "/email", form, ck)
		f.svc.WaitSends()
		return w
	}
	try := func(code string) *httptest.ResponseRecorder {
		ck, form := f.form()
		form.Set("email", "ana@example.com")
		form.Set("code", code)
		return f.visit("POST", "/code", form, ck)
	}
	ask()
	codes := f.mail.codes("ana@example.com")
	if len(codes) != 1 || len(codes[0]) != 6 {
		t.Fatalf("one 6-digit code: %v", codes)
	}
	wrong := "000000"
	if codes[0] == wrong {
		wrong = "111111"
	}
	if ask(); len(f.mail.codes("ana@example.com")) != 1 {
		t.Fatal("a resend inside access.code.resend_interval sends nothing")
	}
	for i := range 5 {
		if w := try(wrong); w.Code != http.StatusUnauthorized {
			t.Fatalf("wrong code %d: %d", i+1, w.Code)
		}
	}
	if w := try(codes[0]); w.Code != http.StatusUnauthorized {
		t.Fatalf("after five wrong codes the right one is void too: %d", w.Code)
	}
	f.now = f.now.Add(2 * time.Minute)
	ask()
	if n := len(f.mail.codes("ana@example.com")); n != 1 {
		t.Fatalf("a resend inside the attempts window sends no fresh code (the count is kept): %d sent", n)
	}
	f.now = f.now.Add(10 * time.Minute) // the window is over
	ask()
	codes = f.mail.codes("ana@example.com")
	if len(codes) != 2 {
		t.Fatalf("a new window sends a new code: %v", codes)
	}
	w := try(codes[1])
	if w.Code != http.StatusSeeOther || cookie(w, gate.AccessCookie) == nil {
		t.Fatalf("the new code signs in: %d %s", w.Code, w.Body.String())
	}
	if w := try(codes[1]); w.Code != http.StatusUnauthorized {
		t.Fatal("a code works once")
	}
}

// Edge case 7: emailed codes need SMTP; Validate says so (the API's stage
// check names notify.smtp.host, TestAccessStageChecks), and with SMTP gone
// nothing is sent.
func TestEmailNeedsSMTP(t *testing.T) {
	if _, need := emailPolicy("*").Validate(); !need.SMTP {
		t.Fatal("an email policy needs SMTP")
	}
	if _, need := pwPolicy().Validate(); need.SMTP {
		t.Fatal("a password policy does not")
	}
	f := newFixture(t, emailPolicy("*"))
	f.mail.smtp = false
	ck, form := f.form()
	form.Set("email", "ana@example.com")
	f.visit("POST", "/email", form, ck)
	f.svc.WaitSends()
	if len(f.mail.codes("ana@example.com")) != 0 {
		t.Fatal("no SMTP: nothing sent")
	}
}

// Edge case 20: an allowed and an unknown address get the same answer.
func TestEmailCodeNoEnumeration(t *testing.T) {
	f := newFixture(t, emailPolicy("ana@example.com"))
	answer := func(addr string) (int, string) {
		ck, form := f.form()
		form.Set("email", addr)
		w := f.visit("POST", "/email", form, ck)
		f.svc.WaitSends()
		body := strings.ReplaceAll(w.Body.String(), addr, "ADDR")
		return w.Code, regexp.MustCompile(`name="form" value="[0-9a-f]+"`).ReplaceAllString(body, "")
	}
	c1, b1 := answer("ana@example.com")
	c2, b2 := answer("eve@example.com")
	if c1 != c2 || b1 != b2 {
		t.Fatalf("answers differ: %d vs %d\n%s\n---\n%s", c1, c2, b1, b2)
	}
	if len(f.mail.codes("ana@example.com")) != 1 || len(f.mail.codes("eve@example.com")) != 0 {
		t.Fatalf("only the allowed address gets mail: %v", f.mail.sent)
	}
}

// Edge case 19: the handoff code works once, on its host, for its service.
func TestHandoffSingleUse(t *testing.T) {
	f := newFixture(t, &Policy{Protected: true, Methods: Methods{Kild: &AllowMethod{}}})
	ana := Person{UserID: "usr_1", Email: "ana@example.com", Member: true}
	if _, err := f.svc.Handoff(f.ctx, f.env, f.rid, "evil.example", "", MethodKild, ana); err == nil {
		t.Fatal("a handoff to another host is refused")
	}
	code, err := f.svc.Handoff(f.ctx, f.env, f.rid, host, "", MethodKild, ana)
	if err != nil {
		t.Fatal(err)
	}
	// On another host the code is spent and refused.
	if w := f.visitHost("other.example.com", "203.0.113.9", "GET", "/callback?code="+code+"&rd=%2F", nil); w.Code != http.StatusForbidden {
		t.Fatalf("another host: %d", w.Code)
	}
	if w := f.visit("GET", "/callback?code="+code+"&rd=%2F", nil); w.Code != http.StatusForbidden {
		t.Fatalf("a code tried once elsewhere is spent: %d", w.Code)
	}
	code, _ = f.svc.Handoff(f.ctx, f.env, f.rid, host, "", MethodKild, ana)
	w := f.visit("GET", "/callback?code="+code+"&rd=%2Fhome", nil)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/home" || cookie(w, gate.AccessCookie) == nil {
		t.Fatalf("first use signs in: %d %q", w.Code, w.Header().Get("Location"))
	}
	if w := f.visit("GET", "/callback?code="+code+"&rd=%2F", nil); w.Code != http.StatusForbidden {
		t.Fatalf("second use: %d", w.Code)
	}
	// An expired code is refused.
	code, _ = f.svc.Handoff(f.ctx, f.env, f.rid, host, "", MethodKild, ana)
	f.now = f.now.Add(31 * time.Second)
	if w := f.visit("GET", "/callback?code="+code+"&rd=%2F", nil); w.Code != http.StatusForbidden {
		t.Fatalf("expired: %d", w.Code)
	}
	// The issued cookie is one the router accepts.
	f.now = f.now.Add(-31 * time.Second)
	sc := cookie(w, gate.AccessCookie)
	h := http.Header{"Cookie": {sc.Name + "=" + sc.Value}}
	if _, why := gate.SessionOf([]gate.Key{f.key}, f.routeCheck(f.env), h, f.now); why != "" {
		t.Fatalf("the router refuses the issued session: %s", why)
	}
}

// Edge case 16 (core half): only the token's hash is stored; the value is
// shown once and the list has names only.
func TestMachineTokenHashed(t *testing.T) {
	f := newFixture(t, &Policy{Protected: true, Methods: Methods{Tokens: true}})
	tok, value, err := f.svc.CreateToken(f.ctx, f.st, f.pid, f.rid, "ci", "usr_1", config.Instance)
	if err != nil || !strings.HasPrefix(value, "kat_") || tok.Hash != "" {
		t.Fatalf("create: %+v %q %v", tok, value, err)
	}
	if _, _, err := f.svc.CreateToken(f.ctx, f.st, f.pid, f.rid, "CI", "usr_1", config.Instance); err == nil {
		t.Fatal("names are unique")
	}
	rec, err := f.st.GetRecord(f.ctx, KindState, f.rid)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rec.Data), value) || !strings.Contains(string(rec.Data), gate.HashToken(value)) {
		t.Fatal("the record holds the hash, never the value")
	}
	st, _ := f.svc.StatusOf(f.ctx, f.rid)
	if len(st.Tokens) != 1 || st.Tokens[0].Name != "ci" || st.Tokens[0].Hash != "" {
		t.Fatalf("status lists names only: %+v", st.Tokens)
	}
	c := f.routeCheck(f.env)
	if len(c.Tokens) != 1 || c.Tokens[0].Hash != gate.HashToken(value) {
		t.Fatalf("the route gets the hash: %+v", c.Tokens)
	}
	if _, err := f.svc.DeleteToken(f.ctx, f.st, f.pid, f.rid, tok.ID); err != nil {
		t.Fatal(err)
	}
	if c := f.routeCheck(f.env); len(c.Tokens) != 0 {
		t.Fatal("a deleted token leaves the route")
	}
}

// Edge case 18: a document from before access policies is public.
func TestNoPolicyIsPublic(t *testing.T) {
	f := newFixture(t, nil)
	if c := f.routeCheck(f.env); c != nil {
		t.Fatalf("no config.access: no check, got %+v", c)
	}
	if p, on := Effective(&domain.Resource{Kind: domain.KindService, Spec: json.RawMessage(`{"source":{"image":"x"}}`)}, nil); on || p.Protected {
		t.Fatal("no policy is public")
	}
	f.setPolicy(&Policy{Protected: false, Methods: Methods{Password: true}})
	if c := f.routeCheck(f.env); c != nil {
		t.Fatal("protected: false is public too")
	}
}

// Edge case 14: a PR preview copies the policy (it is part of the document)
// and none of the share links (records of the base environment); a project
// default marked previewsOnly applies there alone.
func TestPreviewCopiesPolicyOnly(t *testing.T) {
	f := newFixture(t, nil)
	if _, err := f.svc.shares.Create(f.ctx, share.CreateInput{ProjectID: f.pid, EnvironmentID: f.env, ResourceID: f.rid, Router: "n1", Base: "kild.test", Chain: config.Instance}); err != nil {
		t.Fatal(err)
	}
	prev := f.newEnv("pr-7", pwPolicy())
	if err := f.st.PutRecord(f.ctx, &store.Record{Kind: previews.RecordKind, ID: prev, Scope: "project", ScopeID: f.pid,
		Data: json.RawMessage(`{"environmentId":"` + prev + `","projectId":"` + f.pid + `","baseEnvironmentId":"` + f.env + `","state":"active"}`)}); err != nil {
		t.Fatal(err)
	}
	if c := f.routeCheck(prev); c == nil {
		t.Fatal("the preview keeps its copied policy")
	}
	if ls, _ := f.svc.shares.List(f.ctx, prev); len(ls) != 0 {
		t.Fatalf("no share link follows into the preview: %d", len(ls))
	}
	// A previews-only default protects the preview's unprotected services, not production.
	f.setPolicy(nil)
	if _, err := f.svc.SetDefault(f.ctx, f.st, DefaultScope{"project", f.pid}, &ProjectDflt{Policy: *pwPolicy(), PreviewsOnly: true}); err != nil {
		t.Fatal(err)
	}
	if c := f.routeCheck(f.env); c != nil {
		t.Fatal("previewsOnly leaves production public")
	}
	other := f.newEnv("pr-8", nil)
	_ = f.st.PutRecord(f.ctx, &store.Record{Kind: previews.RecordKind, ID: other, Scope: "project", ScopeID: f.pid,
		Data: json.RawMessage(`{"environmentId":"` + other + `","projectId":"` + f.pid + `","state":"active"}`)})
	f.svc.Invalidate()
	if c := f.routeCheck(other); c == nil {
		t.Fatal("previewsOnly protects a preview without its own policy")
	}
}

func TestPasswordSignInLimited(t *testing.T) {
	f := newFixture(t, pwPolicy())
	f.setPassword("correct horse")
	for i := range 10 {
		ck, form := f.form()
		form.Set("password", "wrong")
		if w := f.visit("POST", "/password", form, ck); w.Code != http.StatusUnauthorized {
			t.Fatalf("wrong %d: %d", i, w.Code)
		}
	}
	ck, form := f.form()
	form.Set("password", "correct horse")
	if w := f.visit("POST", "/password", form, ck); w.Code != http.StatusTooManyRequests {
		t.Fatalf("over access.password.attempts even the right one waits: %d", w.Code)
	}
	// Another address is not affected.
	w := f.visitHost(host, "198.51.100.7", "POST", "/password", form, ck)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("another address: %d", w.Code)
	}
	// Without the form cookie (login CSRF) the form is refused.
	form.Set("form", "forged")
	if w := f.visit("POST", "/password", form); w.Code != http.StatusBadRequest {
		t.Fatalf("no form cookie: %d", w.Code)
	}
}

func TestPolicyValidate(t *testing.T) {
	for name, c := range map[string]struct {
		p    Policy
		want string
	}{
		"no way in":  {Policy{Protected: true}, "at least one way in"},
		"bad email":  {Policy{Protected: true, Methods: Methods{Email: &AllowMethod{Allow: []string{"nope"}}}}, "not an email"},
		"bad cidr":   {Policy{Protected: true, Methods: Methods{Addresses: []string{"10.0.0.0/33"}}}, "not an address"},
		"bad bypass": {Policy{Protected: true, Methods: Methods{Password: true}, Bypass: []string{"healthz"}}, "not a path pattern"},
		"mid star":   {Policy{Protected: true, Methods: Methods{Password: true}, Paths: []string{"/a/*/b"}}, "not a path pattern"},
		"bad host":   {Policy{Protected: true, Methods: Methods{Password: true}, Hosts: []string{"https://x"}}, "not one of the service's domains"},
	} {
		errs, _ := c.p.Validate()
		if !strings.Contains(strings.Join(errs, ";"), c.want) {
			t.Errorf("%s: %v", name, errs)
		}
	}
	if errs, _ := (Policy{Protected: true, Methods: Methods{Password: true}, Bypass: []string{"/healthz", "/webhooks/*", "/static/"}}).Validate(); len(errs) != 0 {
		t.Fatal(errs)
	}
}

// One machine has a whole IPv6 /64 to itself: it still gets one share of the
// waiting sign-ins, and pushes out its own, not others'.
func TestWaitingSignInsPerNetwork(t *testing.T) {
	var d devices
	now := time.Now()
	add := func(ip string, i int) bool {
		n := &device{expires: now.Add(time.Hour), made: now.Add(time.Duration(i) * time.Second)}
		_, n.net = router.Bucket(router.Action{}, ip, nil, 64)
		return d.add(ip, n, now, 10, 3)
	}
	if !add("198.51.100.7", 0) || !add("2001:db8:1::1", 0) {
		t.Fatal("refused")
	}
	for i := range 40 {
		if !add(fmt.Sprintf("2001:db8::%x", i+1), i) {
			t.Fatalf("%d: a stranger filled the list", i)
		}
	}
	if len(d.wait) != 5 || d.wait[digest("198.51.100.7")] == nil || d.wait[digest("2001:db8:1::1")] == nil {
		t.Errorf("%d waiting", len(d.wait))
	}
}

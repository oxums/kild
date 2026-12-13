package parity

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
)

// P2 teams (OXU-640): invites, project roles, quotas, component grants,
// single sign-on and the audit log, through the public API.

const teamsPassword = "correct horse battery staple"

// teamsUser is a local account made by the owner and signed in on its own client.
type teamsUser struct {
	ID, Email string
	c         *client
}

func newTeamsUser(t *testing.T, owner *client, label string) teamsUser {
	t.Helper()
	email := fmt.Sprintf("%s-%d-%d@parity.test", label, time.Now().UnixNano()%1_000_000, seq.Add(1))
	var u struct{ ID string }
	owner.ok(t, "POST", "/v1/users", map[string]string{"email": email, "name": label, "password": teamsPassword, "role": "user"}, &u)
	c := newClient(owner.base)
	c.ok(t, "POST", "/v1/session", map[string]string{"email": email, "password": teamsPassword}, nil)
	return teamsUser{ID: u.ID, Email: email, c: c}
}

// denied asserts the call is refused (403, or 404 where the API hides what you may not see).
func denied(t *testing.T, c *client, what, method, path string, body any) {
	t.Helper()
	code, _, b, err := c.raw(method, path, body)
	if err != nil || (code != 403 && code != 404) {
		t.Fatalf("%s: %s %s should be refused, got %d %s %v", what, method, path, code, b, err)
	}
}

// listenParity listens on a free port of KILD_PARITY_PORTS: fake external
// services (identity providers, echo servers) stay inside the range the brief allows.
func listenParity(t *testing.T) net.Listener {
	t.Helper()
	spec := os.Getenv("KILD_PARITY_PORTS")
	if spec == "" {
		spec = "20100-20149"
	}
	lo, hi, _ := strings.Cut(spec, "-")
	from, _ := strconv.Atoi(strings.TrimSpace(lo))
	to, _ := strconv.Atoi(strings.TrimSpace(hi))
	for p := from; p <= to; p++ {
		if l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p)); err == nil {
			return l
		}
	}
	t.Fatalf("no free port left in KILD_PARITY_PORTS=%s for a fake service: widen the range", spec)
	return nil
}

// serveParity runs h on a port of the parity range and returns its base URL.
func serveParity(t *testing.T, h http.Handler) string {
	t.Helper()
	s := &httptest.Server{Listener: listenParity(t), Config: &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}}
	s.Start()
	t.Cleanup(s.Close)
	return s.URL
}

func projectWorkspace(t *testing.T, c *client, projectID string) string {
	t.Helper()
	var pr struct{ WorkspaceID string }
	c.ok(t, "GET", "/v1/projects/"+projectID, nil, &pr)
	if pr.WorkspaceID == "" {
		t.Fatalf("project %s has no workspaceId", projectID)
	}
	return pr.WorkspaceID
}

type memberView struct {
	UserID, Email, Role, Scope string
}

func projectMembers(t *testing.T, c *client, projectID string) map[string]memberView {
	t.Helper()
	var list []memberView
	c.ok(t, "GET", "/v1/projects/"+projectID+"/members", nil, &list)
	out := map[string]memberView{}
	for _, m := range list {
		out[m.UserID] = m
	}
	return out
}

// latestDeployment waits until resource id has a deployment in a final state and returns it.
func latestDeployment(t *testing.T, c *client, id string, done func(deployment) bool) deployment {
	t.Helper()
	var last deployment
	eventually(t, func() string { return fmt.Sprintf("resource %s: no finished deployment; last %+v", id, last) }, func() bool {
		var out []deployment
		c.ok(t, "GET", "/v1/resources/"+id+"/deployments", nil, &out)
		if len(out) == 0 {
			return false
		}
		last = out[0]
		return done(last)
	})
	return last
}

func finished(d deployment) bool {
	switch d.State {
	case "active", "failed", "crashed", "removed", "aborted", "skipped":
		return true
	}
	return false
}

// ---- invites ----

func TestTeamsInvites(t *testing.T) {
	c := item(t, "teams.invites")
	p := newProject(t, c)
	email := fmt.Sprintf("invitee-%d@parity.test", time.Now().UnixNano()%1_000_000)

	type inviteOut struct {
		Invite struct {
			ID, State, Hint string
			ExpiresAt       time.Time
		}
		Secret, URL string
	}
	var inv inviteOut
	c.ok(t, "POST", "/v1/invites", map[string]any{"projectId": p.ID, "projectRole": "deployer", "email": email, "note": "welcome aboard"}, &inv)
	if inv.Secret == "" || !strings.Contains(inv.URL, inv.Secret) || inv.Invite.State != "pending" {
		t.Fatalf("a new invite: %+v (want a pending invite with its secret in the link)", inv)
	}
	if !inv.Invite.ExpiresAt.After(time.Now()) {
		t.Fatalf("an invite without expiresAt must still expire (teams.invite.ttl), got %v", inv.Invite.ExpiresAt)
	}
	var list []map[string]any
	c.ok(t, "GET", "/v1/invites", nil, &list)
	if !strings.Contains(toJSON(list), inv.Invite.ID) || strings.Contains(toJSON(list), inv.Secret) {
		t.Fatalf("GET /v1/invites must list the invite and never its secret: %s", toJSON(list))
	}

	anon := newClient(c.base)
	var view struct {
		State, ProjectRole, ProjectName, Email, Note string
		AccountExists                                bool
	}
	anon.ok(t, "POST", "/v1/invites/inspect", map[string]string{"token": inv.Secret}, &view)
	if view.State != "pending" || view.ProjectRole != "deployer" || view.Email != email || view.Note != "welcome aboard" || view.AccountExists {
		t.Fatalf("inspecting the link (signed out): %+v", view)
	}

	// Signed out: accepting creates the account, signs it in and grants the role.
	var sess struct{ User struct{ ID, Email string } }
	anon.ok(t, "POST", "/v1/invites/accept", map[string]string{"token": inv.Secret, "name": "Invitee", "password": teamsPassword}, &sess)
	if sess.User.Email != email {
		t.Fatalf("accepting signed in as %q, want %q", sess.User.Email, email)
	}
	var me struct{ Email string }
	anon.ok(t, "GET", "/v1/me", nil, &me)
	if me.Email != email {
		t.Fatalf("after accepting, /v1/me is %q: the new account is not signed in", me.Email)
	}
	if m := projectMembers(t, c, p.ID)[sess.User.ID]; m.Role != "deployer" {
		t.Fatalf("the invite's role was not granted: member %+v", m)
	}
	anon.ok(t, "GET", p.envPath()+"/view", nil, nil) // a deployer reads the project

	// Single use.
	other := newClient(c.base)
	other.fails(t, 410, "invite_gone", "POST", "/v1/invites/accept", map[string]string{"token": inv.Secret, "name": "Second", "password": teamsPassword})
	anon.ok(t, "POST", "/v1/invites/inspect", map[string]string{"token": inv.Secret}, &view)
	if view.State != "accepted" {
		t.Fatalf("an accepted invite inspects as %q", view.State)
	}
	newClient(c.base).fails(t, 404, "invite_not_found", "POST", "/v1/invites/inspect", map[string]string{"token": inv.Secret + "x"})

	// Expiring.
	var short inviteOut
	c.ok(t, "POST", "/v1/invites", map[string]any{"projectId": p.ID, "projectRole": "viewer", "expiresAt": time.Now().Add(1500 * time.Millisecond)}, &short)
	time.Sleep(2 * time.Second)
	anon2 := newClient(c.base)
	anon2.ok(t, "POST", "/v1/invites/inspect", map[string]string{"token": short.Secret}, &view)
	if view.State != "expired" {
		t.Fatalf("an invite past its expiry inspects as %q", view.State)
	}
	anon2.fails(t, 410, "invite_gone", "POST", "/v1/invites/accept", map[string]string{"token": short.Secret, "email": "late@parity.test", "name": "Late", "password": teamsPassword})
	c.fails(t, 422, "", "POST", "/v1/invites", map[string]any{"projectId": p.ID, "projectRole": "viewer", "expiresAt": time.Now().Add(-time.Hour)})

	// Revoked.
	var rev inviteOut
	c.ok(t, "POST", "/v1/invites", map[string]any{"projectId": p.ID, "projectRole": "viewer"}, &rev)
	c.ok(t, "DELETE", "/v1/invites/"+rev.Invite.ID, nil, nil)
	newClient(c.base).fails(t, 410, "invite_gone", "POST", "/v1/invites/accept", map[string]string{"token": rev.Secret, "email": "revoked@parity.test", "name": "R", "password": teamsPassword})
	c.fails(t, 409, "invite_not_pending", "DELETE", "/v1/invites/"+rev.Invite.ID, nil)

	// Tied to roles: someone without manage rights on the project cannot invite to it.
	u := newTeamsUser(t, c, "inviter")
	c.ok(t, "PUT", "/v1/projects/"+p.ID+"/members/"+u.ID, map[string]string{"role": "editor"}, nil)
	denied(t, u.c, "an editor inviting to the project", "POST", "/v1/invites", map[string]any{"projectId": p.ID, "projectRole": "owner"})
}

// ---- project and workspace roles ----

func TestTeamsProjectRoles(t *testing.T) {
	c := item(t, "teams.project-roles")
	p := newProject(t, c)
	web := p.service(t, "web", nil, nil)
	p.deployOne(t, web)

	viewer, deployer, editor := newTeamsUser(t, c, "viewer"), newTeamsUser(t, c, "deployer"), newTeamsUser(t, c, "editor")
	for u, role := range map[teamsUser]string{viewer: "viewer", deployer: "deployer", editor: "editor"} {
		c.ok(t, "PUT", "/v1/projects/"+p.ID+"/members/"+u.ID, map[string]string{"role": role}, nil)
	}
	members := projectMembers(t, c, p.ID)
	for u, role := range map[teamsUser]string{viewer: "viewer", deployer: "deployer", editor: "editor"} {
		if members[u.ID].Role != role {
			t.Fatalf("members list: %s has role %q, want %q", u.Email, members[u.ID].Role, role)
		}
	}
	stage := map[string]any{"op": "update", "resourceId": web, "patch": map[string]any{"variables": map[string]string{"A": "1"}}}

	// viewer: reads only.
	viewer.c.ok(t, "GET", p.envPath()+"/view", nil, nil)
	denied(t, viewer.c, "a viewer staging a change", "POST", p.envPath()+"/changeset/changes", stage)
	denied(t, viewer.c, "a viewer redeploying", "POST", "/v1/resources/"+web+"/redeploy", nil)

	// deployer: deploys, cannot edit.
	deployer.c.ok(t, "GET", p.envPath()+"/view", nil, nil)
	denied(t, deployer.c, "a deployer staging a change", "POST", p.envPath()+"/changeset/changes", stage)
	deployer.c.ok(t, "POST", "/v1/resources/"+web+"/redeploy", nil, nil)

	// editor: edits and applies, cannot manage members or protection.
	editor.c.ok(t, "POST", p.envPath()+"/changeset/changes", stage, nil)
	editor.c.ok(t, "POST", p.envPath()+"/changeset/apply", map[string]any{"deploy": false, "message": "editor change"}, nil)
	denied(t, editor.c, "an editor adding a member", "PUT", "/v1/projects/"+p.ID+"/members/"+viewer.ID, map[string]string{"role": "owner"})
	denied(t, editor.c, "an editor protecting the environment", "PATCH", p.envPath(), map[string]any{"protected": true})

	// Outsiders see nothing.
	outsider := newTeamsUser(t, c, "outsider")
	denied(t, outsider.c, "a non-member reading the project", "GET", p.envPath()+"/view", nil)

	// Workspace roles apply to every project of the workspace; a project role overrides them.
	var ws struct{ ID string }
	c.ok(t, "POST", "/v1/workspaces", map[string]string{"name": fmt.Sprintf("Parity team %d", seq.Add(1))}, &ws)
	var wp struct {
		Project     struct{ ID string }
		Environment struct{ ID string }
	}
	c.ok(t, "POST", "/v1/projects", map[string]any{"name": fmt.Sprintf("parity-ws-%d", seq.Add(1)), "workspaceId": ws.ID}, &wp)
	wenv := "/v1/environments/" + wp.Environment.ID
	m := newTeamsUser(t, c, "wsviewer")
	c.ok(t, "PUT", "/v1/workspaces/"+ws.ID+"/members/"+m.ID, map[string]string{"role": "viewer"}, nil)
	m.c.ok(t, "GET", wenv+"/view", nil, nil)
	newSvc := map[string]any{"op": "create", "input": map[string]any{"name": "api", "kind": "service", "source": map[string]string{"image": "nginx:1"}}}
	denied(t, m.c, "a workspace viewer staging in its project", "POST", wenv+"/changeset/changes", newSvc)
	c.ok(t, "PUT", "/v1/projects/"+wp.Project.ID+"/members/"+m.ID, map[string]string{"role": "editor"}, nil)
	m.c.ok(t, "POST", wenv+"/changeset/changes", newSvc, nil)
	c.fails(t, 409, "last_admin", "DELETE", "/v1/workspaces/"+ws.ID+"/members/"+parityOwnerID(t, c)+"?confirm=true", nil)
}

func parityOwnerID(t *testing.T, c *client) string {
	t.Helper()
	var me struct{ ID string }
	c.ok(t, "GET", "/v1/me", nil, &me)
	return me.ID
}

// ---- quotas ----

func TestTeamsQuotas(t *testing.T) {
	c := item(t, "teams.quotas")
	p := newProject(t, c)
	ws := projectWorkspace(t, c, p.ID)
	c.ok(t, "PUT", "/v1/config/project/quota.project.services?id="+p.ID, map[string]any{"value": 1}, nil)

	first := p.service(t, "first", nil, nil)
	p.deployOne(t, first)
	second := p.service(t, "second", nil, nil)
	p.apply(t, true, "a second service, over the quota")
	d := latestDeployment(t, c, second, finished)
	if d.State == "active" || !strings.Contains(d.Message, "quota.project.services") {
		t.Fatalf("a deployment over quota.project.services=1 was admitted or did not say which setting to change: state %q, message %q", d.State, d.Message)
	}

	var rep struct {
		Projects map[string]struct {
			Usage, Limits map[string]float64
		}
	}
	c.ok(t, "GET", "/v1/workspaces/"+ws+"/quota", nil, &rep)
	if u := rep.Projects[p.ID]; u.Usage["services"] != 2 || u.Limits["services"] != 1 {
		t.Fatalf("quota report for the project: %+v (want services usage 2, limit 1)", u)
	}

	// Raising the limit lets the same service deploy.
	c.ok(t, "PUT", "/v1/config/project/quota.project.services?id="+p.ID, map[string]any{"value": 5}, nil)
	c.ok(t, "POST", "/v1/resources/"+second+"/redeploy", nil, nil)
	if d := latestDeployment(t, c, second, finished); d.State != "active" {
		t.Fatalf("after raising the quota the deployment is %q: %s", d.State, d.Message)
	}

	// A workspace limit caps all its projects together (a team workspace of its own, so other tests are not limited).
	var team struct{ ID string }
	c.ok(t, "POST", "/v1/workspaces", map[string]string{"name": fmt.Sprintf("Quota team %d", seq.Add(1))}, &team)
	c.ok(t, "PUT", "/v1/config/workspace/quota.workspace.services?id="+team.ID, map[string]any{"value": 1}, nil)
	inTeam := func(name string) project {
		var out struct {
			Project     struct{ ID string }
			Environment struct{ ID string }
		}
		c.ok(t, "POST", "/v1/projects", map[string]any{"name": fmt.Sprintf("parity-quota-%s-%d", name, seq.Add(1)), "workspaceId": team.ID}, &out)
		return project{ID: out.Project.ID, Env: out.Environment.ID, c: c}
	}
	a := inTeam("a")
	one := a.service(t, "one", nil, nil)
	a.deployOne(t, one)
	b := inTeam("b")
	two := b.service(t, "two", nil, nil)
	b.apply(t, true, "over the workspace quota")
	if d := latestDeployment(t, c, two, finished); d.State == "active" || !strings.Contains(d.Message, "quota.workspace.services") {
		t.Fatalf("a deployment over quota.workspace.services=1 (another project already uses it) was admitted: state %q, message %q", d.State, d.Message)
	}
}

// ---- component grants ----

func TestTeamsComponentGrants(t *testing.T) {
	c := item(t, "teams.component-grants")
	var ci struct{ ID, Name string }
	name := fmt.Sprintf("Parity restricted %d", seq.Add(1))
	c.ok(t, "POST", "/v1/components", map[string]any{"component": "c/fake", "name": name}, &ci)
	t.Cleanup(func() { _ = c.call("DELETE", "/v1/components/"+ci.ID+"?confirm="+url.QueryEscape(name), nil, nil) })

	var other struct{ ID string }
	c.ok(t, "POST", "/v1/workspaces", map[string]string{"name": fmt.Sprintf("Grantee %d", seq.Add(1))}, &other)
	type grant struct{ InstanceID, SubjectKind, SubjectID string }
	var grants []grant
	c.ok(t, "PUT", "/v1/components/"+ci.ID+"/grants", map[string]any{"subjects": []map[string]string{{"kind": "workspace", "id": other.ID}}}, &grants)
	if len(grants) != 1 || grants[0].SubjectID != other.ID {
		t.Fatalf("grants after setting: %+v", grants)
	}
	c.ok(t, "GET", "/v1/components/"+ci.ID+"/grants", nil, &grants)
	if len(grants) != 1 || grants[0].SubjectKind != "workspace" {
		t.Fatalf("GET grants: %+v", grants)
	}

	// A project outside the grant that binds the instance fails at admission.
	p := newProject(t, c)
	c.ok(t, "PUT", "/v1/config/project/deploy.instance.c?id="+p.ID, map[string]any{"value": ci.ID}, nil)
	web := p.service(t, "web", nil, nil)
	p.apply(t, true, "bind the restricted backend")
	d := latestDeployment(t, c, web, finished)
	if d.State == "active" || !strings.Contains(d.Message, ci.ID) {
		t.Fatalf("a project without a grant deployed on the restricted instance: state %q, message %q", d.State, d.Message)
	}

	// Granting the project lets it deploy there.
	c.ok(t, "PUT", "/v1/components/"+ci.ID+"/grants", map[string]any{"subjects": []map[string]string{
		{"kind": "workspace", "id": other.ID}, {"kind": "project", "id": p.ID}}}, nil)
	c.ok(t, "POST", "/v1/resources/"+web+"/redeploy", nil, nil)
	if d := latestDeployment(t, c, web, finished); d.State != "active" {
		t.Fatalf("after granting the project the deployment is %q: %s", d.State, d.Message)
	}

	// Only admins see or change grants.
	u := newTeamsUser(t, c, "grants")
	denied(t, u.c, "a user listing grants", "GET", "/v1/components/"+ci.ID+"/grants", nil)
	denied(t, u.c, "a user setting grants", "PUT", "/v1/components/"+ci.ID+"/grants", map[string]any{"subjects": []map[string]string{}})
}

// ---- single sign-on: a local OpenID provider ----

type fakeIDP struct {
	t        *testing.T
	url      string
	key      *rsa.PrivateKey
	clientID string
	secret   string

	mu     sync.Mutex
	next   map[string]any // the claims of the next sign-in
	grants map[string]idpGrant
}

type idpGrant struct {
	challenge, nonce, redirect string
	claims                     map[string]any
}

func newFakeIDP(t *testing.T) *fakeIDP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIDP{t: t, key: key, clientID: "kild-parity", secret: "parity-client-secret", grants: map[string]idpGrant{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": f.url, "authorization_endpoint": f.url + "/authorize", "token_endpoint": f.url + "/token",
			"jwks_uri": f.url + "/jwks", "code_challenge_methods_supported": []string{"S256"}, "response_types_supported": []string{"code"},
			"subject_types_supported": []string{"public"}, "id_token_signing_alg_values_supported": []string{"RS256"},
			"authorization_response_iss_parameter_supported": true})
	})
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	// The login page: checks the request like a real provider and sends the browser back with a code.
	mux.HandleFunc("GET /authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("client_id") != f.clientID || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("nonce") == "" ||
			!strings.Contains(q.Get("scope"), "openid") || q.Get("response_type") != "code" || q.Get("state") == "" {
			http.Error(w, "bad authorization request: "+r.URL.RawQuery, http.StatusBadRequest)
			return
		}
		code := rand.Text()
		f.mu.Lock()
		f.grants[code] = idpGrant{challenge: q.Get("code_challenge"), nonce: q.Get("nonce"), redirect: q.Get("redirect_uri"), claims: f.next}
		f.mu.Unlock()
		back, _ := url.Parse(q.Get("redirect_uri"))
		bq := back.Query()
		bq.Set("code", code)
		bq.Set("state", q.Get("state"))
		bq.Set("iss", f.url)
		back.RawQuery = bq.Encode()
		http.Redirect(w, r, back.String(), http.StatusFound)
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		id, sec, ok := r.BasicAuth()
		if !ok {
			id, sec = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
		}
		f.mu.Lock()
		g, found := f.grants[r.PostForm.Get("code")]
		delete(f.grants, r.PostForm.Get("code"))
		f.mu.Unlock()
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		switch {
		case id != f.clientID || sec != f.secret:
			http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
			return
		case !found || g.redirect != r.PostForm.Get("redirect_uri") || base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge:
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		claims := map[string]any{"iss": f.url, "aud": f.clientID, "nonce": g.nonce, "iat": time.Now().Unix(), "exp": time.Now().Add(5 * time.Minute).Unix()}
		for k, v := range g.claims {
			claims[k] = v
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at-" + rand.Text(), "token_type": "Bearer", "expires_in": 300, "id_token": f.sign(claims)})
	})
	f.url = serveParity(t, mux)
	return f
}

func (f *fakeIDP) sign(claims map[string]any) string {
	s, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: f.key, KeyID: "k1"}}, (&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		f.t.Fatal(err)
	}
	b, _ := json.Marshal(claims)
	obj, err := s.Sign(b)
	if err != nil {
		f.t.Fatal(err)
	}
	out, _ := obj.CompactSerialize()
	return out
}

// browser is a cookie-keeping client that does not follow redirects, so a
// test can walk the sign-in hops (Kild → provider → Kild) one by one.
type browser struct {
	hc *http.Client
}

func newBrowser() *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{hc: &http.Client{Jar: jar, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// get returns the status and the Location header.
func (b *browser) get(t *testing.T, u string) (int, string) {
	t.Helper()
	res, err := b.hc.Get(u)
	if err != nil {
		t.Fatalf("GET %s: %v", u, err)
	}
	defer func() { _ = res.Body.Close() }()
	return res.StatusCode, res.Header.Get("Location")
}

// signIn walks start → provider → callback and returns where Kild sent the browser last.
func (b *browser) signIn(t *testing.T, base, providerID string) string {
	t.Helper()
	code, loc := b.get(t, base+"/v1/sso/"+providerID+"/start?redirect=/projects")
	if code != http.StatusFound || loc == "" || strings.Contains(loc, "/signin") {
		t.Fatalf("starting single sign-on: %d → %q (want a redirect to the provider)", code, loc)
	}
	code, loc = b.get(t, loc)
	if code != http.StatusFound || !strings.Contains(loc, "/v1/sso/") {
		t.Fatalf("the provider's login page answered %d → %q (want a redirect back to Kild's callback)", code, loc)
	}
	_, loc = b.get(t, loc)
	return loc
}

// client turns the browser's cookies into a parity client.
func (b *browser) client(base string) *client {
	return &client{base: base, hc: &http.Client{Jar: b.hc.Jar, Timeout: 30 * time.Second}}
}

func TestTeamsSsoOidc(t *testing.T) {
	c := item(t, "teams.sso-oidc")
	idp := newFakeIDP(t)
	var ws struct{ ID string }
	c.ok(t, "POST", "/v1/workspaces", map[string]string{"name": fmt.Sprintf("SSO team %d", seq.Add(1))}, &ws)

	var disc struct{ Issuer, AuthorizationEndpoint, TokenEndpoint string }
	c.ok(t, "POST", "/v1/admin/sso/discover", map[string]string{"issuer": idp.url}, &disc)
	if disc.Issuer != idp.url || disc.AuthorizationEndpoint != idp.url+"/authorize" || disc.TokenEndpoint != idp.url+"/token" {
		t.Fatalf("discovery of %s: %+v", idp.url, disc)
	}
	c.fails(t, 422, "", "POST", "/v1/admin/sso/providers", map[string]any{"kind": "oidc", "name": "Plain http", "issuer": "http://idp.example.com",
		"clientId": "x", "clientSecret": "y", "enabled": true})

	var pv struct{ ID, RedirectURI string }
	c.ok(t, "POST", "/v1/admin/sso/providers", map[string]any{"kind": "oidc", "name": "Parity IdP", "issuer": idp.url, "clientId": idp.clientID,
		"clientSecret": idp.secret, "scopes": []string{"groups"}, "autoCreate": true, "enabled": true,
		"mappings": []map[string]string{{"group": "kild-admins", "scope": "instance", "role": "admin"}, {"group": "eng", "scope": "workspace", "workspaceId": ws.ID, "role": "deployer"}}}, &pv)
	t.Cleanup(func() { _ = c.call("DELETE", "/v1/admin/sso/providers/"+pv.ID, nil, nil) })
	if !strings.HasSuffix(pv.RedirectURI, "/v1/sso/"+pv.ID+"/callback") {
		t.Fatalf("redirectUri %q is not the provider's own callback", pv.RedirectURI)
	}
	var list []map[string]any
	c.ok(t, "GET", "/v1/admin/sso/providers", nil, &list)
	if strings.Contains(toJSON(list), idp.secret) {
		t.Fatal("listing providers returns the client secret")
	}
	var opts struct {
		Providers []struct{ ID, Name string }
	}
	newClient(c.base).ok(t, "GET", "/v1/sso", nil, &opts)
	if !strings.Contains(toJSON(opts), pv.ID) {
		t.Fatalf("the sign-in page options do not list the provider: %+v", opts)
	}

	// An admin of the IdP's kild-admins group signs in for the first time: a new account, mapped roles.
	email := fmt.Sprintf("sso-%d@corp.test", time.Now().UnixNano()%1_000_000)
	idp.mu.Lock()
	idp.next = map[string]any{"sub": "u-" + rand.Text(), "email": email, "email_verified": true, "name": "Sso Person", "groups": []string{"kild-admins", "eng"}}
	idp.mu.Unlock()
	b := newBrowser()
	if dest := b.signIn(t, c.base, pv.ID); dest != "/projects" {
		t.Fatalf("after signing in Kild sent the browser to %q, want the requested /projects", dest)
	}
	var me struct{ ID, Email, Role string }
	b.client(c.base).ok(t, "GET", "/v1/me", nil, &me)
	if me.Email != email || me.Role != "admin" {
		t.Fatalf("signed in through SSO as %+v, want %s with the mapped admin role", me, email)
	}
	var wm []memberView
	c.ok(t, "GET", "/v1/workspaces/"+ws.ID+"/members", nil, &wm)
	found := false
	for _, m := range wm {
		found = found || (m.UserID == me.ID && m.Role == "deployer")
	}
	if !found {
		t.Fatalf("group eng was not mapped to deployer in the workspace: %+v", wm)
	}

	// A replayed or foreign callback signs nobody in.
	evil := newBrowser()
	code, loc := evil.get(t, c.base+"/v1/sso/"+pv.ID+"/callback?code=stolen&state=guess")
	if code != http.StatusFound || !strings.Contains(loc, "sso_error") {
		t.Fatalf("a callback without the browser's state answered %d → %q (want back to sign-in with an explanation)", code, loc)
	}
	if st, _, _, _ := evil.client(c.base).raw("GET", "/v1/me", nil); st != 401 {
		t.Fatalf("a forged callback opened a session (GET /v1/me: %d)", st)
	}
}

// ---- Sign in with GitHub: a local GitHub ----

func TestTeamsSsoGithub(t *testing.T) {
	c := item(t, "teams.sso-github")
	type ghGrant struct{ challenge, redirect string }
	var mu sync.Mutex
	grants := map[string]ghGrant{}
	tokens := map[string]bool{}
	email := fmt.Sprintf("octo-%d@gh.test", time.Now().UnixNano()%1_000_000)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /login/oauth/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("client_id") != "Iv1.parity" || q.Get("code_challenge_method") != "S256" || q.Get("state") == "" {
			http.Error(w, "bad authorize request: "+r.URL.RawQuery, http.StatusBadRequest)
			return
		}
		code := rand.Text()
		mu.Lock()
		grants[code] = ghGrant{challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri")}
		mu.Unlock()
		back, _ := url.Parse(q.Get("redirect_uri"))
		bq := back.Query()
		bq.Set("code", code)
		bq.Set("state", q.Get("state"))
		back.RawQuery = bq.Encode()
		http.Redirect(w, r, back.String(), http.StatusFound)
	})
	mux.HandleFunc("POST /login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		g, ok := grants[r.PostForm.Get("code")]
		delete(grants, r.PostForm.Get("code"))
		mu.Unlock()
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if !ok || r.PostForm.Get("client_id") != "Iv1.parity" || r.PostForm.Get("client_secret") != "gh-parity-secret" ||
			base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"error":"bad_verification_code"}`))
			return
		}
		tok := "ghu_" + rand.Text()
		mu.Lock()
		tokens[tok] = true
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": tok, "token_type": "bearer"})
	})
	api := func(path string, v any) {
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			ok := tokens[strings.TrimPrefix(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), "token ")]
			mu.Unlock()
			if !ok {
				http.Error(w, `{"message":"Bad credentials"}`, http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(v)
		})
	}
	api("/user", map[string]any{"id": 4242, "login": "octo-parity", "name": "Octo Parity", "avatar_url": "https://avatars.test/octo"})
	api("/user/emails", []map[string]any{{"email": email, "primary": true, "verified": true}})
	api("/user/orgs", []map[string]any{{"login": "acme"}})
	api("/user/teams", []map[string]any{{"slug": "platform", "organization": map[string]any{"login": "acme"}}})
	gh := serveParity(t, mux)

	var ci struct{ ID string }
	name := fmt.Sprintf("Parity GitHub %d", seq.Add(1))
	c.ok(t, "POST", "/v1/components", map[string]any{"component": "g/github", "name": name,
		"config": map[string]any{"apiUrl": gh, "webUrl": gh, "clientId": "Iv1.parity", "clientSecret": "gh-parity-secret"}}, &ci)
	t.Cleanup(func() { _ = c.call("DELETE", "/v1/components/"+ci.ID+"?confirm="+url.QueryEscape(name), nil, nil) })

	var pv struct{ ID, RedirectURI string }
	c.ok(t, "POST", "/v1/admin/sso/providers", map[string]any{"kind": "github", "name": "GitHub", "sourceInstanceId": ci.ID, "autoCreate": true, "enabled": true,
		"mappings": []map[string]string{{"group": "acme/platform", "scope": "instance", "role": "admin"}}}, &pv)
	t.Cleanup(func() { _ = c.call("DELETE", "/v1/admin/sso/providers/"+pv.ID, nil, nil) })
	if !strings.HasSuffix(pv.RedirectURI, "/v1/sso/github/callback") {
		t.Fatalf("GitHub's redirectUri %q is not the fixed /v1/sso/github/callback", pv.RedirectURI)
	}
	c.ok(t, "POST", "/v1/admin/sso/providers/"+pv.ID+"/test", nil, nil)

	b := newBrowser()
	if dest := b.signIn(t, c.base, pv.ID); dest != "/projects" {
		t.Fatalf("after Sign in with GitHub Kild sent the browser to %q, want /projects", dest)
	}
	bc := b.client(c.base)
	var me struct{ Email, Role string }
	bc.ok(t, "GET", "/v1/me", nil, &me)
	if me.Email != email || me.Role != "admin" {
		t.Fatalf("signed in with GitHub as %+v, want %s (the verified primary email) as admin (team acme/platform)", me, email)
	}
	var ids []struct{ ProviderID, Login string }
	bc.ok(t, "GET", "/v1/me/identities", nil, &ids)
	if !strings.Contains(toJSON(ids), pv.ID) {
		t.Fatalf("the GitHub identity is not linked to the account: %s", toJSON(ids))
	}
}

// ---- audit log ----

type auditEntry struct {
	ID, Action, ActorKind, ActorName, TargetKind, TargetID, TargetName, Hash, PrevHash string
	Seq                                                                                int64
}

func auditFind(t *testing.T, c *client, query, targetID string) (auditEntry, []auditEntry) {
	t.Helper()
	var page struct{ Items []auditEntry }
	c.ok(t, "GET", "/v1/audit?"+query, nil, &page)
	for _, e := range page.Items {
		if targetID == "" || e.TargetID == targetID {
			return e, page.Items
		}
	}
	return auditEntry{}, page.Items
}

func TestTeamsAuditLog(t *testing.T) {
	c := item(t, "teams.audit-log")
	p := newProject(t, c)

	// People: an invite made and revoked, a member added, an account deleted.
	var inv struct {
		Invite struct{ ID string }
	}
	c.ok(t, "POST", "/v1/invites", map[string]any{"projectId": p.ID, "projectRole": "viewer"}, &inv)
	c.ok(t, "DELETE", "/v1/invites/"+inv.Invite.ID, nil, nil)
	u := newTeamsUser(t, c, "audited")
	c.ok(t, "PUT", "/v1/projects/"+p.ID+"/members/"+u.ID, map[string]string{"role": "editor"}, nil)
	c.fails(t, 428, "", "DELETE", "/v1/team/users/"+u.ID, nil)
	c.ok(t, "DELETE", "/v1/team/users/"+u.ID+"?confirm="+url.QueryEscape(u.Email), nil, nil)

	for _, want := range []struct{ action, target string }{
		{"invite.created", inv.Invite.ID}, {"invite.revoked", inv.Invite.ID}, {"member.added", ""}, {"user.deleted", u.ID},
	} {
		e, items := auditFind(t, c, "action="+want.action, want.target)
		if e.ID == "" {
			t.Errorf("no %s entry for %q in the audit log (got %d entries for that action)", want.action, want.target, len(items))
			continue
		}
		if e.ActorKind != "user" || e.ActorName != "owner@parity.test" || e.Hash == "" {
			t.Errorf("%s entry: %+v (want the owner as actor and a hash)", want.action, e)
		}
	}
	if _, items := auditFind(t, c, "action=invite.*", ""); len(items) < 2 {
		t.Errorf("filtering by the prefix invite.* found %d entries, want at least 2", len(items))
	}

	// Tamper evidence.
	var v struct {
		OK      bool
		Checked int64
		Reason  string
	}
	c.ok(t, "GET", "/v1/audit/verify", nil, &v)
	if !v.OK || v.Checked == 0 {
		t.Errorf("the hash chain does not verify: %+v", v)
	}

	// Export: JSON Lines and CSV, itself audited.
	code, _, body, err := c.raw("GET", "/v1/audit/export?format=jsonl&action=invite.*", nil, "Accept: */*")
	if err != nil || code != 200 {
		t.Fatalf("export jsonl: %d %v %s", code, err, body)
	}
	lines := 0
	for sc := bufio.NewScanner(bytes.NewReader(body)); sc.Scan(); lines++ {
		var e auditEntry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil || !strings.HasPrefix(e.Action, "invite.") {
			t.Fatalf("export line %d is not an invite.* JSON entry: %q (%v)", lines+1, sc.Text(), err)
		}
	}
	if lines < 2 {
		t.Errorf("the jsonl export has %d lines, want at least 2", lines)
	}
	code, _, body, err = c.raw("GET", "/v1/audit/export?format=csv&action=invite.*", nil, "Accept: */*")
	if err != nil || code != 200 || !strings.Contains(strings.SplitN(string(body), "\n", 2)[0], "action") {
		t.Fatalf("export csv: %d %v, first line %q", code, err, strings.SplitN(string(body), "\n", 2)[0])
	}
	if e, _ := auditFind(t, c, "action=audit.exported", ""); e.ID == "" {
		t.Error("exporting the audit log was not itself audited (audit.exported)")
	}

	// Only admins read the whole log.
	plain := newTeamsUser(t, c, "nosy")
	denied(t, plain.c, "a plain user reading the audit log", "GET", "/v1/audit", nil)
	denied(t, plain.c, "a plain user verifying the audit log", "GET", "/v1/audit/verify", nil)

	// Deleting an environment is a dangerous action (it needs a typed confirmation), so it is audited too.
	var env struct{ ID, Name string }
	c.ok(t, "POST", "/v1/projects/"+p.ID+"/environments", map[string]string{"name": "doomed"}, &env)
	c.ok(t, "DELETE", "/v1/environments/"+env.ID+"?confirm=doomed", nil, nil)
	if e, _ := auditFind(t, c, "target="+env.ID, env.ID); e.ID == "" {
		t.Errorf("deleting environment %s (confirmed with its name) left no audit entry: dangerous actions must be recorded in core/audit", env.ID)
	}
}

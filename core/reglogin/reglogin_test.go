package reglogin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

// fakeHub is a registry with a token service, as GitHub's and Docker's are.
type fakeHub struct {
	*httptest.Server
	mu       sync.Mutex
	users    map[string]string // password → user
	noScope  string            // this password is right and may not read packages
	images   map[string]string // repo → the user who may read it; "" everybody
	open     bool              // asks nobody for a login
	redirect string            // where the token service sends its visitors
	seen     []string          // what came in as a password
	last     string            // the tag or digest asked for last
}

func newHub(t *testing.T) *fakeHub {
	h := &fakeHub{users: map[string]string{}, images: map[string]string{}}
	h.Server = httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(h.Close)
	return h
}

func (h *fakeHub) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if r.URL.Path == "/token" {
		_, pass, ok := r.BasicAuth()
		if r.Method == http.MethodPost {
			pass, ok = r.FormValue("refresh_token"), true
		}
		if h.redirect != "" {
			http.Redirect(w, r, h.redirect, http.StatusTemporaryRedirect)
			return
		}
		user := ""
		if ok {
			h.seen = append(h.seen, pass)
			if user = h.users[pass]; user == "" {
				if pass == h.noScope {
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`{"errors":[{"code":"DENIED","message":"permission_denied: The token provided does not match expected scopes."}]}`))
					return
				}
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"token": "for-" + user})
		return
	}
	who, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer for-")
	if !ok && !h.open {
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+h.URL+`/token",service="hub"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	repo, tag, found := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v2/"), "/manifests/")
	if !found {
		return // the root
	}
	h.last = tag
	reader, there := h.images[repo]
	switch {
	case !there && who != "":
		w.WriteHeader(http.StatusNotFound)
	case !there || reader != "" && reader != who:
		w.WriteHeader(http.StatusForbidden)
	default:
		w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
		w.Header().Set("Docker-Content-Digest", "sha256:"+strings.Repeat("a", 64))
	}
}

func (h *fakeHub) passwords() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.seen)
}

type fixture struct {
	*Service
	ctx          context.Context
	st           store.Store
	cfg          *config.Resolver
	hub, other   *fakeHub // ghcr.io, and docker.io with registry.example.com
	clock        atomic.Int64
	ws           string
	shop, secret string // two projects of one workspace
}

func newFixture(t *testing.T, file map[string]any) *fixture {
	t.Helper()
	f := &fixture{ctx: context.Background(), hub: newHub(t), other: newHub(t)}
	up := func(name, url string) any { return map[string]any{"name": name, "url": url, "enabled": true} }
	all := map[string]any{"registry.mirror.upstreams": []any{up("ghcr.io", f.hub.URL), up("docker.io", f.other.URL), up("registry.example.com", f.other.URL),
		up("123456789012.dkr.ecr.eu-central-1.amazonaws.com", f.other.URL)}}
	maps.Copy(all, file)
	dir := t.TempDir()
	master, _, _, err := secrets.LoadMasterKey(dir, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	keys, err := secrets.New(master)
	if err != nil {
		t.Fatal(err)
	}
	f.cfg = config.NewResolver(config.NewMemStore(), all)
	st, err := sqlite.Open(f.ctx, sqlite.Options{Path: filepath.Join(dir, "k.db"), Config: f.cfg, Secrets: keys})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f.st = st
	ws := &domain.Workspace{Name: "Team"}
	if err := st.CreateWorkspace(f.ctx, ws, ""); err != nil {
		t.Fatal(err)
	}
	f.ws = ws.ID
	for name, id := range map[string]*string{"shop": &f.shop, "secret": &f.secret} {
		p := &domain.Project{WorkspaceID: ws.ID, Name: name}
		if err := st.CreateProject(f.ctx, p); err != nil {
			t.Fatal(err)
		}
		*id = p.ID
	}
	f.clock.Store(time.Now().UnixNano())
	f.Service = New(Options{Store: st, Config: f.cfg, Registry: registry.Asker(f.cfg, nil), Now: func() time.Time { return time.Unix(0, f.clock.Load()) }})
	f.Registry = registry.Asker(f.cfg, f.Log)
	return f
}

func (f *fixture) later(d time.Duration) { f.clock.Add(int64(d)) }

func (f *fixture) add(t *testing.T, at Place, host, path, user, token string) *Login {
	t.Helper()
	l, err := f.Add(f.ctx, Entry{Place: at, Host: host, Path: path, Username: user, Token: token, SkipCheck: true})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// gets is the password an image is pulled with in a project, "" for none.
func (f *fixture) gets(t *testing.T, project, img string) string {
	t.Helper()
	a, err := f.For(f.ctx, project, img)
	if err != nil {
		t.Fatalf("%s: %v", img, err)
	}
	if a == nil {
		return ""
	}
	return a.Password
}

func code(err error) string {
	var p *Problem
	var c *CheckError
	switch {
	case errors.As(err, &c):
		return c.Result.Code
	case errors.As(err, &p):
		return p.Code
	case err != nil:
		return err.Error()
	}
	return ""
}

func TestHost(t *testing.T) {
	for in, want := range map[string]string{
		"ghcr.io": "ghcr.io ", "GHCR.io": "ghcr.io ", " https://ghcr.io/v2/ ": "ghcr.io ",
		"docker.io": "docker.io ", "index.docker.io": "docker.io ", "registry-1.docker.io": "docker.io ", "https://index.docker.io/v1/": "docker.io ", "registry.hub.docker.com": "docker.io ",
		"localhost:5000": "localhost:5000 ", "registry.example.com:5000": "registry.example.com:5000 ", "10.0.0.5:5000": "10.0.0.5:5000 ",
		"ghcr.io/acme/api:1": "ghcr.io acme/api:1", "https://hub.docker.com/r/acme/app": "docker.io acme/app", "hub.docker.com/_/nginx": "docker.io library/nginx", "ghcr.io.evil.example": "ghcr.io.evil.example ",
	} {
		h, p, err := Host(in)
		if got := h + " " + p; err != nil || got != want {
			t.Errorf("%q: %q %v, want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "https://", "me@ghcr.io", "ghcr.io@evil.example", "ghcr..io", "gh cr.io", "ghcr.io:port", "ghcr.io\nevil"} {
		if h, _, err := Host(in); err == nil {
			t.Errorf("%q was taken as %q", in, h)
		}
	}
}

// The nearest place wins, in it the longest path; a project's own login is
// never another project's, and a look-alike host gets nothing.
func TestWhichLogin(t *testing.T) {
	f := newFixture(t, nil)
	project, workspace := Place{"project", f.secret}, Place{"workspace", f.ws}
	f.add(t, Instance, "ghcr.io", "", "all", "instance")
	f.add(t, Instance, "ghcr.io", "acme", "acme", "instance-acme")
	f.add(t, Instance, "ghcr.io", "acme/private", "acme", "instance-private")
	f.add(t, project, "ghcr.io", "acme", "own", "project-acme")
	f.add(t, workspace, "docker.io", "", "team", "workspace-hub")
	f.add(t, Instance, "registry.example.com:5000", "", "port", "with-port")
	for _, c := range []struct{ project, img, want string }{
		{f.shop, "ghcr.io/else/x:1", "instance"},
		{f.shop, "ghcr.io/acme/x:1", "instance-acme"},
		{f.shop, "ghcr.io/acme", "instance-acme"},
		{f.shop, "ghcr.io/acme/private/x@sha256:" + strings.Repeat("0", 64), "instance-private"},
		{f.shop, "ghcr.io/acme-evil/x", "instance"}, // not under acme
		{f.secret, "ghcr.io/acme/private/x", "project-acme"},
		{f.secret, "ghcr.io/else/x", "instance"},
		{"", "ghcr.io/acme/x", "instance-acme"},
		{"prj_gone", "ghcr.io/acme/x", "instance-acme"},
		{f.shop, "nginx", "workspace-hub"},
		{f.shop, "docker.io/library/nginx:1", "workspace-hub"},
		{f.shop, "index.docker.io/acme/x", "workspace-hub"},
		{"", "nginx", ""},
		{f.shop, "registry.example.com:5000/x", "with-port"},
		{f.shop, "registry.example.com/x", ""},
		{f.shop, "registry.example.com:5001/x", ""},
		{f.shop, "ghcr.io.evil.example/acme/x", ""},
		{f.shop, "evil.example/ghcr.io/acme/x", ""},
		{f.shop, "GHCR.io/acme/x", "instance-acme"},
	} {
		if got := f.gets(t, c.project, c.img); got != c.want {
			t.Errorf("%s in %q: %q, want %q", c.img, c.project, got, c.want)
		}
	}
	if _, err := f.Add(f.ctx, Entry{Place: project, Host: "https://ghcr.io", Path: "acme", Username: "x", Token: "y", SkipCheck: true}); code(err) != "login_exists" {
		t.Errorf("a second login for the same images: %v", err)
	}
	// A Docker config has one login a host: the nearest, and there the widest.
	list, _, err := f.ForBuild(f.ctx, f.secret)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, a := range list {
		got[a.Host] = a.Password
	}
	if want := map[string]string{"ghcr.io": "project-acme", "docker.io": "workspace-hub", "registry.example.com:5000": "with-port"}; !maps.Equal(got, want) {
		t.Errorf("a build gets %v, want %v", got, want)
	}
	if list, _, _ := f.ForBuild(f.ctx, ""); len(list) != 2 || list[0].Password != "instance" {
		t.Errorf("a build of nobody gets %+v", list)
	}
}

func TestCheckSaysWhatIsWrong(t *testing.T) {
	f := newFixture(t, nil)
	f.hub.users["right"], f.hub.noScope = "octocat", "narrow"
	f.hub.images["acme/api"], f.hub.images["other/api"] = "octocat", "somebody"
	f.other.open = true
	for _, c := range []struct{ host, token, img, want string }{
		{"ghcr.io", "right", "", CodeOK},
		{"ghcr.io", "right", "ghcr.io/acme/api:1", CodeOK},
		{"ghcr.io", "wrong", "ghcr.io/acme/api:1", CodeWrongToken},
		{"ghcr.io", "narrow", "", CodeScope},
		{"ghcr.io", "right", "ghcr.io/acme/none:1", CodeNotFound},
		{"ghcr.io", "right", "ghcr.io/other/api:1", CodeNoAccess},
		{"ghcr.io", "right", "docker.io/other/api:1", CodeOK}, // an image of another registry says nothing
		{"registry.example.com", "any", "", CodeOpen},
		{"127.0.0.1:1", "any", "", CodeUnreachable},
	} {
		r, err := f.Check(f.ctx, Entry{Place: Instance, Host: c.host, Username: "octocat", Token: c.token, Image: c.img})
		if err != nil || r.Code != c.want || r.OK != (c.want == CodeOK || c.want == CodeOpen) || r.Title == "" || r.Message == "" {
			t.Errorf("%s with %s for %q: %+v %v, want %s", c.host, c.token, c.img, r, err, c.want)
		}
		if strings.Contains(r.Title+r.Message, c.token+" ") && c.token != "right" && c.token != "any" && c.token != "wrong" {
			t.Errorf("the answer repeats the token: %+v", r)
		}
	}
	pin := "sha256:" + strings.Repeat("b", 64)
	if _, err := f.Check(f.ctx, Entry{Place: Instance, Host: "ghcr.io", Username: "octocat", Token: "right", Image: "ghcr.io/acme/api:1@" + pin}); err != nil || f.hub.last != pin {
		t.Errorf("a pinned image was asked for as %q: %v", f.hub.last, err)
	}
	if r, err := f.Check(f.ctx, Entry{Place: Instance, Host: "10.255.255.1:5000", Username: "a", Token: "b"}); err != nil || r.Code != CodeUnreachable || !strings.Contains(r.Message, `{"name": "10.255.255.1", "url": "https://10.255.255.1:5000", "enabled": false}`) {
		t.Errorf("a private address: %+v %v", r, err)
	}
	for token, want := range map[string]string{"": "invalid", "github_pat_abc": "wrong_token_kind", "two\nlines": "invalid"} {
		if _, err := f.Check(f.ctx, Entry{Place: Instance, Host: "ghcr.io", Username: "octocat", Token: token}); code(err) != want {
			t.Errorf("token %q: %v, want %s", token, err, want)
		}
	}
	// Refused: not kept, unless that is what somebody wants. A missing image does not keep a login out.
	if _, err := f.Add(f.ctx, Entry{Place: Instance, Host: "ghcr.io", Username: "octocat", Token: "wrong"}); code(err) != CodeWrongToken {
		t.Errorf("a refused login: %v", err)
	}
	if p, _ := f.Picker(f.ctx); len(p.recs) != 0 {
		t.Error("a refused login was kept")
	}
	if l, err := f.Add(f.ctx, Entry{Place: Instance, Host: "ghcr.io", Username: "octocat", Token: "right", Image: "ghcr.io/acme/none:1"}); err != nil || l.Check == nil || l.Check.Code != CodeNotFound {
		t.Errorf("with a missing image: %+v %v", l, err)
	}
	// The list says what is true of the login, and names no image.
	if p, _ := f.Picker(f.ctx); len(p.recs) != 1 || !p.recs[0].Check.OK || strings.Contains(fmt.Sprint(*p.recs[0].Check), "acme") {
		t.Errorf("kept: %+v", p.recs)
	}
}

// A token service that sends its visitors elsewhere does not take the login with it.
func TestLoginStaysWithItsHost(t *testing.T) {
	f := newFixture(t, nil)
	f.hub.redirect = f.other.URL + "/token"
	r, err := f.Check(f.ctx, Entry{Place: Instance, Host: "ghcr.io", Username: "octocat", Token: "right"})
	if err != nil || r.OK {
		t.Errorf("a redirected token service: %+v %v", r, err)
	}
	if got := f.other.passwords(); len(got) != 0 {
		t.Errorf("another host got %v", got)
	}
}

func TestImportDockerConfig(t *testing.T) {
	f := newFixture(t, nil)
	f.hub.users["right"], f.other.users["identity"] = "octocat", "acr"
	b64 := func(v string) string { return base64.StdEncoding.EncodeToString([]byte(v)) }
	raw := fmt.Sprintf(`{"auths":{"ghcr.io":{"auth":%q},"https://index.docker.io/v1/":{"auth":%q},"registry.example.com":{"identitytoken":"identity"},"empty.example.com":{}}}`, b64("octocat:right"), b64("me:wrong"))
	if !IsDockerConfig(raw) || IsDockerConfig(`{"type":"service_account"}`) || IsDockerConfig("ghp_x") {
		t.Fatal("a Docker config is not told from other tokens")
	}
	at := Place{"project", f.shop}
	got, err := f.Import(f.ctx, at, raw, false)
	if err != nil || len(got.Added) != 3 {
		t.Fatalf("%+v %v", got, err)
	}
	for _, l := range got.Added {
		if want := l.Host != "docker.io"; l.Check == nil || l.Check.OK != want {
			t.Errorf("%s: %+v, want ok %v", l.Host, l.Check, want)
		}
	}
	if f.gets(t, f.shop, "ghcr.io/x/y") != "right" || f.gets(t, f.secret, "ghcr.io/x/y") != "" {
		t.Error("imported to the wrong place")
	}
	again, err := f.Import(f.ctx, at, strings.Replace(raw, b64("me:wrong"), b64("me:new"), 1), true)
	if err != nil || len(again.Added) != 0 || len(again.Kept) != 3 || !slices.Equal(again.Other, []string{"docker.io"}) {
		t.Errorf("a second time: %+v %v", again, err)
	}
	for _, raw := range []string{`{"auths":{}}`, `{"credsStore":"desktop"}`, `{"auths":`} {
		if _, err := f.Import(f.ctx, at, raw, false); code(err) != "invalid_docker_config" {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

// Rotation while a pull runs, and removal while a service sleeps.
func TestChangeAndRemove(t *testing.T) {
	f := newFixture(t, nil)
	f.hub.users["old-token-0123456789"], f.hub.users["new-token-0123456789"] = "octocat", "octocat"
	l, err := f.Add(f.ctx, Entry{Place: Instance, Host: "ghcr.io", Username: "octocat", Token: "old-token-0123456789"})
	if err != nil {
		t.Fatal(err)
	}
	running, _ := f.For(f.ctx, f.shop, "ghcr.io/acme/api")
	next := "new-token-0123456789"
	if _, err := f.Edit(f.ctx, l.ID, Change{Token: &next}); err != nil {
		t.Fatal(err)
	}
	if running.Password != "old-token-0123456789" || f.gets(t, f.shop, "ghcr.io/acme/api") != next {
		t.Error("the running pull changed, or the next one did not")
	}
	bad := "bad"
	if _, err := f.Edit(f.ctx, l.ID, Change{Token: &bad}); code(err) != CodeWrongToken || f.gets(t, f.shop, "ghcr.io/acme/api") != next {
		t.Errorf("a refused token replaced the one that works: %v", err)
	}

	// At rest it is sealed, and bound to its record.
	recs, err := f.st.ListRecords(f.ctx, store.RecordFilter{Kind: kind}, store.Page{})
	if err != nil || len(recs.Items) != 1 || strings.Contains(string(recs.Items[0].Data), "0123456789") {
		t.Fatalf("the token is readable at rest: %s %v", recs.Items[0].Data, err)
	}
	r, _ := f.get(f.ctx, f.st, l.ID)
	r.ID = "rlg_other"
	if _, err := f.unseal(f.ctx, r); code(err) != "login_unreadable" {
		t.Errorf("a secret opens in another record: %v", err)
	}
	out, _ := json.Marshal(l)
	if strings.Contains(string(out), "old-token") {
		t.Errorf("the API shows the token: %s", out)
	}

	// Two people change it at once: the second is told.
	r, _ = f.get(f.ctx, f.st, l.ID)
	if _, err := f.put(f.ctx, l.ID, r.UpdatedAt.Add(-time.Second), r.Login, secret{Token: "x"}); code(err) != "login_changed" {
		t.Errorf("a change over another: %v", err)
	}

	if _, err := f.Remove(f.ctx, l.ID); err != nil || f.gets(t, f.shop, "ghcr.io/acme/api") != "" {
		t.Errorf("after removing it: %v", err)
	}
	if _, err := f.Edit(f.ctx, l.ID, Change{Token: &next}); code(err) != "not_found" {
		t.Errorf("a removed login: %v", err)
	}
}

func TestLimit(t *testing.T) {
	f := newFixture(t, map[string]any{"registry.login.max": 1})
	f.add(t, Instance, "ghcr.io", "", "a", "b")
	if _, err := f.Add(f.ctx, Entry{Place: Instance, Host: "docker.io", Username: "a", Token: "b", SkipCheck: true}); code(err) != "quota" {
		t.Errorf("over the limit: %v", err)
	}
	f.add(t, Place{"project", f.shop}, "docker.io", "", "a", "b")
	if got, err := f.Import(f.ctx, Place{"project", f.secret}, `{"auths":{"a.example":{"username":"a","password":"b"},"b.example":{"username":"a","password":"b"}}}`, true); code(err) != "quota" || len(got.Added) != 0 {
		t.Errorf("a file over the limit: %+v %v", got, err)
	}
}

// A project's token is sealed with the project's key and goes with the project.
func TestForget(t *testing.T) {
	f := newFixture(t, nil)
	own := f.add(t, Place{"project", f.shop}, "ghcr.io", "", "a", "mine")
	f.add(t, Place{"project", f.secret}, "ghcr.io", "", "a", "theirs")
	if err := f.st.DeleteProject(f.ctx, f.shop); err != nil {
		t.Fatal(err)
	}
	if r, err := f.get(f.ctx, f.st, own.ID); err != nil {
		t.Fatal(err)
	} else if _, err := f.unseal(f.ctx, r); err == nil {
		t.Error("a deleted project's token can still be read")
	}
	if err := f.Forget(f.ctx, Place{"project", f.shop}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Get(f.ctx, own.ID); code(err) != "not_found" || f.gets(t, f.secret, "ghcr.io/x/y") != "theirs" {
		t.Errorf("after forgetting: %v", err)
	}
}

// Kild's GitHub App is tried once and its refusal remembered; it is used from
// the day GitHub's registry takes it, and never for a project that may not.
func TestGitHubApp(t *testing.T) {
	f := newFixture(t, nil)
	f.hub.images["acme/api"] = "app"
	asked := 0
	f.App = func(_ context.Context, project, host, owner string) (registry.Login, time.Time, error) {
		if project == f.secret {
			return registry.Login{}, time.Time{}, nil
		}
		asked++
		if host != "ghcr.io" || owner != "acme" {
			t.Errorf("asked for %s of %s", owner, host)
		}
		return registry.Login{Username: "x-access-token", Password: "ghs_app"}, f.Now().Add(time.Hour), nil
	}
	for range 3 {
		if got := f.gets(t, f.shop, "ghcr.io/acme/api:1"); got != "" {
			t.Fatalf("a refused App is used: %s", got)
		}
	}
	if asked != 1 || !strings.Contains(f.AppNote(), "does not take") {
		t.Errorf("asked %d times, note %q", asked, f.AppNote())
	}
	f.hub.images["acme/open"] = ""
	f.apps.note = ""
	if f.gets(t, f.shop, "ghcr.io/acme/open:1"); f.AppNote() != "" {
		t.Errorf("a public image says about the App: %q", f.AppNote())
	}
	asked = 1
	f.hub.mu.Lock()
	f.hub.users["ghs_app"] = "app" // the day GitHub allows it
	f.hub.mu.Unlock()
	f.later(25 * time.Hour)
	if got := f.gets(t, f.shop, "ghcr.io/acme/api:1"); got != "ghs_app" || asked != 2 {
		t.Errorf("after a day: %q, asked %d times", got, asked)
	}
	if got := f.gets(t, f.secret, "ghcr.io/acme/api:1"); got != "" {
		t.Errorf("a project without the App got %q", got)
	}
	if got := f.gets(t, "", "ghcr.io/acme/api:1"); got != "" {
		t.Errorf("nobody's pull got %q", got)
	}
	f.add(t, Instance, "ghcr.io", "", "me", "mine")
	if got := f.gets(t, f.shop, "ghcr.io/acme/api:1"); got != "mine" {
		t.Errorf("a login of the list comes first: %q", got)
	}
}

func TestECR(t *testing.T) {
	f := newFixture(t, nil)
	const host = "123456789012.dkr.ecr.eu-central-1.amazonaws.com"
	n, refuse := 0, ""
	aws := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a := r.Header.Get("Authorization"); !strings.HasPrefix(a, "AWS4-HMAC-SHA256 Credential=AKIAEXAMPLE/") || !strings.Contains(a, "/eu-central-1/ecr/aws4_request") {
			t.Errorf("signed %q", a)
		}
		if refuse != "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `{"__type":%q}`, refuse)
			return
		}
		n++
		_, _ = fmt.Fprintf(w, `{"authorizationData":[{"authorizationToken":%q,"expiresAt":%d}]}`, base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "AWS:made-%d", n)), f.Now().Add(12*time.Hour).Unix())
	}))
	defer aws.Close()
	was := ecrEndpoint
	ecrEndpoint = func(string, string) string { return aws.URL + "/" }
	defer func() { ecrEndpoint = was }()
	f.other.users["made-1"] = "AWS"

	l, err := f.Add(f.ctx, Entry{Place: Instance, Host: host, Username: "AKIAEXAMPLE", Token: "secret-access-key-0123"})
	if err != nil || l.Kind != KindAWS || !l.Check.OK {
		t.Fatalf("%+v %v", l, err)
	}
	a, b := f.gets(t, f.shop, host+"/api:1"), f.gets(t, f.shop, host+"/api:2")
	if a != b || !strings.HasPrefix(a, "made-") {
		t.Errorf("%q, then %q: one login is enough for 12 hours", a, b)
	}
	f.later(11*time.Hour + 50*time.Minute)
	if c := f.gets(t, f.shop, host+"/api:1"); c == a {
		t.Error("a login that is about to end was used")
	}
	if got := f.other.passwords(); slices.Contains(got, "secret-access-key-0123") {
		t.Error("the registry got the access key itself")
	}
	f.later(12 * time.Hour)
	for kind, want := range map[string]string{"com.amazon#AccessDeniedException": "may not get a login", "UnrecognizedClientException": "refused this access key"} {
		refuse = kind
		if _, err := f.For(f.ctx, f.shop, host+"/api:1"); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "secret-access") {
			t.Errorf("%s: %v", kind, err)
		}
	}
	// AWS is down: only the first pull waits for it, and a person who checks asks it anew.
	refuse = "ThrottlingException"
	asks := func() (err error) { _, err = f.For(f.ctx, f.shop, host+"/api:1"); return err }
	if err := asks(); err == nil || !strings.Contains(err.Error(), "AWS is busy") {
		t.Errorf("AWS is down: %v", err)
	}
	refuse = ""
	if err := asks(); err == nil {
		t.Error("the next pull waited for AWS again")
	}
	f.later(2 * time.Minute)
	if err := asks(); err != nil {
		t.Errorf("AWS is back: %v", err)
	}
	refuse = "UnrecognizedClientException"
	if res, err := f.CheckSaved(f.ctx, l.ID, ""); err != nil || res.OK {
		t.Errorf("the key was turned off, and its check says %+v (%v)", res, err)
	}
	// What a person copied from aws ecr get-login-password is a plain login.
	refuse = ""
	if l := f.add(t, Place{"project", f.shop}, host, "", "AWS", "short-lived"); l.Kind != KindToken {
		t.Errorf("a ready login is of the kind %s", l.Kind)
	}
}

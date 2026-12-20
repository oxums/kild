package api_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/plugins/source/github"
)

// ghFake is the slice of GitHub the Sources flow touches: the manifest
// conversion, the App and its installations, installation tokens and
// repositories, user sign-in, and what a deploy's clone needs.
type ghFake struct {
	srv *httptest.Server
	pem string

	mu       sync.Mutex
	insts    []map[string]any
	repos    map[int64][]map[string]any // installation id → repositories
	tokens   map[string]int64           // installation token → installation
	scoped   [][]string                 // repositories of each scoped token minted
	userCode string
	hook     map[string]any // the App's webhook configuration (GET/PATCH /app/hook/config)
}

func newGHFake(t *testing.T) *ghFake {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &ghFake{pem: string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})),
		tokens: map[string]int64{}, userCode: "user-code"}
	day := func(n int) string {
		return time.Now().Add(-time.Duration(n) * 24 * time.Hour).UTC().Format(time.RFC3339)
	}
	repo := func(id int64, owner, name, avatar string, private bool, pushed string) map[string]any {
		return map[string]any{"id": id, "name": name, "full_name": owner + "/" + name, "owner": map[string]any{"login": owner, "avatar_url": avatar},
			"description": "The " + name + " service", "default_branch": "main", "private": private, "pushed_at": pushed}
	}
	f.insts = []map[string]any{
		{"id": 1, "account": map[string]any{"login": "acme", "type": "Organization", "avatar_url": "https://avatars.test/acme"}, "repository_selection": "all", "suspended_at": nil},
		{"id": 2, "account": map[string]any{"login": "octo", "type": "User", "avatar_url": "https://avatars.test/octo"}, "repository_selection": "selected", "suspended_at": nil},
	}
	f.repos = map[int64][]map[string]any{
		1: {repo(11, "acme", "web", "https://avatars.test/acme", false, day(3)), repo(12, "acme", "api", "https://avatars.test/acme", true, day(1))},
		2: {repo(21, "octo", "blog", "https://avatars.test/octo", false, day(10))},
	}
	mux := http.NewServeMux()
	js := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	h := func(pattern string, fn func(w http.ResponseWriter, r *http.Request)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			defer f.mu.Unlock()
			fn(w, r)
		})
	}
	tokenInst := func(r *http.Request) int64 {
		return f.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	}
	h("POST /api/v3/app-manifests/{code}/conversions", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("code") != "good-code" {
			js(w, 404, map[string]any{"message": "Not Found"})
			return
		}
		js(w, 201, map[string]any{"id": 777, "slug": "kild-test", "name": "Kild test", "client_id": "Iv1.abc", "client_secret": "cs",
			"webhook_secret": "whs", "pem": f.pem, "html_url": f.srv.URL + "/apps/kild-test", "owner": map[string]any{"login": "acme"}})
	})
	h("GET /api/v3/app", func(w http.ResponseWriter, r *http.Request) {
		js(w, 200, map[string]any{"name": "Kild test", "slug": "kild-test", "html_url": f.srv.URL + "/apps/kild-test",
			"owner": map[string]any{"login": "acme", "type": "Organization"}})
	})
	h("GET /api/v3/app/installations", func(w http.ResponseWriter, r *http.Request) { js(w, 200, f.insts) })
	h("GET /api/v3/app/hook/config", func(w http.ResponseWriter, r *http.Request) { js(w, 200, f.hook) })
	h("PATCH /api/v3/app/hook/config", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&f.hook)
		js(w, 200, f.hook)
	})
	h("POST /api/v3/app/installations/{id}/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		var id int64
		_, _ = fmt.Sscan(r.PathValue("id"), &id)
		var body struct {
			Repositories []string `json:"repositories"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(body.Repositories) > 0 {
			f.scoped = append(f.scoped, body.Repositories)
		}
		tok := fmt.Sprintf("ghs_%d_%d", id, len(f.tokens))
		f.tokens[tok] = id
		js(w, 201, map[string]any{"token": tok, "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
	})
	h("GET /api/v3/installation/repositories", func(w http.ResponseWriter, r *http.Request) {
		list := f.repos[tokenInst(r)]
		if r.URL.Query().Get("per_page") == "1" && len(list) > 1 {
			js(w, 200, map[string]any{"total_count": len(list), "repositories": list[:1]})
			return
		}
		js(w, 200, map[string]any{"total_count": len(list), "repositories": list})
	})
	find := func(full string) (int64, map[string]any) {
		for inst, list := range f.repos {
			for _, rp := range list {
				if rp["full_name"] == full {
					return inst, rp
				}
			}
		}
		return 0, nil
	}
	h("GET /api/v3/repos/{o}/{r}/installation", func(w http.ResponseWriter, r *http.Request) {
		if inst, _ := find(r.PathValue("o") + "/" + r.PathValue("r")); inst != 0 {
			js(w, 200, map[string]any{"id": inst})
			return
		}
		js(w, 404, map[string]any{"message": "Not Found"})
	})
	h("GET /api/v3/repos/{o}/{r}", func(w http.ResponseWriter, r *http.Request) {
		if _, rp := find(r.PathValue("o") + "/" + r.PathValue("r")); rp != nil {
			js(w, 200, rp)
			return
		}
		js(w, 404, map[string]any{"message": "Not Found"})
	})
	h("GET /api/v3/repos/{o}/{r}/git/ref/{ref...}", func(w http.ResponseWriter, r *http.Request) {
		js(w, 200, map[string]any{"ref": "refs/" + r.PathValue("ref"), "object": map[string]any{"sha": "aaaa000000000000000000000000000000000001", "type": "commit"}})
	})
	h("POST /login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch {
		case r.Form.Get("client_id") != "Iv1.abc" || r.Form.Get("client_secret") != "cs":
			js(w, 200, map[string]any{"error": "incorrect_client_credentials"})
		case r.Form.Get("code") == "mismatch":
			js(w, 200, map[string]any{"error": "redirect_uri_mismatch"})
		case r.Form.Get("code") != f.userCode:
			js(w, 200, map[string]any{"error": "bad_verification_code"})
		default:
			js(w, 200, map[string]any{"access_token": "ghu_user", "token_type": "bearer"})
		}
	})
	user := func(fn func(w http.ResponseWriter, r *http.Request)) func(w http.ResponseWriter, r *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer ghu_user" {
				js(w, 401, map[string]any{"message": "Bad credentials"})
				return
			}
			fn(w, r)
		}
	}
	h("GET /api/v3/user", user(func(w http.ResponseWriter, r *http.Request) {
		js(w, 200, map[string]any{"id": 9, "login": "octo", "name": "Octo Cat", "avatar_url": "https://avatars.test/octo"})
	}))
	h("GET /api/v3/user/installations", user(func(w http.ResponseWriter, r *http.Request) {
		js(w, 200, map[string]any{"total_count": 1, "installations": f.insts[1:2]})
	}))
	h("GET /api/v3/user/installations/{id}/repositories", user(func(w http.ResponseWriter, r *http.Request) {
		js(w, 200, map[string]any{"total_count": 1, "repositories": f.repos[2]})
	}))
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// noFollow is a browser that stops at redirects, sharing c's cookies.
func (c *client) noFollow() *http.Client {
	return &http.Client{Jar: c.hc.Jar, Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (c *client) location(rawURL string) (int, string) {
	c.h.t.Helper()
	res, err := c.noFollow().Get(rawURL)
	if err != nil {
		c.h.t.Fatal(err)
	}
	_ = res.Body.Close()
	return res.StatusCode, res.Header.Get("Location")
}

type ghSources struct {
	CanManage, CanUse, WebhooksReachable bool
	Share, ConnectURL                    string
	Apps                                 []struct {
		InstanceID, Name, Problem, AppName, Slug, Owner, InstallURL, SettingsURL string
		Running                                                                  bool
		RepoCount                                                                int
		Installations                                                            []struct {
			ID                                        int64
			Account, AccountType, RepositorySelection string
			RepoCount                                 int
			Suspended                                 bool
		}
	}
	Account *struct {
		Login, ProviderID string
		HasToken          bool
	}
}

type ghRepos struct {
	Items []struct {
		FullName, Owner, OwnerAvatarURL, DefaultBranch string
		Private, Yours                                 bool
		InstallationID                                 int64
	}
	Problems []string
}

func names(r ghRepos) []string {
	var out []string
	for _, it := range r.Items {
		out = append(out, it.FullName)
	}
	return out
}

func TestGitHubSourcesEndToEnd(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	gh := newGHFake(t)
	owner := h.setupOwner()
	member := h.user(owner, "bea@example.com", "user")

	// A g/github instance with no App id or key (added from the catalog) isn't an App: the button still shows, and creating fills it in.
	blank, err := h.host.Create(context.Background(), component.CreateRequest{ID: domain.NewID(domain.PrefixComponent), Component: github.ID, Name: "github", Config: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}

	// Nothing yet: admins see the button, members cannot list.
	var src ghSources
	owner.ok("GET", "/v1/sources/github", nil, &src)
	if !src.CanManage || len(src.Apps) != 0 || src.WebhooksReachable || src.Share != "members" {
		t.Fatalf("empty sources %+v", src)
	}
	member.ok("GET", "/v1/sources/github", nil, &src)
	if src.CanManage {
		t.Fatal("a member may manage GitHub Apps")
	}
	member.fails(404, "no_github_app", "GET", "/v1/sources/github/repositories", nil)
	member.fails(403, "", "GET", "/v1/sources/github/manifest", nil)

	// One click: the manifest form, GitHub's redirect, the install page.
	var m struct {
		PostURL, Manifest, State string
		WebhooksReachable        bool
	}
	owner.ok("GET", "/v1/sources/github/manifest?webUrl="+url.QueryEscape(gh.srv.URL), nil, &m)
	if !strings.HasPrefix(m.PostURL, gh.srv.URL+"/settings/apps/new?state=") || m.WebhooksReachable {
		t.Fatalf("manifest %+v", m)
	}
	var manifest map[string]any
	if err := json.Unmarshal([]byte(m.Manifest), &manifest); err != nil {
		t.Fatal(err)
	}
	if cb, _ := manifest["callback_urls"].([]any); len(cb) != 1 || !strings.HasSuffix(cb[0].(string), "/v1/sso/github/callback") {
		t.Fatalf("manifest callback_urls %v", manifest["callback_urls"])
	}
	if !strings.HasSuffix(manifest["setup_url"].(string), "/settings?section=sources.github") || manifest["hook_attributes"] != nil {
		t.Fatalf("manifest setup_url/hook %v %v", manifest["setup_url"], manifest["hook_attributes"])
	}
	// GitHub's redirect landing at another address (the callback address) with no session there goes back to where the admin started, state kept.
	bounce, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/v1/sources/github/callback?code=good-code&state="+m.State, nil)
	bounce.Host = "kild.tunnel.test"
	res, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(bounce)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if loc := res.Header.Get("Location"); res.StatusCode != 302 || loc != h.srv.URL+"/v1/sources/github/callback?code=good-code&state="+m.State {
		t.Fatalf("bounce %d %q", res.StatusCode, loc)
	}
	// Chosen addresses for one App: GitHub comes back to the callback address, webhooks go to the webhook address.
	var m2 struct {
		Manifest string
		URLs     struct{ CallbackURLs []string }
	}
	owner.ok("GET", "/v1/sources/github/manifest?callbackUrl="+url.QueryEscape("https://kild.tunnel.test/")+"&webhookUrl="+url.QueryEscape("https://hooks.example.test"), nil, &m2)
	var man2 map[string]any
	if err := json.Unmarshal([]byte(m2.Manifest), &man2); err != nil {
		t.Fatal(err)
	}
	hook, _ := man2["hook_attributes"].(map[string]any)
	setup, _ := man2["setup_url"].(string)
	if man2["redirect_url"] != "https://kild.tunnel.test/v1/sources/github/callback" || man2["url"] != "https://kild.tunnel.test" ||
		!strings.HasPrefix(setup, "https://kild.tunnel.test/settings") || hook["url"] != "https://hooks.example.test/webhooks/github" ||
		len(m2.URLs.CallbackURLs) != 2 || m2.URLs.CallbackURLs[0] != "https://kild.tunnel.test/v1/sso/github/callback" {
		t.Fatalf("manifest with chosen addresses %s %+v", m2.Manifest, m2.URLs)
	}
	owner.fails(422, "bad_address", "GET", "/v1/sources/github/manifest?webhookUrl="+url.QueryEscape("http://hooks.example.test"), nil)
	owner.fails(422, "bad_address", "GET", "/v1/sources/github/urls?callbackUrl=kild.example.test", nil)
	member.fails(403, "", "GET", "/v1/sources/github/urls", nil)
	owner.ok("PUT", "/v1/config/instance/build.callback_url", map[string]any{"value": "http://localhost:8080"}, nil) // http on a local address: for testing
	owner.ok("DELETE", "/v1/config/instance/build.callback_url", nil, nil)
	if code, loc := owner.location(h.srv.URL + "/v1/sources/github/callback?code=good-code&state=" + m.State); code != 302 || loc != gh.srv.URL+"/apps/kild-test/installations/new" {
		t.Fatalf("callback %d %q", code, loc)
	}
	for deadline := time.Now().Add(10 * time.Second); ; {
		src = ghSources{} // omitempty fields would keep an earlier poll's values
		owner.ok("GET", "/v1/sources/github", nil, &src)
		if len(src.Apps) == 1 && src.Apps[0].Running && src.Apps[0].Slug != "" && src.Apps[0].Problem == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("app never came up: %+v", src)
		}
		time.Sleep(50 * time.Millisecond)
	}
	app := src.Apps[0]
	if app.InstanceID != blank.ID {
		t.Fatalf("the App went to %s, not the blank instance %s", app.InstanceID, blank.ID)
	}

	// Update URLs on an existing App: the webhook through GitHub's API, the rest listed to paste on its settings page.
	var hv struct {
		Current struct {
			URL, HomepageURL, SettingsURL string
			Events                        []string
		}
		Want struct {
			WebhookURL, SetupURL string
			CallbackURLs         []string
		}
		WebhookDiffers, HomepageDiffers, NoEvents bool
	}
	owner.fails(409, "webhook_unreachable", "POST", "/v1/sources/github/"+app.InstanceID+"/urls", map[string]any{})
	owner.fails(404, "no_github_app", "GET", "/v1/sources/github/g-nope/urls", nil)
	member.fails(403, "", "POST", "/v1/sources/github/"+app.InstanceID+"/urls", map[string]any{"webhookUrl": "https://hooks.example.test"})
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "build.webhook_url", "https://hooks.example.test", ""); err != nil {
		t.Fatal(err)
	}
	owner.ok("GET", "/v1/sources/github/"+app.InstanceID+"/urls", nil, &hv)
	if !hv.WebhookDiffers || !hv.NoEvents || hv.Want.WebhookURL != "https://hooks.example.test/webhooks/"+app.InstanceID {
		t.Fatalf("before update %+v", hv)
	}
	owner.ok("POST", "/v1/sources/github/"+app.InstanceID+"/urls", map[string]any{}, &hv)
	gh.mu.Lock()
	got := fmt.Sprint(gh.hook["url"], " ", gh.hook["content_type"])
	gh.mu.Unlock()
	if hv.WebhookDiffers || hv.Current.URL != hv.Want.WebhookURL || got != hv.Want.WebhookURL+" json" {
		t.Fatalf("after update %+v, GitHub has %s", hv, got)
	}
	owner.fails(422, "invalid", "PUT", "/v1/config/instance/build.callback_url", map[string]any{"value": "http://kild.example.test"})
	if err := h.cfg.Reset(config.Ref{Scope: config.ScopeInstance}, "build.webhook_url"); err != nil {
		t.Fatal(err)
	}
	// Creating the App also created its GitHub provider with sign-in off (account linking only), once.
	var pvs []struct {
		ID, Kind, SourceInstanceID string
		Enabled                    bool
	}
	owner.ok("GET", "/v1/admin/sso/providers", nil, &pvs)
	if len(pvs) != 1 || pvs[0].Kind != "github" || pvs[0].SourceInstanceID != app.InstanceID || pvs[0].Enabled {
		t.Fatalf("providers after the manifest callback %+v", pvs)
	}
	if !strings.Contains(src.ConnectURL, "/v1/sso/"+pvs[0].ID+"/start?") || !strings.Contains(src.ConnectURL, "link=true") {
		t.Fatalf("connectUrl %q", src.ConnectURL)
	}
	if app.Problem != "" || app.Owner != "acme" || app.RepoCount != 3 || len(app.Installations) != 2 ||
		app.InstallURL != gh.srv.URL+"/apps/kild-test/installations/new" || app.SettingsURL != gh.srv.URL+"/organizations/acme/settings/apps/kild-test" {
		t.Fatalf("app %+v", app)
	}
	if i := app.Installations[0]; i.Account != "acme" || i.AccountType != "Organization" || i.RepoCount != 2 || i.RepositorySelection != "all" {
		t.Fatalf("installation %+v", i)
	}

	// Everyone lists every repository, most recently pushed first.
	var repos ghRepos
	member.ok("GET", "/v1/sources/github/repositories", nil, &repos)
	if got := names(repos); !slices.Equal(got, []string{"acme/api", "acme/web", "octo/blog"}) || !repos.Items[0].Private || repos.Items[0].OwnerAvatarURL == "" {
		t.Fatalf("repos %v %+v", got, repos)
	}
	member.ok("GET", "/v1/sources/github/repositories?q=BLOG", nil, &repos)
	if got := names(repos); !slices.Equal(got, []string{"octo/blog"}) {
		t.Fatalf("search %v", got)
	}

	// Someone installs the App on their own account: cached until refreshed.
	gh.mu.Lock()
	gh.insts = append(gh.insts, map[string]any{"id": 3, "account": map[string]any{"login": "bea", "type": "User"}, "repository_selection": "selected"})
	gh.repos[3] = []map[string]any{{"id": 31, "name": "notes", "full_name": "bea/notes", "owner": map[string]any{"login": "bea"}, "default_branch": "trunk",
		"pushed_at": time.Now().UTC().Format(time.RFC3339)}}
	gh.mu.Unlock()
	member.ok("GET", "/v1/sources/github/repositories", nil, &repos)
	if len(repos.Items) != 3 {
		t.Fatalf("cache skipped: %v", names(repos))
	}
	member.ok("GET", "/v1/sources/github/repositories?refresh=true", nil, &repos)
	if got := names(repos); len(got) != 4 || got[0] != "bea/notes" || repos.Items[0].DefaultBranch != "trunk" || repos.Items[0].InstallationID != 3 {
		t.Fatalf("after install %v", got)
	}

	// A suspended installation: its repositories hide, with why.
	gh.mu.Lock()
	gh.insts[2]["suspended_at"] = time.Now().UTC().Format(time.RFC3339)
	gh.mu.Unlock()
	member.ok("GET", "/v1/sources/github/repositories?refresh=true", nil, &repos)
	if len(repos.Items) != 3 || len(repos.Problems) != 1 || !strings.Contains(repos.Problems[0], "suspended") {
		t.Fatalf("suspended: %v %v", names(repos), repos.Problems)
	}
	owner.ok("GET", "/v1/sources/github", nil, &src)
	if is := src.Apps[0].Installations; len(is) != 3 || !is[2].Suspended || src.Apps[0].RepoCount != 3 {
		t.Fatalf("suspended installation %+v", src.Apps[0])
	}

	// sources.github.share: admins only, then component grants.
	inst := config.Ref{Scope: config.ScopeInstance}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(h.cfg.Set(inst, "sources.github.share", "admins", ""))
	member.fails(403, "source_not_shared", "GET", "/v1/sources/github/repositories", nil)
	owner.ok("GET", "/v1/sources/github/repositories", nil, &repos)
	member.ok("GET", "/v1/sources/github", nil, &src)
	if src.CanUse {
		t.Fatal("canUse with share=admins")
	}
	must(h.cfg.Set(inst, "sources.github.share", "grants", ""))
	member.ok("GET", "/v1/sources/github/repositories", nil, &repos) // no grants: everyone
	ctx := store.WithActor(t.Context(), "system")
	must(h.st.PutComponentGrant(ctx, &domain.ComponentGrant{InstanceID: app.InstanceID, SubjectKind: domain.GrantUser, SubjectID: "usr_nobody"}))
	member.fails(403, "source_not_shared", "GET", "/v1/sources/github/repositories", nil)
	p := owner.project("shop")
	must(h.st.PutComponentGrant(ctx, &domain.ComponentGrant{InstanceID: app.InstanceID, SubjectKind: domain.GrantProject, SubjectID: p.Project.ID}))
	owner.ok("GET", "/v1/sources/github/repositories?projectId="+p.Project.ID, nil, &repos)
	member.fails(403, "source_not_shared", "GET", "/v1/sources/github/repositories", nil) // not a member of the granted project

	// Pasting a repository the App reaches is refused the same way (ops_envs_sources.go); a public one no App reaches is not.
	var bea struct{ User struct{ ID string } }
	member.ok("GET", "/v1/session", nil, &bea)
	must(h.st.PutMembership(ctx, &domain.Membership{Scope: domain.MemberOfProject, ScopeID: p.Project.ID, UserID: bea.User.ID, Role: string(domain.ProjectEditor)}))
	must(h.st.DeleteComponentGrant(ctx, &domain.ComponentGrant{InstanceID: app.InstanceID, SubjectKind: domain.GrantProject, SubjectID: p.Project.ID})) // only usr_nobody is granted now
	paste := func(repo string) map[string]any {
		return map[string]any{"op": "create", "input": map[string]any{"name": "pasted", "kind": "service",
			"source": map[string]string{"repo": repo, "branch": "main"}, "position": map[string]float64{"x": 0, "y": 0}}}
	}
	refused := member.fails(403, "source_not_shared", "POST", "/v1/environments/"+p.Environment.ID+"/changeset/changes", paste("https://github.com/acme/web"))
	if !strings.Contains(refused.Detail, "acme/web") || !strings.Contains(refused.Detail, "sources.github.share") {
		t.Fatalf("refusal must name the repository and the setting: %q", refused.Detail)
	}
	member.ok("POST", "/v1/environments/"+p.Environment.ID+"/changeset/changes", paste("github.com/someone/public-site"), nil)
	member.ok("DELETE", "/v1/environments/"+p.Environment.ID+"/changeset", nil, nil)
	must(h.cfg.Set(inst, "sources.github.share", "members", ""))

	// Connect your GitHub account: single sign-on's link flow with the same App (core/sso); its kept token lists yours first.
	member.ok("GET", "/v1/sources/github", nil, &src)
	if src.Account != nil {
		t.Fatalf("not connected yet: %+v", src.Account)
	}
	code, loc := member.location(h.srv.URL + src.ConnectURL)
	u, err := url.Parse(loc)
	must(err)
	if code != 302 || u.Scheme+"://"+u.Host+u.Path != gh.srv.URL+"/login/oauth/authorize" || u.Query().Get("client_id") != "Iv1.abc" ||
		!strings.HasSuffix(u.Query().Get("redirect_uri"), "/v1/sso/github/callback") {
		t.Fatalf("connect %q: %d %q", src.ConnectURL, code, loc)
	}
	if code, loc := member.location(h.srv.URL + "/v1/sso/github/callback?code=user-code&state=" + url.QueryEscape(u.Query().Get("state"))); code != 302 || strings.Contains(loc, "sso_error") {
		t.Fatalf("callback %d %q", code, loc)
	}
	member.ok("GET", "/v1/sources/github", nil, &src)
	if src.Account == nil || src.Account.Login != "octo" || !src.Account.HasToken {
		t.Fatalf("account %+v", src.Account)
	}
	member.ok("GET", "/v1/sources/github/repositories", nil, &repos)
	if repos.Items[0].FullName != "octo/blog" || !repos.Items[0].Yours || repos.Items[1].Yours {
		t.Fatalf("yours first: %v", names(repos))
	}
	member.ok("DELETE", "/v1/me/identities/"+src.Account.ProviderID, nil, nil)
	member.ok("GET", "/v1/sources/github", nil, &src)
	if src.Account != nil {
		t.Fatal("still connected after unlinking")
	}

	// Pick → deploy: the picked repository builds with a token scoped to it.
	var cs changeset
	owner.ok("POST", "/v1/environments/"+p.Environment.ID+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{
		"name": "web", "kind": "service", "source": map[string]string{"repo": "github.com/acme/web", "branch": "main"},
		"config": map[string]any{"rootDirectory": "apps/web"}, "position": map[string]float64{"x": 0, "y": 0}}}, &cs)
	var applied struct {
		Deployments []struct{ ID, ResourceID string }
	}
	owner.ok("POST", "/v1/environments/"+p.Environment.ID+"/changeset/apply", map[string]any{"message": "Add web", "deploy": true}, &applied)
	if len(applied.Deployments) != 1 {
		t.Fatalf("apply %+v", applied)
	}
	for deadline := time.Now().Add(15 * time.Second); ; {
		var deps []struct{ State, Message string }
		owner.ok("GET", "/v1/resources/"+applied.Deployments[0].ResourceID+"/deployments", nil, &deps)
		if len(deps) == 1 && deps[0].State == "active" {
			break
		}
		if len(deps) == 1 && (deps[0].State == "failed" || deps[0].State == "crashed") || time.Now().After(deadline) {
			t.Fatalf("deploy %+v", deps)
		}
		time.Sleep(50 * time.Millisecond)
	}
	gh.mu.Lock()
	scoped := slices.Clone(gh.scoped)
	gh.mu.Unlock()
	if !slices.ContainsFunc(scoped, func(r []string) bool { return slices.Equal(r, []string{"web"}) }) {
		t.Fatalf("no clone token scoped to acme/web: %v", scoped)
	}

	// Delete the App from Kild (?confirm= takes the instance name).
	owner.ok("DELETE", "/v1/components/"+app.InstanceID+"?confirm="+url.QueryEscape(app.Name), nil, nil)
	member.fails(404, "no_github_app", "GET", "/v1/sources/github/repositories", nil)
	owner.ok("GET", "/v1/admin/sso/providers", nil, &pvs)
	if len(pvs) != 0 {
		t.Fatalf("the deleted App's provider is still there: %+v", pvs)
	}
}

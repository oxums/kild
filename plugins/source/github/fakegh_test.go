package github

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeGH is an in-memory GitHub REST API: it verifies App JWTs against the
// test key, mints installation tokens, and serves the endpoints g/github uses.
type fakeGH struct {
	t     *testing.T
	srv   *httptest.Server
	pub   *rsa.PublicKey
	appID string

	mu          sync.Mutex
	repos       map[string]*fakeRepo
	suspended   map[int64]bool
	tokens      map[string]fakeToken
	tokenTTL    time.Duration
	mints       int
	notModified int
	checkRuns   map[string][]map[string]any
	statuses    map[string][]map[string]any
	posted      []map[string]any // commit statuses
	deployments []map[string]any
	depStatuses map[string][]map[string]any
	comments    map[string][]map[string]any // "acme/web#7"
	tagObjects  map[string]string           // annotated tag sha → commit sha
	nextID      int64
	rateLimit   string                      // "403" or "429"
	forbid      string                      // path substring answered 403 "Resource not accessible by integration"
	appPerms    map[string]string           // GET /app permissions
	instPerms   map[int64]map[string]string // the permissions each installation accepted
	blobs       map[string]string           // Git Data API: sha → base64 content
	trees       map[string][]any            // tree sha → entries
	pulls       []map[string]any            // opened pull requests
	hook        map[string]any              // GET/PATCH /app/hook/config; nil answers 404
	appEvents   []string                    // GET /app events
}

type fakeRepo struct {
	id            int64
	full          string
	inst          int64
	defaultBranch string
	refs          map[string]string // "heads/main" → sha
}

type fakeToken struct {
	inst    int64
	repos   []string
	expires time.Time
}

var (
	keyOnce sync.Once
	testKey *rsa.PrivateKey
	testPEM string
)

func key(t *testing.T) (*rsa.PrivateKey, string) {
	keyOnce.Do(func() {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(err)
		}
		testKey = k
		testPEM = string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}))
	})
	return testKey, testPEM
}

func newFakeGH(t *testing.T) *fakeGH {
	k, _ := key(t)
	f := &fakeGH{t: t, pub: &k.PublicKey, appID: "12345", tokenTTL: time.Hour, nextID: 1000,
		repos: map[string]*fakeRepo{
			"acme/web":  {id: 1, full: "acme/web", inst: 1, defaultBranch: "main", refs: map[string]string{"heads/main": "aaaa000000000000000000000000000000000001"}},
			"acme/api":  {id: 2, full: "acme/api", inst: 1, defaultBranch: "main", refs: map[string]string{"heads/main": "bbbb000000000000000000000000000000000001"}},
			"other/lib": {id: 3, full: "other/lib", inst: 2, defaultBranch: "trunk", refs: map[string]string{"heads/trunk": "cccc000000000000000000000000000000000001"}},
		},
		suspended: map[int64]bool{}, tokens: map[string]fakeToken{}, checkRuns: map[string][]map[string]any{}, statuses: map[string][]map[string]any{},
		depStatuses: map[string][]map[string]any{}, comments: map[string][]map[string]any{}, tagObjects: map[string]string{},
		appPerms:  map[string]string{"checks": "write", "contents": "read"},
		instPerms: map[int64]map[string]string{1: {"checks": "write", "contents": "read"}, 2: {"checks": "write", "contents": "read"}},
	}
	mux := http.NewServeMux()
	app := func(pattern string, h http.HandlerFunc) { mux.HandleFunc(pattern, f.wrap(true, h)) }
	inst := func(pattern string, h http.HandlerFunc) { mux.HandleFunc(pattern, f.wrap(false, h)) }

	app("GET /app", func(w http.ResponseWriter, r *http.Request) {
		f.json(w, 200, map[string]any{"name": "Kild Test", "slug": "kild-test", "html_url": "https://github.test/apps/kild-test",
			"owner": map[string]any{"login": "acme", "type": "Organization"}, "permissions": f.appPerms,
			"external_url": "https://old.acme.test", "events": f.appEvents})
	})
	app("GET /app/hook/config", func(w http.ResponseWriter, r *http.Request) {
		if f.hook == nil {
			f.json(w, 404, map[string]any{"message": "Not Found"})
			return
		}
		f.json(w, 200, f.hook)
	})
	app("PATCH /app/hook/config", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		if f.hook == nil {
			f.hook = map[string]any{"insecure_ssl": "0", "content_type": "form"}
		}
		for k, v := range in {
			f.hook[k] = v
		}
		f.json(w, 200, f.hook)
	})
	app("GET /app/installations", func(w http.ResponseWriter, r *http.Request) {
		f.paged(w, r, []any{
			map[string]any{"id": 1, "account": map[string]any{"login": "acme", "type": "Organization"}, "suspended_at": nil, "permissions": f.instPerms[1],
				"html_url": "https://github.test/organizations/acme/settings/installations/1"},
			map[string]any{"id": 2, "account": map[string]any{"login": "other", "type": "User"}, "suspended_at": nil, "permissions": f.instPerms[2],
				"html_url": "https://github.test/settings/installations/2"},
		}, nil)
	})
	app("POST /app/installations/{id}/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if id != 1 && id != 2 {
			f.json(w, 404, map[string]any{"message": "Not Found"})
			return
		}
		if f.suspended[id] {
			f.json(w, 403, map[string]any{"message": "This installation has been suspended"})
			return
		}
		var body struct {
			Repositories []string          `json:"repositories"`
			Permissions  map[string]string `json:"permissions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mints++
		tok := fmt.Sprintf("ghs_test%d", f.mints)
		exp := time.Now().Add(f.tokenTTL).UTC().Truncate(time.Second)
		f.tokens[tok] = fakeToken{inst: id, repos: body.Repositories, expires: exp}
		f.json(w, 201, map[string]any{"token": tok, "expires_at": exp.Format(time.RFC3339), "permissions": body.Permissions})
	})
	inst("GET /installation/repositories", func(w http.ResponseWriter, r *http.Request) {
		ti := f.tokens[bearer(r)]
		var items []any
		for _, name := range f.sortedRepos() {
			if rp := f.repos[name]; rp.inst == ti.inst {
				items = append(items, f.repoJSON(rp))
			}
		}
		f.paged(w, r, items, func(p []any) any { return map[string]any{"total_count": len(items), "repositories": p} })
	})
	app("GET /repos/{o}/{r}/installation", func(w http.ResponseWriter, r *http.Request) {
		rp := f.repos[r.PathValue("o")+"/"+r.PathValue("r")]
		if rp == nil {
			f.json(w, 404, map[string]any{"message": "Not Found"})
			return
		}
		f.json(w, 200, map[string]any{"id": rp.inst})
	})
	inst("GET /repos/{o}/{r}", func(w http.ResponseWriter, r *http.Request) {
		rp := f.repo(w, r)
		if rp == nil {
			return
		}
		f.etagJSON(w, r, `"repo-`+rp.defaultBranch+`"`, f.repoJSON(rp))
	})
	inst("GET /repos/{o}/{r}/git/ref/{ref...}", func(w http.ResponseWriter, r *http.Request) {
		rp := f.repo(w, r)
		if rp == nil {
			return
		}
		sha, ok := rp.refs[r.PathValue("ref")]
		if !ok {
			f.json(w, 404, map[string]any{"message": "Not Found"})
			return
		}
		typ := "commit"
		if _, tag := f.tagObjects[sha]; tag {
			typ = "tag"
		}
		f.etagJSON(w, r, `"`+sha+`"`, map[string]any{"ref": "refs/" + r.PathValue("ref"), "object": map[string]any{"sha": sha, "type": typ}})
	})
	inst("GET /repos/{o}/{r}/git/tags/{sha}", func(w http.ResponseWriter, r *http.Request) {
		if f.repo(w, r) == nil {
			return
		}
		f.json(w, 200, map[string]any{"object": map[string]any{"sha": f.tagObjects[r.PathValue("sha")], "type": "commit"}})
	})
	inst("GET /repos/{o}/{r}/compare/{spec}", func(w http.ResponseWriter, r *http.Request) {
		if f.repo(w, r) == nil {
			return
		}
		base, head, ok := strings.Cut(r.PathValue("spec"), "...")
		if !ok || base == "" || head == "" {
			f.json(w, 404, map[string]any{"message": "Not Found"})
			return
		}
		var files []any
		switch head {
		case "big":
			for i := 0; i < githubFileCap; i++ {
				files = append(files, map[string]any{"filename": fmt.Sprintf("gen/f%03d.go", i), "status": "added"})
			}
		case "renamed":
			files = []any{map[string]any{"filename": "new/name.go", "previous_filename": "old/name.go", "status": "renamed"}}
		default:
			h := sha256.Sum256([]byte(base + head))
			for i := 0; i < 1+int(h[0])%4; i++ {
				files = append(files, map[string]any{"filename": fmt.Sprintf("src/%x.go", h[i+1]), "status": "modified"})
			}
		}
		f.json(w, 200, map[string]any{"status": "ahead", "files": files})
	})
	inst("GET /repos/{o}/{r}/commits/{sha}/check-runs", func(w http.ResponseWriter, r *http.Request) {
		if f.repo(w, r) == nil {
			return
		}
		runs := toAny(f.checkRuns[r.PathValue("sha")])
		f.paged(w, r, runs, func(p []any) any { return map[string]any{"total_count": len(runs), "check_runs": p} })
	})
	// Approval checks (gates): created per commit, edited in place by id.
	inst("POST /repos/{o}/{r}/check-runs", func(w http.ResponseWriter, r *http.Request) {
		if f.repo(w, r) == nil || !f.mayWriteChecks(w, r) {
			return
		}
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.nextID++
		b["id"] = f.nextID
		sha, _ := b["head_sha"].(string)
		f.checkRuns[sha] = append(f.checkRuns[sha], b)
		f.json(w, 201, map[string]any{"id": f.nextID})
	})
	inst("PATCH /repos/{o}/{r}/check-runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		if f.repo(w, r) == nil || !f.mayWriteChecks(w, r) {
			return
		}
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		for _, runs := range f.checkRuns {
			for _, run := range runs {
				if fmt.Sprint(run["id"]) == r.PathValue("id") {
					maps.Copy(run, b)
					f.json(w, 200, map[string]any{"id": run["id"]})
					return
				}
			}
		}
		f.json(w, 404, map[string]any{"message": "Not Found"})
	})
	inst("GET /repos/{o}/{r}/commits/{sha}/status", func(w http.ResponseWriter, r *http.Request) {
		if f.repo(w, r) == nil {
			return
		}
		sts := toAny(f.statuses[r.PathValue("sha")])
		// Like GitHub: "pending" with no statuses at all.
		f.paged(w, r, sts, func(p []any) any { return map[string]any{"state": "pending", "total_count": len(sts), "statuses": p} })
	})
	inst("GET /repos/{o}/{r}/commits/{sha}", func(w http.ResponseWriter, r *http.Request) {
		if f.repo(w, r) == nil {
			return
		}
		f.json(w, 200, map[string]any{"sha": r.PathValue("sha"), "commit": map[string]any{"message": "Polled change", "author": map[string]any{"name": "Ada"}},
			"author": map[string]any{"login": "ada"}})
	})
	inst("POST /repos/{o}/{r}/statuses/{sha}", func(w http.ResponseWriter, r *http.Request) {
		if f.repo(w, r) == nil {
			return
		}
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		b["sha"] = r.PathValue("sha")
		f.posted = append(f.posted, b)
		f.nextID++
		f.json(w, 201, map[string]any{"id": f.nextID})
	})
	inst("GET /repos/{o}/{r}/deployments", func(w http.ResponseWriter, r *http.Request) {
		if f.repo(w, r) == nil {
			return
		}
		var out []any
		for i := len(f.deployments) - 1; i >= 0; i-- {
			d := f.deployments[i]
			if d["sha"] == r.URL.Query().Get("sha") && d["environment"] == r.URL.Query().Get("environment") {
				out = append(out, d)
			}
		}
		f.paged(w, r, out, nil)
	})
	inst("POST /repos/{o}/{r}/deployments", func(w http.ResponseWriter, r *http.Request) {
		if f.repo(w, r) == nil {
			return
		}
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		if b["auto_merge"] != false || len(b["required_contexts"].([]any)) != 0 {
			f.json(w, 409, map[string]any{"message": "auto_merge must be off and required_contexts empty in this test"})
			return
		}
		f.nextID++
		d := map[string]any{"id": f.nextID, "sha": b["ref"], "environment": b["environment"]}
		f.deployments = append(f.deployments, d)
		f.json(w, 201, d)
	})
	inst("POST /repos/{o}/{r}/deployments/{id}/statuses", func(w http.ResponseWriter, r *http.Request) {
		if f.repo(w, r) == nil {
			return
		}
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.depStatuses[r.PathValue("id")] = append(f.depStatuses[r.PathValue("id")], b)
		f.json(w, 201, map[string]any{"id": 1})
	})
	inst("GET /repos/{o}/{r}/issues/{n}/comments", func(w http.ResponseWriter, r *http.Request) {
		rp := f.repo(w, r)
		if rp == nil {
			return
		}
		f.paged(w, r, toAny(f.comments[rp.full+"#"+r.PathValue("n")]), nil)
	})
	inst("POST /repos/{o}/{r}/issues/{n}/comments", func(w http.ResponseWriter, r *http.Request) {
		rp := f.repo(w, r)
		if rp == nil {
			return
		}
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.nextID++
		c := map[string]any{"id": f.nextID, "body": b["body"], "user": map[string]any{"login": "kild-test[bot]"}}
		key := rp.full + "#" + r.PathValue("n")
		f.comments[key] = append(f.comments[key], c)
		f.json(w, 201, c)
	})
	inst("PATCH /repos/{o}/{r}/issues/comments/{id}", func(w http.ResponseWriter, r *http.Request) {
		if f.repo(w, r) == nil {
			return
		}
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		for _, list := range f.comments {
			for _, c := range list {
				if c["id"] == id {
					c["body"] = b["body"]
					f.json(w, 200, c)
					return
				}
			}
		}
		f.json(w, 404, map[string]any{"message": "Not Found"})
	})
	// Branches: all of them, or those that start with a text.
	inst("GET /repos/{o}/{r}/branches", func(w http.ResponseWriter, r *http.Request) {
		rp := f.repo(w, r)
		if rp == nil {
			return
		}
		var out []any
		for _, ref := range slices.Sorted(maps.Keys(rp.refs)) {
			if name, ok := strings.CutPrefix(ref, "heads/"); ok {
				out = append(out, map[string]any{"name": name})
			}
		}
		f.paged(w, r, out, func(p []any) any { return p })
	})
	inst("GET /repos/{o}/{r}/git/matching-refs/{ref...}", func(w http.ResponseWriter, r *http.Request) {
		rp := f.repo(w, r)
		if rp == nil {
			return
		}
		var out []any
		for _, ref := range slices.Sorted(maps.Keys(rp.refs)) {
			if strings.HasPrefix(ref, r.PathValue("ref")) {
				out = append(out, map[string]any{"ref": "refs/" + ref})
			}
		}
		f.paged(w, r, out, func(p []any) any { return p })
	})
	// Git Data API and pull requests (ProposeChange).
	inst("GET /repos/{o}/{r}/git/commits/{sha}", func(w http.ResponseWriter, r *http.Request) {
		if f.repo(w, r) == nil {
			return
		}
		f.json(w, 200, map[string]any{"sha": r.PathValue("sha"), "tree": map[string]any{"sha": "tree-" + r.PathValue("sha")}})
	})
	inst("POST /repos/{o}/{r}/git/blobs", func(w http.ResponseWriter, r *http.Request) {
		if f.repo(w, r) == nil {
			return
		}
		var b struct{ Content, Encoding string }
		_ = json.NewDecoder(r.Body).Decode(&b)
		if b.Encoding != "base64" {
			f.json(w, 422, map[string]any{"message": "encoding must be base64 here"})
			return
		}
		if f.blobs == nil {
			f.blobs = map[string]string{}
		}
		f.nextID++
		sha := fmt.Sprintf("blob%036d", f.nextID)
		f.blobs[sha] = b.Content
		f.json(w, 201, map[string]any{"sha": sha})
	})
	inst("POST /repos/{o}/{r}/git/trees", func(w http.ResponseWriter, r *http.Request) {
		if f.repo(w, r) == nil {
			return
		}
		var b struct {
			BaseTree string `json:"base_tree"`
			Tree     []any  `json:"tree"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		if f.trees == nil {
			f.trees = map[string][]any{}
		}
		f.nextID++
		sha := fmt.Sprintf("tree%036d", f.nextID)
		f.trees[sha] = b.Tree
		f.json(w, 201, map[string]any{"sha": sha})
	})
	inst("POST /repos/{o}/{r}/git/commits", func(w http.ResponseWriter, r *http.Request) {
		if f.repo(w, r) == nil {
			return
		}
		f.nextID++
		f.json(w, 201, map[string]any{"sha": fmt.Sprintf("c0mm%036d", f.nextID)})
	})
	inst("POST /repos/{o}/{r}/git/refs", func(w http.ResponseWriter, r *http.Request) {
		rp := f.repo(w, r)
		if rp == nil {
			return
		}
		var b struct{ Ref, SHA string }
		_ = json.NewDecoder(r.Body).Decode(&b)
		name := strings.TrimPrefix(b.Ref, "refs/")
		if _, ok := rp.refs[name]; ok {
			f.json(w, 422, map[string]any{"message": "Reference already exists"})
			return
		}
		rp.refs[name] = b.SHA
		f.json(w, 201, map[string]any{"ref": b.Ref, "object": map[string]any{"sha": b.SHA}})
	})
	inst("POST /repos/{o}/{r}/pulls", func(w http.ResponseWriter, r *http.Request) {
		rp := f.repo(w, r)
		if rp == nil {
			return
		}
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.pulls = append(f.pulls, b)
		n := len(f.pulls) + 41
		f.json(w, 201, map[string]any{"number": n, "html_url": fmt.Sprintf("https://github.test/%s/pull/%d", rp.full, n)})
	})
	mux.HandleFunc("POST /app-manifests/{code}/conversions", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("code") != "good-code" {
			f.json(w, 404, map[string]any{"message": "Not Found"})
			return
		}
		f.json(w, 201, map[string]any{"id": 777, "slug": "kild-acme", "name": "Kild acme", "client_id": "Iv1.abc", "client_secret": "cs",
			"webhook_secret": "whs", "pem": testPEM, "html_url": "https://github.test/apps/kild-acme", "owner": map[string]any{"login": "acme"}})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func toAny(in []map[string]any) []any {
	out := make([]any, len(in))
	for i, v := range in {
		out[i] = v
	}
	return out
}

// mayWriteChecks answers 403 as GitHub does when the token's installation has not accepted checks: write.
func (f *fakeGH) mayWriteChecks(w http.ResponseWriter, r *http.Request) bool {
	if f.instPerms[f.tokens[bearer(r)].inst]["checks"] == "write" {
		return true
	}
	w.Header().Set("X-Accepted-GitHub-Permissions", "checks=write")
	f.json(w, 403, map[string]any{"message": "Resource not accessible by integration"})
	return false
}

func bearer(r *http.Request) string {
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}

func (f *fakeGH) sortedRepos() []string {
	names := make([]string, 0, len(f.repos))
	for n := range f.repos {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

func (f *fakeGH) repoJSON(rp *fakeRepo) map[string]any {
	return map[string]any{"id": rp.id, "full_name": rp.full, "clone_url": "https://github.test/" + rp.full + ".git", "default_branch": rp.defaultBranch,
		"private": rp.inst == 2, "html_url": "https://github.test/" + rp.full}
}

// repo resolves {o}/{r} and checks the token may see it.
func (f *fakeGH) repo(w http.ResponseWriter, r *http.Request) *fakeRepo {
	rp := f.repos[r.PathValue("o")+"/"+r.PathValue("r")]
	ti := f.tokens[bearer(r)]
	if rp == nil || rp.inst != ti.inst || (len(ti.repos) > 0 && !slices.Contains(ti.repos, strings.Split(rp.full, "/")[1])) {
		f.json(w, 404, map[string]any{"message": "Not Found"})
		return nil
	}
	return rp
}

func (f *fakeGH) wrap(appAuth bool, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("Accept") != "application/vnd.github+json" || r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" || r.Header.Get("User-Agent") == "" {
			f.json(w, 400, map[string]any{"message": "missing GitHub headers"})
			return
		}
		switch f.rateLimit {
		case "403":
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(2*time.Minute).Unix(), 10))
			f.json(w, 403, map[string]any{"message": "API rate limit exceeded for installation ID 1."})
			return
		case "429":
			w.Header().Set("Retry-After", "30")
			f.json(w, 429, map[string]any{"message": "You have exceeded a secondary rate limit."})
			return
		}
		if f.forbid != "" && strings.Contains(r.URL.Path, f.forbid) {
			w.Header().Set("X-Accepted-GitHub-Permissions", "statuses=write")
			w.Header().Set("X-GitHub-Request-Id", "ABCD:1234")
			f.json(w, 403, map[string]any{"message": "Resource not accessible by integration"})
			return
		}
		if appAuth {
			if err := f.checkJWT(bearer(r)); err != nil {
				f.json(w, 401, map[string]any{"message": "A JSON web token could not be decoded: " + err.Error()})
				return
			}
		} else if ti, ok := f.tokens[bearer(r)]; !ok || time.Now().After(ti.expires) {
			f.json(w, 401, map[string]any{"message": "Bad credentials"})
			return
		}
		h(w, r)
	}
}

func (f *fakeGH) checkJWT(tok string) error {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return fmt.Errorf("not a JWT")
	}
	hdr, _ := base64.RawURLEncoding.DecodeString(parts[0])
	if string(hdr) != `{"alg":"RS256","typ":"JWT"}` {
		return fmt.Errorf("header %s", hdr)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(f.pub, crypto.SHA256, sum[:], sig); err != nil {
		return fmt.Errorf("bad signature: %w", err)
	}
	raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var c struct {
		Iat, Exp int64
		Iss      string
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return err
	}
	now := time.Now().Unix()
	if c.Iss != f.appID || c.Exp-c.Iat > 600 || c.Exp <= now || c.Iat > now {
		return fmt.Errorf("bad claims %+v", c)
	}
	return nil
}

func (f *fakeGH) json(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeGH) etagJSON(w http.ResponseWriter, r *http.Request, etag string, v any) {
	if r.Header.Get("If-None-Match") == etag {
		f.notModified++
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("ETag", etag)
	f.json(w, 200, v)
}

func (f *fakeGH) paged(w http.ResponseWriter, r *http.Request, items []any, wrap func([]any) any) {
	per, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
	if per <= 0 {
		per = 30
	}
	pg, _ := strconv.Atoi(r.URL.Query().Get("page"))
	pg = max(pg, 1)
	start := min((pg-1)*per, len(items))
	end := min(start+per, len(items))
	if end < len(items) {
		q := r.URL.Query()
		q.Set("page", strconv.Itoa(pg+1))
		w.Header().Set("Link", fmt.Sprintf(`<%s%s?%s>; rel="next", <%s%s?page=99>; rel="last"`, f.srv.URL, r.URL.Path, q.Encode(), f.srv.URL, r.URL.Path))
	}
	page := items[start:end]
	if page == nil {
		page = []any{}
	}
	if wrap == nil {
		f.json(w, 200, page)
		return
	}
	f.json(w, 200, wrap(page))
}

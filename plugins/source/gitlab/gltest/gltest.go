// Package gltest is an in-memory GitLab REST API (v4) for g/gitlab's tests,
// its conformance run and the parity harness: projects, branches, tags,
// compare, commit statuses, pipelines, deployments, merge-request notes,
// /user and the OAuth token endpoint. Nothing here talks to GitLab.
package gltest

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/lu2000luk/kild/plugins/internal/forge/forgetest"
)

// Token is the access token the fake accepts.
const Token = "glpat-test-token"

// Fake is one pretend GitLab.
type Fake struct {
	Srv *httptest.Server

	mu          sync.Mutex
	projects    map[string]*Project // by path
	statuses    map[string][]map[string]any
	pipelines   map[string][]map[string]any
	deployments []map[string]any
	notes       map[string][]map[string]any
	nextID      int64
	Files       map[string]string // "acme/web:README.md" → git mode, on every branch
	Commits     []map[string]any  // bodies of POST repository/commits
	MRs         []map[string]any  // bodies of POST merge_requests
	accessToken string            // OAuth: the token the last grant issued
	refreshes   int
}

// Project is one repository.
type Project struct {
	ID            int64
	Path          string
	DefaultBranch string
	Branches      map[string]string // name → sha
	Tags          map[string]string
	Public        bool
}

// New starts a fake with acme/web, acme/api and group/sub/lib.
func New() *Fake {
	f := &Fake{projects: map[string]*Project{}, statuses: map[string][]map[string]any{}, pipelines: map[string][]map[string]any{},
		notes: map[string][]map[string]any{}, nextID: 1000, Files: map[string]string{}}
	for i, p := range []string{"acme/web", "acme/api", "group/sub/lib"} {
		f.projects[p] = &Project{ID: int64(i + 1), Path: p, DefaultBranch: "main", Branches: map[string]string{"main": SHA(p + "@1")}, Tags: map[string]string{}}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /oauth/token", f.oauthToken)
	mux.HandleFunc("/api/v4/", f.api)
	f.Srv = httptest.NewServer(mux)
	return f
}

// Close stops the server.
func (f *Fake) Close() { f.Srv.Close() }

// SHA is a deterministic commit id for a label.
func SHA(label string) string {
	s := sha1.Sum([]byte(label))
	return hex.EncodeToString(s[:])
}

// Push moves a branch to a new commit and returns it.
func (f *Fake) Push(path, branch, label string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	sha := SHA(path + "@" + label)
	f.projects[path].Branches[branch] = sha
	return sha
}

// DeleteBranch removes a branch.
func (f *Fake) DeleteBranch(path, branch string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.projects[path].Branches, branch)
}

// AddPipeline records a pipeline for a commit.
func (f *Fake) AddPipeline(path, sha, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	f.pipelines[path+"@"+sha] = append(f.pipelines[path+"@"+sha], map[string]any{"id": f.nextID, "status": status, "web_url": f.Srv.URL + "/" + path + "/-/pipelines/" + strconv.FormatInt(f.nextID, 10)})
	f.statuses[path+"@"+sha] = append(f.statuses[path+"@"+sha], map[string]any{"name": "test", "status": status, "target_url": "", "allow_failure": false})
}

// Statuses returns the statuses posted on a commit.
func (f *Fake) Statuses(path, sha string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.statuses[path+"@"+sha]...)
}

// Notes returns the notes of a merge request.
func (f *Fake) Notes(path string, iid int) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.notes[fmt.Sprintf("%s!%d", path, iid)]...)
}

// Deployments returns every deployment.
func (f *Fake) Deployments() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.deployments...)
}

func (f *Fake) json(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *Fake) oauthToken(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	if r.Form.Get("client_id") != "app" || r.Form.Get("client_secret") != "secret" {
		f.json(w, 401, map[string]string{"error": "invalid_client"})
		return
	}
	f.mu.Lock()
	f.refreshes++
	f.accessToken = fmt.Sprintf("oauth-%d", f.refreshes)
	tok := f.accessToken
	f.mu.Unlock()
	f.json(w, 200, map[string]any{"access_token": tok, "refresh_token": "refresh-" + tok, "expires_in": 7200, "token_type": "Bearer"})
}

func (f *Fake) authed(r *http.Request) bool {
	if r.Header.Get("PRIVATE-TOKEN") == Token {
		return true
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.accessToken != "" && r.Header.Get("Authorization") == "Bearer "+f.accessToken
}

func (f *Fake) project(w http.ResponseWriter, enc string) *Project {
	p := f.projects[enc]
	if p == nil {
		f.json(w, 404, map[string]string{"message": "404 Project Not Found"})
	}
	return p
}

func (f *Fake) view(p *Project) map[string]any {
	vis := "private"
	if p.Public {
		vis = "public"
	}
	return map[string]any{"id": p.ID, "path_with_namespace": p.Path, "http_url_to_repo": f.Srv.URL + "/" + p.Path + ".git",
		"default_branch": p.DefaultBranch, "visibility": vis, "web_url": f.Srv.URL + "/" + p.Path}
}

// api routes /api/v4/… by hand: project paths are URL-encoded ("acme%2Fweb").
func (f *Fake) api(w http.ResponseWriter, r *http.Request) {
	if !f.authed(r) {
		f.json(w, 401, map[string]string{"message": "401 Unauthorized"})
		return
	}
	rest := strings.TrimPrefix(r.URL.EscapedPath(), "/api/v4")
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case rest == "/user":
		f.json(w, 200, map[string]any{"id": 1, "username": "kild-bot", "name": "Kild Bot"})
		return
	case rest == "/projects" && r.Method == http.MethodGet:
		q := r.URL.Query().Get("search")
		var out []any
		for _, path := range []string{"acme/web", "acme/api", "group/sub/lib"} {
			if p := f.projects[path]; p != nil && (q == "" || strings.Contains(path, q)) {
				out = append(out, f.view(p))
			}
		}
		f.json(w, 200, out)
		return
	case !strings.HasPrefix(rest, "/projects/"):
		f.json(w, 404, map[string]string{"message": "404 Not Found"})
		return
	}
	rest = strings.TrimPrefix(rest, "/projects/")
	encPath, sub, _ := strings.Cut(rest, "/")
	path, _ := url.PathUnescape(encPath)
	p := f.project(w, path)
	if p == nil {
		return
	}
	parts := strings.Split(sub, "/")
	seg := func(i int) string {
		if i < len(parts) {
			s, _ := url.PathUnescape(parts[i])
			return s
		}
		return ""
	}
	q := r.URL.Query()
	switch {
	case sub == "":
		f.json(w, 200, f.view(p))
	case seg(0) == "repository" && (seg(1) == "branches" || seg(1) == "tags") && len(parts) == 3:
		m := p.Branches
		if seg(1) == "tags" {
			m = p.Tags
		}
		sha, ok := m[seg(2)]
		if !ok {
			f.json(w, 404, map[string]string{"message": "404 Branch Not Found"})
			return
		}
		f.json(w, 200, map[string]any{"name": seg(2), "commit": map[string]any{"id": sha, "message": "commit " + sha[:7], "author_name": "Ada"}})
	case sub == "repository/branches":
		out := []any{}
		for _, name := range slices.Sorted(maps.Keys(p.Branches)) {
			if strings.Contains(name, q.Get("search")) {
				out = append(out, map[string]any{"name": name})
			}
		}
		f.json(w, 200, out)
	case sub == "repository/tree":
		out := []any{}
		for name, e := range forgetest.Dir(f.Files, path, q.Get("path")) {
			out = append(out, map[string]any{"name": name, "id": e.SHA, "mode": e.Mode})
		}
		if len(out) == 0 && q.Get("path") != "" {
			f.json(w, 404, map[string]string{"message": "404 invalid revision or path Not Found"})
			return
		}
		f.json(w, 200, out)
	case sub == "repository/commits" && r.Method == http.MethodPost:
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		name, _ := b["branch"].(string)
		if _, taken := p.Branches[name]; taken {
			f.json(w, 400, map[string]string{"message": "A branch called '" + name + "' already exists."})
			return
		}
		p.Branches[name] = SHA(path + "@" + name)
		f.Commits = append(f.Commits, b)
		f.json(w, 201, map[string]any{"id": p.Branches[name]})
	case sub == "merge_requests" && r.Method == http.MethodPost:
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.MRs = append(f.MRs, b)
		f.json(w, 201, map[string]any{"iid": len(f.MRs), "web_url": fmt.Sprintf("%s/%s/-/merge_requests/%d", f.Srv.URL, path, len(f.MRs))})
	case seg(0) == "repository" && seg(1) == "compare":
		// Deterministic per range, like the real diff of two fixed commits.
		h := SHA(q.Get("from") + ".." + q.Get("to"))
		f.json(w, 200, map[string]any{"diffs": []map[string]any{{"old_path": "src/" + h[:4] + ".go", "new_path": "src/" + h[:4] + ".go"}, {"old_path": "README.md", "new_path": "README.md"}}, "compare_timeout": false})
	case seg(0) == "repository" && seg(1) == "commits" && seg(3) == "statuses":
		out := f.statuses[path+"@"+seg(2)]
		if out == nil {
			out = []map[string]any{}
		}
		f.json(w, 200, out)
	case seg(0) == "pipelines":
		out := f.pipelines[path+"@"+q.Get("sha")]
		if out == nil {
			out = []map[string]any{}
		}
		f.json(w, 200, out)
	case seg(0) == "statuses" && r.Method == http.MethodPost:
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		key := path + "@" + seg(1)
		for _, s := range f.statuses[key] {
			if s["name"] == b["name"] {
				if s["status"] == b["state"] {
					f.json(w, 400, map[string]string{"message": "Cannot transition status via :enqueue from :pending"})
					return
				}
				s["status"] = b["state"]
				f.json(w, 201, s)
				return
			}
		}
		st := map[string]any{"name": b["name"], "status": b["state"], "target_url": b["target_url"], "description": b["description"]}
		f.statuses[key] = append(f.statuses[key], st)
		f.json(w, 201, st)
	case seg(0) == "deployments" && r.Method == http.MethodGet:
		var out []any
		for i := len(f.deployments) - 1; i >= 0; i-- {
			if d := f.deployments[i]; d["project"] == path && d["environment"] == q.Get("environment") {
				out = append(out, d)
			}
		}
		f.json(w, 200, out)
	case seg(0) == "deployments" && r.Method == http.MethodPost:
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.nextID++
		b["id"], b["project"] = f.nextID, path
		f.deployments = append(f.deployments, b)
		f.json(w, 201, b)
	case seg(0) == "deployments" && r.Method == http.MethodPut:
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		id, _ := strconv.ParseInt(seg(1), 10, 64)
		for _, d := range f.deployments {
			if d["id"] == id {
				d["status"] = b["status"]
				f.json(w, 200, d)
				return
			}
		}
		f.json(w, 404, map[string]string{"message": "404 Deployment Not Found"})
	case seg(0) == "merge_requests" && seg(2) == "notes":
		key := path + "!" + seg(1)
		switch r.Method {
		case http.MethodGet:
			out := f.notes[key]
			if out == nil {
				out = []map[string]any{}
			}
			f.json(w, 200, out)
		case http.MethodPost:
			var b map[string]any
			_ = json.NewDecoder(r.Body).Decode(&b)
			f.nextID++
			n := map[string]any{"id": f.nextID, "body": b["body"], "author": map[string]any{"username": "kild-bot"}}
			f.notes[key] = append(f.notes[key], n)
			f.json(w, 201, n)
		case http.MethodPut:
			var b map[string]any
			_ = json.NewDecoder(r.Body).Decode(&b)
			id, _ := strconv.ParseInt(seg(3), 10, 64)
			for _, n := range f.notes[key] {
				if n["id"] == id {
					n["body"] = b["body"]
					f.json(w, 200, n)
					return
				}
			}
			f.json(w, 404, map[string]string{"message": "404 Note Not Found"})
		}
	default:
		f.json(w, 404, map[string]string{"message": "404 Not Found: " + sub})
	}
}

// Package gtest is an in-memory Gitea/Forgejo API (v1) for g/gitea's tests,
// its conformance run and the parity harness. Nothing here talks to a forge.
package gtest

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
)

// Token is the access token the fake accepts.
const Token = "gitea-test-token"

// Fake is one pretend Gitea.
type Fake struct {
	Srv *httptest.Server

	mu       sync.Mutex
	repos    map[string]map[string]string // full name → branch → sha
	statuses map[string][]map[string]any
	comments map[string][]map[string]any
	nextID   int64
	// Forgejo lists compare files at the top; Gitea per commit.
	Forgejo bool
}

// New starts a fake with acme/web and acme/api.
func New() *Fake {
	f := &Fake{repos: map[string]map[string]string{}, statuses: map[string][]map[string]any{}, comments: map[string][]map[string]any{}, nextID: 100}
	for _, r := range []string{"acme/web", "acme/api"} {
		f.repos[r] = map[string]string{"main": SHA(r + "@1")}
	}
	f.Srv = httptest.NewServer(http.HandlerFunc(f.serve))
	return f
}

// Close stops the server.
func (f *Fake) Close() { f.Srv.Close() }

// SHA is a deterministic commit id for a label.
func SHA(label string) string {
	s := sha1.Sum([]byte(label))
	return hex.EncodeToString(s[:])
}

// Push moves a branch and returns its new commit.
func (f *Fake) Push(repo, branch, label string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	sha := SHA(repo + "@" + label)
	f.repos[repo][branch] = sha
	return sha
}

// Statuses returns the statuses posted on a commit.
func (f *Fake) Statuses(repo, sha string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.statuses[repo+"@"+sha]...)
}

// Comments returns the comments of an issue or PR.
func (f *Fake) Comments(repo string, n int) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.comments[fmt.Sprintf("%s#%d", repo, n)]...)
}

func (f *Fake) json(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *Fake) view(full string) map[string]any {
	return map[string]any{"id": len(full), "full_name": full, "clone_url": f.Srv.URL + "/" + full + ".git", "default_branch": "main", "private": true, "html_url": f.Srv.URL + "/" + full}
}

func (f *Fake) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "token "+Token {
		f.json(w, 401, map[string]string{"message": "token is required"})
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/api/v1")
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case p == "/user":
		f.json(w, 200, map[string]any{"id": 1, "login": "kild-bot", "full_name": "Kild Bot"})
		return
	case p == "/version":
		f.json(w, 200, map[string]string{"version": "1.22.0"})
		return
	case p == "/user/repos":
		f.json(w, 200, []any{f.view("acme/web"), f.view("acme/api")})
		return
	case !strings.HasPrefix(p, "/repos/"):
		f.json(w, 404, map[string]string{"message": "not found"})
		return
	}
	parts := strings.Split(strings.TrimPrefix(p, "/repos/"), "/")
	if len(parts) < 2 {
		f.json(w, 404, map[string]string{"message": "not found"})
		return
	}
	full := parts[0] + "/" + parts[1]
	branches, ok := f.repos[full]
	if !ok {
		f.json(w, 404, map[string]string{"message": "The target couldn't be found."})
		return
	}
	rest := parts[2:]
	at := func(i int) string {
		if i < len(rest) {
			return rest[i]
		}
		return ""
	}
	switch {
	case len(rest) == 0:
		f.json(w, 200, f.view(full))
	case at(0) == "branches" || at(0) == "tags":
		name := strings.Join(rest[1:], "/")
		sha, ok := branches[name]
		if !ok || at(0) == "tags" {
			f.json(w, 404, map[string]string{"message": "branch not found"})
			return
		}
		f.json(w, 200, map[string]any{"name": name, "commit": map[string]any{"id": sha, "message": "commit " + sha[:7], "author": map[string]any{"name": "Ada", "username": "ada"}}})
	case at(0) == "compare":
		h := SHA(at(1))
		files := []map[string]any{{"filename": "src/" + h[:4] + ".go"}, {"filename": "README.md"}}
		if f.Forgejo {
			f.json(w, 200, map[string]any{"total_commits": 1, "files": files})
		} else {
			f.json(w, 200, map[string]any{"total_commits": 1, "commits": []any{map[string]any{"sha": h, "files": files}}})
		}
	case at(0) == "commits" && at(2) == "statuses":
		out := f.statuses[full+"@"+at(1)]
		if out == nil {
			out = []map[string]any{}
		}
		f.json(w, 200, out)
	case at(0) == "statuses" && r.Method == http.MethodPost:
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.nextID++
		st := map[string]any{"id": f.nextID, "context": b["context"], "status": b["state"], "target_url": b["target_url"], "description": b["description"]}
		f.statuses[full+"@"+at(1)] = append(f.statuses[full+"@"+at(1)], st)
		f.json(w, 201, st)
	case at(0) == "issues" && at(1) == "comments" && r.Method == http.MethodPatch:
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		id, _ := strconv.ParseInt(at(2), 10, 64)
		for _, list := range f.comments {
			for _, c := range list {
				if c["id"] == id {
					c["body"] = b["body"]
					f.json(w, 200, c)
					return
				}
			}
		}
		f.json(w, 404, map[string]string{"message": "comment not found"})
	case at(0) == "issues" && at(2) == "comments":
		key := full + "#" + at(1)
		if r.Method == http.MethodGet {
			out := f.comments[key]
			if out == nil {
				out = []map[string]any{}
			}
			f.json(w, 200, out)
			return
		}
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.nextID++
		c := map[string]any{"id": f.nextID, "body": b["body"], "user": map[string]any{"login": "kild-bot"}}
		f.comments[key] = append(f.comments[key], c)
		f.json(w, 201, c)
	default:
		f.json(w, 404, map[string]string{"message": "not found: " + p})
	}
}

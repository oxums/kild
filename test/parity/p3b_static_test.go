package parity

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// P3b static sites (D208): a folder is uploaded file by file (only what the
// server lacks), served by kild static-serve as the router would ask for it
// (X-Kild-Site), a second version goes live with one switch, and a rollback
// brings the first back without an upload.

func TestStaticUploadServeRollback(t *testing.T) {
	c := item(t, "static.upload-serve-rollback")
	p := newProject(t, c)
	id := p.create(t, map[string]any{"name": "docs", "kind": "static", "config": map[string]any{"cleanUrls": true}})
	p.apply(t, false, "add the docs site")
	base := "/v1/static/" + id

	sum := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
	deploy := func(files map[string]string) string {
		t.Helper()
		var list []map[string]any
		for path, body := range files {
			list = append(list, map[string]any{"path": path, "hash": sum(body), "size": len(body)})
		}
		var u struct {
			Deploy  string
			Missing []string
		}
		c.ok(t, "POST", base+"/deploys", map[string]any{"files": list}, &u)
		byHash := map[string]string{}
		for _, body := range files {
			byHash[sum(body)] = body
		}
		for _, h := range u.Missing {
			req, _ := http.NewRequest("PUT", c.base+"/v1/static/blobs/"+h+"?deploy="+u.Deploy, strings.NewReader(byHash[h]))
			if c.token != "" {
				req.Header.Set("Authorization", "Bearer "+c.token)
			}
			res, err := c.hc.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = res.Body.Close()
			if res.StatusCode != http.StatusCreated {
				t.Fatalf("put %s: %d", h, res.StatusCode)
			}
		}
		var out struct{ Deployment struct{ ID string } }
		c.ok(t, "POST", base+"/deploys/"+u.Deploy+"/commit", nil, &out)
		waitDeployed(t, c, out.Deployment.ID)
		return out.Deployment.ID
	}
	v1 := map[string]string{
		"index.html":             "<h1>one</h1>",
		"about.html":             "<h1>about</h1>",
		"assets/app.4f9c2b1a.js": "console.log(1)",
		"_redirects":             "/old /about 301\n",
		"_headers":               "/*\n  X-Frame-Options: DENY\n",
	}
	first := deploy(v1)

	var view struct {
		Serve struct {
			Running bool
			Addr    string
			Reason  string
		}
	}
	c.ok(t, "GET", base, nil, &view)
	if !view.Serve.Running {
		t.Fatalf("kild static-serve is not running: %s", view.Serve.Reason)
	}
	get := func(path string) (int, http.Header, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", "http://"+view.Serve.Addr+path, nil)
		req.Header.Set("X-Kild-Site", p.Env+"/"+id)
		res, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, res.Header, string(b)
	}
	if code, h, b := get("/"); code != 200 || b != "<h1>one</h1>" || h.Get("X-Frame-Options") != "DENY" {
		t.Fatalf("/: %d %q %v", code, b, h)
	}
	if code, _, b := get("/about"); code != 200 || b != "<h1>about</h1>" {
		t.Fatalf("/about: %d %q", code, b)
	}
	if code, h, _ := get("/old"); code != 301 || h.Get("Location") != "/about" {
		t.Fatalf("/old: %d %v", code, h)
	}
	if _, h, _ := get("/assets/app.4f9c2b1a.js"); !strings.Contains(h.Get("Cache-Control"), "immutable") {
		t.Fatalf("hashed asset not immutable: %v", h)
	}

	v2 := map[string]string{"index.html": "<h1>two</h1>", "assets/app.4f9c2b1a.js": "console.log(1)"}
	deploy(v2)
	if code, _, b := get("/"); code != 200 || b != "<h1>two</h1>" {
		t.Fatalf("second version: %d %q", code, b)
	}
	var rb struct{ ID string }
	c.ok(t, "POST", base+"/rollback", map[string]any{"deployment": first}, &rb)
	waitDeployed(t, c, rb.ID)
	if code, _, b := get("/about"); code != 200 || b != "<h1>about</h1>" {
		t.Fatalf("after rollback: %d %q", code, b)
	}
}

func waitDeployed(t *testing.T, c *client, id string) {
	t.Helper()
	var out struct {
		Deployment struct{ State, Message string }
	}
	for deadline := time.Now().Add(waitTimeout); time.Now().Before(deadline); time.Sleep(pollEvery) {
		c.ok(t, "GET", "/v1/deployments/"+id, nil, &out)
		switch out.Deployment.State {
		case "active":
			return
		case "failed", "crashed", "cancelled":
			t.Fatalf("deployment %s %s: %s", id, out.Deployment.State, out.Deployment.Message)
		}
	}
	t.Fatalf("deployment %s never went live: %+v", id, out)
}

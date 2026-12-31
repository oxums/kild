package parity

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// P3b tool caches (D206): a build gets the tools' settings as build
// secrets, and a tool that runs twice with the same inputs hits the second
// time. The dev instance's fake builder runs no real tool, so the test acts
// as Turborepo against the gateway with a token from the API.

func TestToolCacheBuildTwice(t *testing.T) {
	c := item(t, "toolcache.build-twice")
	p := newProject(t, c)
	id := p.create(t, map[string]any{"name": "monorepo", "kind": "service", "source": map[string]string{"repo": "github.com/acme/monorepo", "branch": "main"}})
	p.deployOne(t, id)
	waitLog(t, c, id, url.Values{"streams": {"build"}}, "tool caches", func(l logLine) bool {
		return strings.Contains(l.Text, "Tool caches: ") && strings.Contains(l.Text, "Turborepo") && strings.Contains(l.Text, `writing "shared"`)
	})

	var tok struct {
		Token  string
		Write  string
		Setups []struct {
			Tool string
			Vars map[string]string
		}
	}
	c.ok(t, "POST", "/v1/cache/token", map[string]any{"projectId": p.ID, "tools": []string{"turbo"}}, &tok)
	if tok.Token == "" || !strings.HasPrefix(tok.Write, "user-") || len(tok.Setups) != 1 || tok.Setups[0].Vars["TURBO_TOKEN"] != tok.Token {
		t.Fatalf("token: write %q, setups %+v", tok.Write, tok.Setups)
	}

	art := c.base + "/v1/cache/turbo/v8/artifacts/0f1e2d3c4b5a6978?teamId=" + p.ID
	turbo := func(method, body string) (int, string) {
		t.Helper()
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, art, rd)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tok.Token)
		req.Header.Set("x-artifact-duration", "4200")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	// The first run misses and uploads; the second hits.
	if code, b := turbo("GET", ""); code != http.StatusNotFound {
		t.Fatalf("first run: %d %s, want a miss", code, b)
	}
	if code, b := turbo("PUT", "turbo task outputs"); code != http.StatusAccepted {
		t.Fatalf("upload: %d %s", code, b)
	}
	if code, b := turbo("GET", ""); code != http.StatusOK || b != "turbo task outputs" {
		t.Fatalf("second run: %d %q, want a hit", code, b)
	}

	var v struct {
		Available bool
		Tools     []struct {
			ID                    string
			Hits, Misses, Uploads int
			Bytes                 int64
			SavedMs               int64
		}
	}
	c.ok(t, "GET", "/v1/projects/"+p.ID+"/tool-caches", nil, &v)
	for _, x := range v.Tools {
		if x.ID == "turbo" && (x.Hits != 1 || x.Misses != 1 || x.Uploads != 1 || x.Bytes <= 0 || x.SavedMs != 4200) {
			t.Errorf("Turborepo's figures: %+v", x)
		}
	}
	if !v.Available || len(v.Tools) != 28 {
		t.Errorf("tool caches: available %v, %d tools", v.Available, len(v.Tools))
	}

	// Clearing asks for the tool's id and empties it.
	c.fails(t, http.StatusUnprocessableEntity, "confirm_mismatch", "DELETE", "/v1/projects/"+p.ID+"/tool-caches/turbo?confirm=nx", nil)
	c.ok(t, "DELETE", "/v1/projects/"+p.ID+"/tool-caches/turbo?confirm=turbo", nil, nil)
	if code, _ := turbo("GET", ""); code != http.StatusNotFound {
		t.Errorf("after clearing: %d, want a miss", code)
	}
}

// The projects of a workspace share what their builds may share (D471): a second
// project hits what the first wrote for it, until it says it does not want to, and
// that counts at once, for a token from before too.
func TestToolCacheShared(t *testing.T) {
	c := item(t, "toolcache.shared")
	a, b := newProject(t, c), newProject(t, c)
	token := func(p project, body map[string]any) string {
		t.Helper()
		var tok struct{ Token string }
		body["projectId"], body["tools"] = p.ID, []string{"turbo"}
		c.ok(t, "POST", "/v1/cache/token", body, &tok)
		return tok.Token
	}
	hash := strings.TrimPrefix(a.ID, "prj_")
	do := func(method, token, body string) int {
		t.Helper()
		req, err := http.NewRequest(method, c.base+"/v1/cache/turbo/v8/artifacts/"+hash, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	laptop, trusted := token(a, map[string]any{}), token(a, map[string]any{"writeShared": true})
	other := token(b, map[string]any{})
	if code := do("PUT", laptop, "from a laptop"); code != http.StatusAccepted {
		t.Fatalf("a laptop's upload: %d", code)
	}
	if code := do("GET", other, ""); code != http.StatusNotFound {
		t.Fatalf("what a laptop wrote reached another project: %d", code)
	}
	if code := do("PUT", trusted, "from the main branch"); code != http.StatusAccepted {
		t.Fatalf("a trusted upload: %d", code)
	}
	if code := do("GET", other, ""); code != http.StatusOK {
		t.Fatalf("the other project: %d, want a hit", code)
	}
	c.ok(t, "PUT", "/v1/config/project/cache.share_projects?id="+b.ID, map[string]any{"value": false}, nil)
	if code := do("GET", other, ""); code != http.StatusNotFound {
		t.Errorf("after it stopped sharing: %d, want a miss", code)
	}
	var v struct {
		Sharing    bool
		SharingOff string
	}
	c.ok(t, "GET", "/v1/projects/"+b.ID+"/tool-caches", nil, &v)
	if v.Sharing || v.SharingOff != "project" {
		t.Errorf("the other project says %+v", v)
	}
}

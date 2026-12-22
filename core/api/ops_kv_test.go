package api_test

import (
	"bufio"
	"bytes"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// Every key-value route answers (the Huma embedded-input gotcha would 404
// them): read, write, conditional write, list with previews, expire, delete,
// clear with confirmation, export and import, the connection's token on the
// data API, and rotation revoking it.
func TestKVAPI(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("shop")
	env := p.Environment.ID
	owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{
		"name": "sessions", "kind": "kv", "config": map[string]any{"valueMaxBytes": 1000}}}, nil)
	owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	id := resourcesOrDraft(owner, env)["sessions"]
	if id == "" {
		t.Fatal("the key-value store was not created")
	}
	base := "/v1/kv/" + id

	var view struct {
		ID, Name, Store string
		Capabilities    struct{ OrderedList, Watch, Cas bool }
		Settings        struct{ ValueMaxBytes uint64 }
	}
	owner.ok("GET", base, nil, &view)
	if view.ID != id || view.Store != "builtin" || !view.Capabilities.OrderedList || !view.Capabilities.Watch || view.Settings.ValueMaxBytes != 1000 {
		t.Fatalf("view: %+v", view)
	}

	var w struct{ Version uint64 }
	owner.ok("PUT", base+"/value", map[string]any{"key": "user/1", "text": `{"name":"ada"}`}, &w)
	owner.ok("PUT", base+"/value", map[string]any{"key": "user/2", "text": "plain", "ttlMs": 60_000}, nil)
	owner.fails(412, "version_mismatch", "PUT", base+"/value", map[string]any{"key": "user/1", "text": "x", "ifVersion": w.Version + 100})
	owner.fails(412, "version_mismatch", "PUT", base+"/value", map[string]any{"key": "user/1", "text": "x", "ifAbsent": true})
	owner.fails(413, "value_too_large", "PUT", base+"/value", map[string]any{"key": "big", "text": strings.Repeat("x", 1001)})
	owner.fails(400, "invalid_key", "PUT", base+"/value", map[string]any{"key": strings.Repeat("k", 4096), "text": "x"})

	var v struct {
		Value       map[string]any
		ContentType string
		Version     uint64
	}
	owner.ok("GET", base+"/value?key=user/1", nil, &v)
	if v.Value["name"] != "ada" || v.ContentType != "application/json" || v.Version != w.Version {
		t.Errorf("value: %+v", v)
	}
	owner.fails(404, "not_found", "GET", base+"/value?key=nope", nil)

	var page struct {
		Items []struct {
			Key, Preview string
			ExpiresAt    *string
		}
		Next string
	}
	owner.ok("GET", base+"/keys?prefix=user/&limit=1&preview=3", nil, &page)
	if len(page.Items) != 1 || page.Items[0].Preview != `{"n…` || page.Next == "" {
		t.Fatalf("keys page 1: %+v", page)
	}
	owner.ok("GET", base+"/keys?prefix=user/&cursor="+url.QueryEscape(page.Next), nil, &page)
	if len(page.Items) != 1 || page.Items[0].Key != "user/2" || page.Items[0].ExpiresAt == nil {
		t.Errorf("keys page 2: %+v", page)
	}

	owner.ok("POST", base+"/expire", map[string]any{"key": "user/2", "ttlMs": 0}, nil)
	owner.fails(404, "not_found", "POST", base+"/expire", map[string]any{"key": "nope", "ttlMs": 1000})

	var count struct{ Count uint64 }
	owner.ok("POST", base+"/delete", map[string]any{"keys": []string{"user/2", "never-there"}}, &count)
	if count.Count != 1 {
		t.Errorf("delete count: %d, want 1", count.Count)
	}

	owner.ok("PUT", base+"/value", map[string]any{"ns": "t1", "key": "a", "text": "1"}, nil)
	owner.ok("PUT", base+"/value", map[string]any{"ns": "t1", "key": "b", "text": "2"}, nil)
	owner.fails(400, "confirm_required", "POST", base+"/clear", map[string]any{"ns": "t1", "confirm": "nope"})
	owner.ok("POST", base+"/clear", map[string]any{"ns": "t1", "confirm": "sessions"}, &count)
	if count.Count != 2 {
		t.Errorf("clear count: %d", count.Count)
	}

	res, body := owner.raw("GET", base+"/export", nil)
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "application/x-ndjson" || !strings.Contains(res.Header.Get("Content-Disposition"), "sessions.ndjson") {
		t.Fatalf("export: %d %v %s", res.StatusCode, res.Header, body)
	}
	if n := countLines(body); n != 1 {
		t.Errorf("export lines: %d (%s)", n, body)
	}
	res, body = owner.raw("POST", base+"/import?ns=imported", bytes.NewReader(append(body, []byte("not json\n")...)))
	if res.StatusCode != 200 || !strings.Contains(string(body), `"count":1`) || !strings.Contains(string(body), `"line":2`) {
		t.Errorf("import: %d %s", res.StatusCode, body)
	}

	var conn struct{ URL, Token, ReadToken string }
	owner.ok("GET", base+"/connection", nil, &conn)
	if !strings.HasSuffix(conn.URL, "/v1/data/kv/"+id) || !strings.HasPrefix(conn.Token, "kdt_") || conn.ReadToken == conn.Token {
		t.Fatalf("connection: %+v", conn)
	}
	data := func(tok, method, path, body string) int {
		req, _ := http.NewRequest(method, h.srv.URL+"/v1/data/kv/"+id+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	if code := data(conn.Token, "GET", "/keys/user/1", ""); code != 200 {
		t.Errorf("the connection's token on the data API: %d", code)
	}
	if code := data(conn.ReadToken, "PUT", "/keys/user/1", "x"); code != http.StatusForbidden {
		t.Errorf("the read token writes: %d", code)
	}

	owner.fails(400, "confirm_required", "POST", base+"/rotate", map[string]any{"confirm": "x"})
	var rot struct{ Generation int64 }
	owner.ok("POST", base+"/rotate", map[string]any{"confirm": "sessions"}, &rot)
	if rot.Generation != 1 {
		t.Errorf("rotation: %+v", rot)
	}
	if code := data(conn.Token, "GET", "/keys/user/1", ""); code != http.StatusUnauthorized {
		t.Errorf("a rotated token: %d, want 401", code)
	}
}

func countLines(b []byte) int {
	n := 0
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		if len(bytes.TrimSpace(sc.Bytes())) > 0 {
			n++
		}
	}
	return n
}

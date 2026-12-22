package parity

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// P4 WASM functions, phase W3 (D358): a component that runs in the real
// runner reads a key and writes an object with the token Kild gave it.

func TestFunctionsWasmServices(t *testing.T) {
	c := item(t, "functions.wasm_services")
	p := newProject(t, c)
	p.create(t, map[string]any{"name": "sessions", "kind": "kv", "config": map[string]any{}})
	p.create(t, map[string]any{"name": "private", "kind": "kv", "config": map[string]any{}})
	bucket := p.create(t, map[string]any{"name": "media", "kind": "bucket"})
	p.apply(t, false, "parity: services")
	p.waitBucket(t, bucket)
	v := putWasm(t, c, newFunction(t, p, "reader", wasmRunner(t, c), true), guest(t, "probe"))
	p.update(t, v.ID, map[string]any{"variables": map[string]any{"KV": "${{ sessions.KV_TOKEN }}", "BUCKET": "${{ media.BUCKET }}"}})
	p.apply(t, false, "parity: connect")

	pub := newClient(c.base)
	ask := func(method, path string, body any) (status int, answer string) { // the body goes as JSON
		t.Helper()
		code, _, raw, err := pub.raw(method, "/fn/"+v.ID+"/data?"+path, body)
		var res struct {
			Status      int
			Body, Error string
		}
		if err == nil && code == 200 {
			err = json.Unmarshal(raw, &res)
		}
		if err != nil || code != 200 {
			t.Fatalf("%s %s: %d %s %v", method, path, code, raw, err)
		}
		return res.Status, res.Body + res.Error
	}
	var last string
	eventually(t, func() string { return "the function never wrote its key: " + last }, func() bool {
		status, body := ask("PUT", "/v1/data/kv/sessions/keys/greeting", "hello")
		last = fmt.Sprint(status, " ", body)
		return status/100 == 2
	})
	if status, body := ask("GET", "/v1/data/kv/sessions/keys/greeting", nil); status != 200 || body != `"hello"` {
		t.Errorf("reading it back: %d %s", status, body)
	}
	if status, body := ask("PUT", "/v1/data/buckets/media/objects/notes/one.txt", "from a function"); status/100 != 2 {
		t.Errorf("writing an object: %d %s", status, body)
	}
	if status, body := ask("GET", "/v1/data/buckets/media/objects/notes/one.txt", nil); status != 200 || body != `"from a function"` {
		t.Errorf("reading the object: %d %s", status, body)
	}

	// Outside its connections, and on the rest of the API: refused.
	if status, body := ask("GET", "/v1/data/kv/private/keys/a", nil); status != 403 || !strings.Contains(body, "not connected to private") {
		t.Errorf("a store it is not connected to: %d %s", status, body)
	}
	if status, body := ask("GET", "/v1/projects", nil); status != 404 {
		t.Errorf("the rest of the API: %d %s", status, body)
	}
	// The token opens nothing from outside the function, and its page never shows it.
	_, _, token, err := pub.raw("GET", "/fn/"+v.ID+"/env?KILD_TOKEN", nil)
	if err != nil || !strings.HasPrefix(string(token), "kdt_") {
		t.Fatalf("KILD_TOKEN: %q %v", token, err)
	}
	thief := newClient(c.base)
	thief.token = string(token)
	if status, _, body, err := thief.raw("GET", "/v1/data/kv/sessions/keys/greeting", nil); err != nil || status != 403 || !strings.Contains(string(body), "token_inside_only") {
		t.Errorf("the token at the public address: %d %s %v", status, body, err)
	}
	status, _, page, err := c.raw("GET", "/v1/functions/"+url.PathEscape(v.ID)+"/connections", nil)
	if err != nil || status != 200 || strings.Contains(string(page), "kdt_") || !strings.Contains(string(page), `"sessions"`) {
		t.Errorf("its connections: %d %s %v", status, page, err)
	}

	// The line goes, and so does the right, without a deployment.
	p.update(t, v.ID, map[string]any{"variables": map[string]any{"KV": nil}})
	p.apply(t, false, "parity: disconnect")
	if status, body := ask("GET", "/v1/data/kv/sessions/keys/greeting", nil); status != 403 {
		t.Errorf("after the line is gone: %d %s", status, body)
	}
}

package parity

import (
	"strconv"
	"strings"
	"testing"
)

// P3b key-value stores (docs/30, kv builder, D271-D274): a service and a
// function are connected to one store by referencing its URL and tokens
// (sealed in previews); what the service's token writes through the data API
// the function's read-only token reads back, with its version; a conditional
// write with a stale version is refused; the read token never writes, and
// neither token opens another store.

func TestKVServiceWritesFunctionReads(t *testing.T) {
	c := item(t, "kv.write-and-read")
	p := newProject(t, c)
	runner, _, _ := runnerOf(t, c, "f/fake")
	fn := newFunction(t, p, "reader", runner, false)
	sessions := p.create(t, map[string]any{"name": "sessions", "kind": "kv", "config": map[string]any{}})
	other := p.create(t, map[string]any{"name": "cache_kv", "kind": "kv", "config": map[string]any{}})
	api := p.service(t, "api", nil, map[string]string{
		"SESSIONS_KV_URL":   "${{ sessions.KV_URL }}",
		"SESSIONS_KV_TOKEN": "${{ sessions.KV_TOKEN }}",
	})
	p.setVars(t, fn.ID, map[string]string{
		"SESSIONS_KV_URL":   "${{ sessions.KV_URL }}",
		"SESSIONS_KV_TOKEN": "${{ sessions.KV_READ_TOKEN }}",
	})
	p.apply(t, false, "parity: key-value")

	got, warnings := p.resolved(t, api)
	if u := got["SESSIONS_KV_URL"]; !strings.HasSuffix(u.Value, "/v1/data/kv/"+sessions) || u.Secret {
		t.Fatalf("SESSIONS_KV_URL %+v (warnings %v): want the data API address of %s", u, warnings, sessions)
	}
	if tok := got["SESSIONS_KV_TOKEN"]; !tok.Secret || tok.Value != "" {
		t.Fatalf("SESSIONS_KV_TOKEN %+v: want it sealed", tok)
	}
	if tok := func() resolvedVar { g, _ := p.resolved(t, fn.ID); return g["SESSIONS_KV_TOKEN"] }(); !tok.Secret || tok.Value != "" {
		t.Fatalf("the function's SESSIONS_KV_TOKEN %+v: want the read token, sealed", tok)
	}

	var conn struct{ URL, Token, ReadToken string }
	c.ok(t, "GET", "/v1/kv/"+sessions+"/connection", nil, &conn)
	_, path, ok := strings.Cut(conn.URL, "/v1/data/")
	if !ok || !strings.HasPrefix(conn.Token, "kdt_") || !strings.HasPrefix(conn.ReadToken, "kdt_") {
		t.Fatalf("connection %+v: want a data API URL and kdt_ tokens", conn)
	}
	base := "/v1/data/" + path

	// The service writes.
	var put struct{ Version uint64 }
	eventually(t, func() string { return "writing to sessions never succeeded" }, func() bool {
		return c.call("PUT", base+"/keys/user/42", map[string]any{"name": "ada"}, &put, "Authorization: Bearer "+conn.Token) == nil && put.Version > 0
	})
	// The function's read-only token reads it back.
	var val struct{ Name string }
	if err := c.call("GET", base+"/keys/user/42", nil, &val, "Authorization: Bearer "+conn.ReadToken); err != nil || val.Name != "ada" {
		t.Fatalf("read back: %+v %v", val, err)
	}
	// A stale version is refused and nothing changes.
	if code, _, b, err := c.raw("PUT", base+"/keys/user/42", map[string]any{"name": "eve"}, "Authorization: Bearer "+conn.Token, `If-Match: "`+strconv.FormatUint(put.Version+1000, 10)+`"`); err != nil || code != 412 {
		t.Errorf("stale If-Match: %d %s %v, want 412", code, b, err)
	}
	// The read token never writes; neither token opens another store.
	if code, _, b, err := c.raw("PUT", base+"/keys/x", map[string]any{}, "Authorization: Bearer "+conn.ReadToken); err != nil || code != 403 {
		t.Errorf("write with the read token: %d %s %v, want 403", code, b, err)
	}
	if code, _, b, err := c.raw("GET", "/v1/data/kv/"+other+"/keys/user/42", nil, "Authorization: Bearer "+conn.Token); err != nil || code != 403 {
		t.Errorf("sessions' token on cache_kv: %d %s %v, want 403", code, b, err)
	}
}

package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type backend struct{ calls []string }

func (b *backend) Tools(context.Context) ([]Tool, error) {
	return []Tool{{Name: "get-time", Description: "The time.", InputSchema: json.RawMessage(`{"type":"object"}`), Annotations: &Annotations{ReadOnlyHint: true}}}, nil
}

func (b *backend) Call(_ context.Context, name string, args json.RawMessage) (*Result, error) {
	if name != "get-time" {
		return nil, &UnknownToolError{Name: name}
	}
	b.calls = append(b.calls, string(args))
	return &Result{Text: "12:00", Structured: map[string]any{"time": "12:00"}}, nil
}

func post(t *testing.T, b Backend, method string, body string, headers map[string]string) (int, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(method, "/mcp", strings.NewReader(body))
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	Serve(w, r, b, Info{Name: "kild", Version: "test", TTLMs: 1000}, 1<<20)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func modern(method, name string) map[string]string {
	h := map[string]string{"MCP-Protocol-Version": Modern, "Mcp-Method": method}
	if name != "" {
		h["Mcp-Name"] = name
	}
	return h
}

func TestServe(t *testing.T) {
	b := &backend{}
	// Stateless 2026-07-28: discover, list, call, with the routing headers.
	code, out := post(t, b, http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"server/discover"}`, modern("server/discover", ""))
	if res, _ := out["result"].(map[string]any); code != 200 || res["resultType"] != "complete" {
		t.Fatalf("discover: %d %v", code, out)
	}
	code, out = post(t, b, http.MethodPost, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, modern("tools/list", ""))
	if res, _ := out["result"].(map[string]any); code != 200 || len(res["tools"].([]any)) != 1 {
		t.Fatalf("tools/list: %d %v", code, out)
	}
	code, out = post(t, b, http.MethodPost, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get-time","arguments":{"tz":"UTC"}}}`, modern("tools/call", "get-time"))
	res, _ := out["result"].(map[string]any)
	if code != 200 || res["isError"] != false || res["structuredContent"] == nil || len(b.calls) != 1 || b.calls[0] != `{"tz":"UTC"}` {
		t.Fatalf("tools/call: %d %v %v", code, out, b.calls)
	}
	// Base64-encoded Mcp-Name works too.
	if code, out = post(t, b, http.MethodPost, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"get-time"}}`,
		modern("tools/call", "=?base64?Z2V0LXRpbWU=?=")); code != 200 || out["error"] != nil {
		t.Fatalf("base64 Mcp-Name: %d %v", code, out)
	}

	// Errors: header mismatch, unknown tool, unknown method, unsupported version.
	code, out = post(t, b, http.MethodPost, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"get-time"}}`, modern("tools/call", "other"))
	if e, _ := out["error"].(map[string]any); code != 400 || e["code"] != float64(CodeHeaderMismatch) {
		t.Fatalf("mismatch: %d %v", code, out)
	}
	code, out = post(t, b, http.MethodPost, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"nope"}}`, modern("tools/call", "nope"))
	if e, _ := out["error"].(map[string]any); code != 200 || e["code"] != float64(CodeInvalidParams) {
		t.Fatalf("unknown tool: %d %v", code, out)
	}
	code, out = post(t, b, http.MethodPost, `{"jsonrpc":"2.0","id":7,"method":"bogus"}`, modern("bogus", ""))
	if e, _ := out["error"].(map[string]any); code != 404 || e["code"] != float64(CodeMethodNotFound) {
		t.Fatalf("unknown method: %d %v", code, out)
	}
	code, out = post(t, b, http.MethodPost, `{"jsonrpc":"2.0","id":8,"method":"tools/list"}`, map[string]string{"MCP-Protocol-Version": "1999-01-01"})
	if e, _ := out["error"].(map[string]any); code != 400 || e["code"] != float64(CodeUnsupported) {
		t.Fatalf("unsupported version: %d %v", code, out)
	}

	// Legacy clients: initialize, no routing headers needed.
	code, out = post(t, b, http.MethodPost, `{"jsonrpc":"2.0","id":9,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`, nil)
	if res, _ := out["result"].(map[string]any); code != 200 || res["protocolVersion"] != "2025-06-18" {
		t.Fatalf("initialize: %d %v", code, out)
	}
	if code, out = post(t, b, http.MethodPost, `{"jsonrpc":"2.0","id":10,"method":"tools/list"}`, map[string]string{"MCP-Protocol-Version": Legacy}); code != 200 || out["error"] != nil {
		t.Fatalf("legacy tools/list: %d %v", code, out)
	}
	// Notifications are accepted, GET is not served.
	if code, _ = post(t, b, http.MethodPost, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil); code != 202 {
		t.Fatalf("notification: %d", code)
	}
	if code, _ = post(t, b, http.MethodGet, ``, nil); code != 405 {
		t.Fatalf("GET: %d", code)
	}
}

package api_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// upload POSTs a file as the raw body, like the composer does.
func (c *client) upload(name string, data []byte) (*http.Response, map[string]any) {
	c.h.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, c.h.srv.URL+"/v1/assistant/attachments?name="+url.QueryEscape(name), bytes.NewReader(data))
	for k, v := range c.hdr {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	res, err := c.hc.Do(req)
	if err != nil {
		c.h.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var out map[string]any
	raw, _ := io.ReadAll(res.Body)
	_ = json.Unmarshal(raw, &out)
	return res, out
}

func TestAssistantAttachmentsThroughAPI(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	other := h.user(owner, "other@example.com", "user")

	res, a := owner.upload("notes.md", []byte("# Notes\nline two\n"))
	if res.StatusCode != http.StatusCreated || a["kind"] != "text" || a["lines"] != float64(2) || a["inline"] != true {
		t.Fatalf("upload: %d %v", res.StatusCode, a)
	}
	id, _ := a["id"].(string)

	res, p := owner.upload("tool.exe", []byte("MZ"))
	if res.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(p["detail"].(string), "assistant.attachments.types") {
		t.Fatalf("exe: %d %v", res.StatusCode, p)
	}
	res, p = owner.upload("fake.png", []byte("not an image"))
	if res.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(p["detail"].(string), "named like an image") {
		t.Fatalf("fake png: %d %v", res.StatusCode, p)
	}

	got := owner.do("GET", "/v1/assistant/attachments/"+id+"/content", nil, nil)
	body, _ := io.ReadAll(got.Body)
	if got.StatusCode != 200 || string(body) != "# Notes\nline two\n" || got.Header.Get("X-Content-Type-Options") != "nosniff" ||
		!strings.Contains(got.Header.Get("Content-Security-Policy"), "sandbox") || !strings.HasPrefix(got.Header.Get("Content-Type"), "text/plain") {
		t.Fatalf("content: %d %q %v", got.StatusCode, body, got.Header)
	}
	other.fails(404, "not_found", "GET", "/v1/assistant/attachments/"+id+"/content", nil)
	other.fails(404, "not_found", "GET", "/v1/assistant/attachments/"+id, nil)

	var list struct{ Items []map[string]any }
	owner.ok("GET", "/v1/assistant/attachments", nil, &list)
	if len(list.Items) != 1 || list.Items[0]["id"] != id {
		t.Fatalf("list: %v", list.Items)
	}
	owner.ok("DELETE", "/v1/assistant/attachments/"+id, nil, nil)
	owner.fails(404, "not_found", "GET", "/v1/assistant/attachments/"+id, nil)
}

package api_test

// Attacks on the address that takes errors from SDKs, by everybody on the internet and by whoever has a key: every
// visitor of a page with the SDK does.

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/domain"
)

// TestAttackWithoutKey: the number of a service is in its pages and never changes. Whoever has no key that works takes
// nothing from those who have: no errors per second and no place.
func TestAttackWithoutKey(t *testing.T) {
	h := newHarness(t)
	k := h.sdkService()
	ended := k.DSN
	k.change(map[string]any{"renew": true, "endOld": true})
	var z bytes.Buffer
	w := gzip.NewWriter(&z)
	_, _ = w.Write(make([]byte, 9<<20))
	_ = w.Close()
	for name, x := range map[string]struct {
		n    int
		body []byte
		enc  string
	}{
		"ten requests without a key":                {10, []byte("x"), ""},
		"one of nine kilobytes, unpacked nine MB":   {1, z.Bytes(), "gzip"},
		"ten with a key that was ended, in the DSN": {10, append([]byte(`{"dsn":"`+ended+`"}`), anError("no")[2:]...), ""},
	} {
		h.set("issues.sdk.rate", 10_000) // full again
		time.Sleep(10 * time.Millisecond)
		h.set("issues.sdk.burst", 6)
		h.set("issues.sdk.rate", 1)
		for range x.n {
			if res, body := h.sends("POST", k.at("envelope"), x.body, "Content-Encoding: "+x.enc); res.StatusCode == 200 {
				t.Fatal(name, body)
			}
		}
		if res, body := h.sends("POST", k.at("envelope")+"?sentry_key="+k.Key, anError("mine")); res.StatusCode != 200 {
			t.Errorf("after %s an error with the right key is refused: %d %s", name, res.StatusCode, body)
		}
	}

	h.set("issues.sdk.rate", 10_000)
	h.set("issues.sdk.parallel", 4) // one per service
	conn, err := net.Dial("tcp", h.srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: kild\r\nContent-Length: 100\r\n\r\nx", k.at("envelope"))
	for range 10 {
		time.Sleep(20 * time.Millisecond)
		if res, body := h.sends("POST", k.at("envelope")+"?sentry_key="+k.Key, anError("mine")); res.StatusCode != 200 {
			t.Fatalf("while a slow request without a key waits, an error with the right key is refused: %d %s", res.StatusCode, body)
		}
	}
}

// TestAttackForwardedFor: a proxy adds the address it saw at the end of the header. What stands before it came from the visitor.
func TestAttackForwardedFor(t *testing.T) {
	h := newHarness(t)
	k := h.sdkService()
	h.set("server.http.trust_forwarded", true)
	h.set("issues.sdk.address_burst", 3)
	h.set("issues.sdk.address_rate", 1)
	for name, forged := range map[string]func(int) string{
		"a private address":     func(int) string { return "10.0.0.7" },
		"another one each time": func(i int) string { return fmt.Sprintf("198.51.100.%d", i+1) },
	} {
		limited := 0
		for i := range 10 {
			if res, _ := h.sends("POST", k.at("envelope")+"?sentry_key="+k.Key, anError("a"), "X-Forwarded-For: "+forged(i)+", 203.0.113.9"); res.StatusCode == 429 {
				limited++
			}
		}
		if limited < 5 {
			t.Errorf("a visitor who writes %s into the header is limited %d times of 10", name, limited)
		}
	}
}

// TestAttackSlowUploads: somebody who may edit one project does not stop the uploads of another one.
func TestAttackSlowUploads(t *testing.T) {
	h := newHarness(t)
	k := h.sdkService()
	other := k.owner.project("other")
	service, _ := k.owner.stageService(other.Environment.ID, "web")
	k.owner.ok("POST", "/v1/environments/"+other.Environment.ID+"/changeset/apply", map[string]any{"deploy": true}, nil)
	dep := k.owner.waitStatus(other.Environment.ID, service, func(s statusOut) bool { return s.State == "active" }).DeploymentID
	at := func(dep string) string { return h.srv.URL + "/v1/deployments/" + dep + "/sourcemaps?path=/a.js" }
	editor, _ := h.member(k.owner, k.p, "eve@example.com", domain.ProjectEditor)
	for range 4 {
		r, w := io.Pipe()
		defer func() { _ = w.CloseWithError(io.ErrUnexpectedEOF) }()
		go func() {
			if res, err := editor.hc.Post(at(k.dep), "application/json", r); err == nil {
				_ = res.Body.Close()
			}
		}()
		_, _ = w.Write([]byte("{"))
	}
	time.Sleep(300 * time.Millisecond) // they are at the server
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", at(dep), strings.NewReader(`{"version":3,"sources":["a.ts"],"names":[],"mappings":"AAAA"}`))
	res, err := k.owner.hc.Do(req)
	if err != nil {
		t.Fatal("a source map of another project waits for uploads that never end:", err)
	}
	if _ = res.Body.Close(); res.StatusCode != 200 {
		t.Fatal(res.StatusCode)
	}
}

// TestAttackOtherProject: a member of one project gets nothing of another one: not its errors and lines of code, not
// the names of its source maps, not its key.
func TestAttackOtherProject(t *testing.T) {
	h := newHarness(t)
	k := h.sdkService()
	h.sends("POST", k.at("envelope")+"?sentry_key="+k.Key, anError("mine"))
	i := k.wait("the error", func(p issuePage) bool { return len(p.Items) == 1 }).Items[0]
	other := k.owner.project("other")
	eve, _ := h.member(k.owner, other, "eve@example.com", domain.ProjectOwner)
	own := "/v1/projects/" + other.Project.ID + "/issues"
	for _, base := range []string{k.base, own} {
		eve.fails(404, "", "GET", base+"/"+i.ID, nil)
		eve.fails(404, "", "GET", base+"/"+i.ID+"/events", nil)
		eve.fails(404, "", "PATCH", base+"/"+i.ID, map[string]any{"status": "resolved"})
		eve.fails(404, "", "POST", base+"/bulk", map[string]any{"ids": []string{i.ID}, "change": map[string]any{"status": "resolved"}})
	}
	maps := "/v1/deployments/" + k.dep + "/sourcemaps"
	eve.fails(404, "", "GET", maps, nil)
	eve.fails(404, "", "POST", maps+"?path=/a.js", map[string]any{"version": 3, "sources": []string{"a"}, "mappings": "AAAA"})
	eve.fails(404, "", "GET", k.path, nil)
	eve.fails(404, "", "POST", k.path, map[string]any{"enabled": false})
	if res, body := h.sends("POST", k.at("envelope")+"?sentry_key="+k.Key, anError("mine")); res.StatusCode != 200 {
		t.Fatal(res.StatusCode, body)
	}
}

// TestAttackAnswers: nothing of a request comes back in the answer, in a header or in the body.
func TestAttackAnswers(t *testing.T) {
	h := newHarness(t)
	k := h.sdkService()
	const evil = `evil"><script>`
	want := []string{"Access-Control-Allow-Origin", "Access-Control-Expose-Headers", "Cache-Control", "Content-Length", "Content-Type", "Cross-Origin-Resource-Policy", "Date",
		"Retry-After", "Vary", "X-Content-Type-Options", "X-Sentry-Error", "X-Sentry-Rate-Limits"}
	key := "?sentry_key=" + k.Key + "&x=" + "evil"
	for name, x := range map[string]struct {
		path, enc string
		body      []byte
	}{
		"an id":        {k.at("envelope") + key, "", envelopeOf(`{"event_id":"../../` + strings.ReplaceAll(evil, `"`, `\"`) + `","message":"evil"}`)},
		"an id of PHP": {k.at("envelope") + key, "", []byte(`{"event_id":"` + strings.Repeat("evil", 1000) + "\"}\n{\"type\":\"event\"}\n{\"message\":\"x\"}")},
		"a key":        {k.at("envelope") + "?sentry_key=evil", "", anError("x")},
		"an encoding":  {k.at("store") + key, "evil", []byte(`{}`)},
		"not JSON":     {k.at("store") + key, "", []byte(evil)},
		"a number":     {"/api/evil/envelope/" + key, "", anError("x")},
	} {
		res, body := h.sends("POST", x.path, x.body, "Origin: https://evil.example", "Content-Encoding: "+x.enc, "Content-Type: text/html")
		if strings.Contains(body, "evil") || !strings.Contains(res.Header.Get("Content-Type"), "json") {
			t.Errorf("%s: %s %s", name, res.Header.Get("Content-Type"), body)
		}
		for h, v := range res.Header {
			if !slices.Contains(want, h) || strings.Contains(strings.Join(v, " "), "evil") {
				t.Errorf("%s: %s: %v", name, h, v)
			}
		}
	}
}

// TestKeyRenewedTwice: the key that everything deployed has works for issues.sdk.key_overlap after it was renewed, also
// when somebody runs the command again.
func TestKeyRenewedTwice(t *testing.T) {
	h := newHarness(t)
	k := h.sdkService()
	deployed := k.Key
	k.change(map[string]any{"renew": true})
	k.owner.do("POST", k.path, map[string]any{"renew": true}, nil) // refused would be fine too
	if res, body := h.sends("POST", k.at("envelope")+"?sentry_key="+deployed, anError("a")); res.StatusCode != 200 {
		t.Fatal(res.StatusCode, body)
	}
}

// TestOriginsAsTyped: an origin that is taken is one that a browser sends.
func TestOriginsAsTyped(t *testing.T) {
	h := newHarness(t)
	k := h.sdkService()
	for typed, sent := range map[string]string{
		"https://shop.example.com:443":    "https://shop.example.com",
		"https://b\u00fccher.example.com": "https://xn--bcher-kva.example.com",
	} {
		if res := k.owner.do("POST", k.path, map[string]any{"origins": []string{typed}}, nil); res.StatusCode != 200 {
			continue // and says why
		}
		if res, body := h.sends("POST", k.at("envelope")+"?sentry_key="+k.Key, anError("a"), "Origin: "+sent); res.StatusCode != 200 {
			t.Errorf("%s was taken, and its pages are refused: %d %s", typed, res.StatusCode, body)
		}
	}
}

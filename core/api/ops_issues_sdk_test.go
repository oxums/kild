package api_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/registry"
)

type errorsKey struct {
	Enabled, CanEdit         bool
	DSN, Address, Key        string
	Number                   int64
	OldKeyUntil              time.Time
	Origins, Warnings        []string
	Counts                   struct{ Received, Ignored, Limited, Refused, Broken int64 }
	path, base, service, dep string
	owner                    *client
	p                        created
}

const kildAddress = "https://kild.example.com"

// sdkService is a running service that takes errors.
func (h *harness) sdkService() *errorsKey {
	h.t.Helper()
	h.set("issues.flush.interval", 200)
	h.set("issues.join.wait", 200)
	h.set("server.public_url", kildAddress)
	h.fakes()
	k := &errorsKey{owner: h.setupOwner()}
	k.p = k.owner.project("shop")
	env := k.p.Environment.ID
	k.service, _ = k.owner.stageService(env, "web")
	k.owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": true}, nil)
	k.dep = k.owner.waitStatus(env, k.service, func(s statusOut) bool { return s.State == "active" }).DeploymentID
	k.path, k.base = "/v1/services/"+k.service+"/errors-key", "/v1/projects/"+k.p.Project.ID+"/issues"
	k.change(map[string]any{"enabled": true})
	return k
}

func (k *errorsKey) change(in map[string]any) {
	k.owner.h.t.Helper()
	k.Origins, k.Warnings, k.OldKeyUntil = nil, nil, time.Time{}
	k.owner.ok("POST", k.path, in, k)
}

func (k *errorsKey) read() *errorsKey {
	k.owner.h.t.Helper()
	k.Origins, k.Warnings, k.OldKeyUntil, k.DSN = nil, nil, time.Time{}, ""
	k.owner.ok("GET", k.path, nil, k)
	return k
}

func (k *errorsKey) at(what string) string {
	return "/api/" + strconv.FormatInt(k.Number, 10) + "/" + what + "/"
}

// sends is an SDK, or somebody who knows the address: no cookie, no token.
func (h *harness) sends(method, path string, body []byte, headers ...string) (*http.Response, string) {
	h.t.Helper()
	req, _ := http.NewRequest(method, h.srv.URL+path, bytes.NewReader(body))
	for _, x := range headers {
		k, v, _ := strings.Cut(x, ":")
		req.Header.Set(k, strings.TrimSpace(v))
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	if len(res.Cookies()) > 0 || res.Header.Get("Access-Control-Allow-Credentials") != "" {
		h.t.Errorf("%s %s: cookies or credentials: %v", method, path, res.Header)
	}
	return res, string(b)
}

func envelopeOf(event string) []byte {
	return []byte("{}\n{\"type\":\"event\"}\n" + event + "\n")
}

var sdkSeq int

// anError is an event of its own each time.
func anError(what string) []byte {
	sdkSeq++
	return envelopeOf(fmt.Sprintf(`{"event_id":"%032x","platform":"javascript","exception":{"values":[{"type":"TypeError","value":%q,"stacktrace":{"frames":[{"filename":"https://shop.example.com/a.js","function":%q,"lineno":1,"colno":1,"in_app":true}]}}]}}`, sdkSeq, what, what))
}

func recordedSDK(t *testing.T, file string) []byte {
	t.Helper()
	b, err := os.ReadFile("../issues/envelope/testdata/recorded/" + file)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (k *errorsKey) wait(what string, ok func(issuePage) bool) issuePage {
	return (&crashed{h: k.owner.h, owner: k.owner, base: k.base}).wait(what, "?status=all", ok)
}

// TestErrorsFromSDK: a Node app that only got another SENTRY_DSN, from the first error to the switch being off.
func TestErrorsFromSDK(t *testing.T) {
	h := newHarness(t)
	k := h.sdkService()
	if want := fmt.Sprintf("https://%s@kild.example.com/%d", k.Key, k.Number); k.DSN != want || !k.Enabled || !k.CanEdit || len(k.Warnings) != 0 || len(k.Key) != 32 {
		t.Fatalf("%+v", k)
	}
	q := "?sentry_version=7&sentry_key=" + k.Key + "&sentry_client=sentry.javascript.node%2F11.29.0"
	node := recordedSDK(t, "node-2.body")
	res, body := h.sends("POST", k.at("envelope")+q, node, "Content-Type: application/x-sentry-envelope")
	var got struct{ ID string }
	if _ = json.Unmarshal([]byte(body), &got); res.StatusCode != 200 || len(got.ID) != 32 {
		t.Fatal(res.StatusCode, body)
	}
	if l := res.Header.Get("X-Sentry-Rate-Limits"); !strings.HasPrefix(l, "3600:transaction;") || strings.Contains(l, "error") || strings.Contains(l, "default") {
		t.Errorf("what it should stop sending: %q", l)
	}
	i := k.wait("the error of Node", func(p issuePage) bool { return len(p.Items) == 1 }).Items[0]
	if i.Type != "TypeError" || i.Message != "Cannot read properties of undefined (reading 'name')" || !strings.HasSuffix(i.File, "/node/server.js") || i.ServiceID != k.service {
		t.Fatalf("%+v", i)
	}
	var d struct {
		Kind  string
		Trace struct {
			Exceptions []struct{ Frames []struct{ Function string } }
		}
		Latest struct {
			Stream string
			Report struct {
				SDK         string
				FromBrowser bool
				Breadcrumbs []struct{ Message string }
			}
		}
	}
	k.owner.ok("GET", k.base+"/"+i.ID, nil, &d)
	if d.Kind != "sdk" || d.Latest.Stream != "sdk" || d.Latest.Report.SDK != "sentry.javascript.node 11.29.0" || d.Latest.Report.FromBrowser || len(d.Latest.Report.Breadcrumbs) != 1 || d.Trace.Exceptions[0].Frames[0].Function != "findUser" {
		t.Fatalf("%+v", d)
	}

	// An SDK sends again when the answer got lost: the same event is one.
	h.sends("POST", k.at("envelope")+q, node)
	// The session it sends too is no error; the key may also be in the header or in the envelope, and an old SDK uses the other address.
	h.sends("POST", k.at("envelope")+q, recordedSDK(t, "node-1.body"))
	for name, r := range map[string][2]string{"in a header": {"X-Sentry-Auth: Sentry sentry_version=7, sentry_key=" + k.Key, ""}, "in the envelope": {"X-A: b", k.DSN}} {
		b := anError(name)
		if r[1] != "" {
			b = append([]byte(`{"dsn":"`+r[1]+`"}`), b[2:]...)
		}
		if res, body := h.sends("POST", k.at("envelope"), b, r[0]); res.StatusCode != 200 {
			t.Fatal(name, res.StatusCode, body)
		}
	}
	var z bytes.Buffer
	w := gzip.NewWriter(&z)
	_, _ = w.Write(bytes.SplitN(anError("by the older address"), []byte("\n"), 3)[2])
	_ = w.Close()
	if res, body := h.sends("POST", k.at("store")+q, z.Bytes(), "Content-Encoding: gzip"); res.StatusCode != 200 {
		t.Fatal(res.StatusCode, body)
	}
	p := k.wait("four errors", func(p issuePage) bool { return len(p.Items) == 4 })
	for _, x := range p.Items {
		if x.Count != 1 {
			t.Errorf("counted %d times: %+v", x.Count, x)
		}
	}
	if c := k.read().Counts; c.Received != 4 || c.Ignored != 1 || c.Refused != 0 {
		t.Fatalf("%+v", c)
	}

	// The key is nothing but that.
	for _, in := range [][2]string{{"Authorization: Bearer " + k.Key, ""}, {"X-Sentry-Auth: Sentry sentry_key=" + k.Key, ""}, {"X-A: b", "?sentry_key=" + k.Key + "&token=" + k.Key}} {
		for _, path := range []string{"/v1/session", "/v1/projects", k.base, k.path} {
			if res, body := h.sends("GET", path+in[1], nil, in[0]); res.StatusCode != 401 && (path != "/v1/session" || strings.Contains(body, "@")) {
				t.Errorf("the key opens %s: %d %s", path, res.StatusCode, body)
			}
		}
	}
	// And another service's is wrong here, however it is sent.
	for _, r := range [][]string{{q + "0"}, {"?sentry_key=" + strings.Repeat("0", 32)}, {""}, {"", "X-Sentry-Auth: Sentry sentry_key=x"}, {"?sentry_key="}} {
		if res, body := h.sends("POST", k.at("envelope")+strings.Replace(r[0], q+"0", "?sentry_key="+k.Key+"0", 1), anError("no"), r[1:]...); res.StatusCode != 403 || !strings.Contains(body, "wrong_key") {
			t.Errorf("%v: %d %s", r, res.StatusCode, body)
		}
	}
	if res, _ := h.sends("GET", k.at("envelope")+q, nil); res.StatusCode != 405 {
		t.Error("GET:", res.StatusCode)
	}

	// Renewed: both work, until the old one is ended.
	old := k.Key
	k.change(map[string]any{"renew": true})
	if k.Key == old || k.OldKeyUntil.Before(time.Now().Add(6*24*time.Hour)) {
		t.Fatalf("%+v", k)
	}
	send := func(key string) int {
		res, _ := h.sends("POST", k.at("envelope")+"?sentry_key="+key, anError("a"))
		return res.StatusCode
	}
	if send(old) != 200 || send(k.Key) != 200 {
		t.Fatal("after a renewal")
	}
	if k.change(map[string]any{"endOld": true}); send(old) != 403 || send(k.Key) != 200 || !k.OldKeyUntil.IsZero() {
		t.Fatal("the old key was ended")
	}

	// Off: the same answer as for a number nobody has.
	k.change(map[string]any{"enabled": false})
	_, nobody := h.sends("POST", "/api/1000000001/envelope/?sentry_key="+k.Key, anError("a"))
	if res, body := h.sends("POST", k.at("envelope")+"?sentry_key="+k.Key, anError("a")); res.StatusCode != 404 || body != nobody {
		t.Fatal(res.StatusCode, body, nobody)
	}
	key := k.Key
	if k.change(map[string]any{"enabled": true}); k.Key != key || send(key) != 200 {
		t.Fatal("on again it has another key")
	}
	// Changing it needs edit, reading it the project.
	viewer, _ := h.member(k.owner, k.p, "vera@example.com", domain.ProjectViewer)
	stranger, _ := h.member(k.owner, k.p, "sam@example.com", "")
	viewer.ok("GET", k.path, nil, nil)
	viewer.fails(403, "", "POST", k.path, map[string]any{"renew": true})
	stranger.fails(404, "", "GET", k.path, nil)
	stranger.fails(404, "", "POST", k.path, map[string]any{"renew": true})
}

// TestErrorsFromPages: other sites' pages may send errors and do nothing else, and a service can say which.
func TestErrorsFromPages(t *testing.T) {
	h := newHarness(t)
	k := h.sdkService()
	const shop = "https://shop.example.com"
	asks := func(path, origin string) *http.Response {
		res, _ := h.sends("OPTIONS", path, nil, "Origin: "+origin, "Access-Control-Request-Method: POST", "Access-Control-Request-Headers: x-sentry-auth, content-encoding")
		return res
	}
	res := asks(k.at("envelope"), shop)
	if res.StatusCode != 204 || res.Header.Get("Access-Control-Allow-Origin") != "*" || res.Header.Get("Access-Control-Allow-Methods") != "POST" || !strings.Contains(res.Header.Get("Access-Control-Allow-Headers"), "X-Sentry-Auth") {
		t.Fatal(res.StatusCode, res.Header)
	}
	for _, path := range []string{"/v1/projects", k.path, "/api/1000000001/envelope/", "/api/x/envelope/", "/api/" + strconv.FormatInt(k.Number, 10) + "/other/"} {
		if res := asks(path, shop); res.Header.Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("%s may be called by any page: %v", path, res.Header)
		}
	}
	q := "?sentry_key=" + k.Key
	send := func(origin string) *http.Response {
		res, _ := h.sends("POST", k.at("envelope")+q, anError("a"), "Origin: "+origin, "Content-Type: text/plain;charset=UTF-8", "Cookie: kild_session=x")
		return res
	}
	if res := send("https://anywhere.example.net"); res.StatusCode != 200 || res.Header.Get("Access-Control-Allow-Origin") != "*" || !strings.Contains(res.Header.Get("Access-Control-Expose-Headers"), "X-Sentry-Rate-Limits") {
		t.Fatal(res.StatusCode, res.Header)
	}
	k.change(map[string]any{"origins": []string{"HTTPS://Shop.example.com/", shop, "http://localhost:5173"}})
	if !slices.Equal(k.Origins, []string{shop, "http://localhost:5173"}) {
		t.Fatal(k.Origins)
	}
	for origin, want := range map[string]int{shop: 200, "http://localhost:5173": 200, kildAddress: 200, h.srv.URL: 200 /* its own page sends the test error */, "https://anywhere.example.net": 403, "http://shop.example.com": 403, "null": 403, shop + ".evil.example": 403} {
		res := send(origin)
		if res.StatusCode != want || (res.Header.Get("Access-Control-Allow-Origin") != "") != (want == 200) {
			t.Errorf("%s: %d %v", origin, res.StatusCode, res.Header)
		}
	}
	if res := asks(k.at("envelope"), "https://anywhere.example.net"); res.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Error("a page that may not send is told it may")
	}
	if res, _ := h.sends("POST", k.at("envelope")+q, anError("a")); res.StatusCode != 200 {
		t.Error("a server sends no origin:", res.StatusCode)
	}
	for _, bad := range []string{"shop.example.com", "https://*.example.com", shop + "/cart", "ftp://x", "null", "https://"} {
		if p := k.owner.fails(422, "bad_origin", "POST", k.path, map[string]any{"origins": []string{bad}}); !strings.Contains(p.Detail, "https://shop.example.com") {
			t.Errorf("%s: %s", bad, p.Detail)
		}
	}
}

// TestIngestLimits: what strangers send is stopped before it costs anything, and the SDK is told how long to wait.
func TestIngestLimits(t *testing.T) {
	h := newHarness(t)
	k := h.sdkService()
	at := k.at("envelope") + "?sentry_key=" + k.Key
	h.set("issues.sdk.max_body", 16<<10)
	h.set("issues.sdk.max_unpacked", 64<<10)
	h.set("issues.sdk.max_event", 16<<10)
	var bomb bytes.Buffer
	w := gzip.NewWriter(&bomb)
	for range 8 {
		_, _ = w.Write(make([]byte, 1<<20))
	}
	_ = w.Close()
	for name, c := range map[string]struct {
		body []byte
		enc  string
		want int
		code string
	}{
		"a large body":     {make([]byte, 17<<10), "", 413, "too_large"},
		"a bomb":           {bomb.Bytes(), "gzip", 413, "too_large"},
		"not an envelope":  {[]byte("hello"), "", 400, "not_an_envelope"},
		"nothing":          {nil, "", 400, "not_an_envelope"},
		"a broken gzip":    {[]byte("hello"), "gzip", 400, "not_an_envelope"},
		"an odd encoding":  {[]byte("hello"), "compress", 415, "unknown_encoding"},
		"two encodings":    {[]byte("hello"), "gzip, br", 415, "unknown_encoding"},
		"an event of text": {envelopeOf(`"x"`), "", 400, "not_an_envelope"},
	} {
		if res, body := h.sends("POST", at, c.body, "Content-Encoding: "+c.enc); res.StatusCode != c.want || !strings.Contains(body, `"`+c.code+`"`) {
			t.Errorf("%s: %d %s", name, res.StatusCode, body)
		}
	}
	if c := k.read().Counts; c.Broken != 8 || c.Received != 0 {
		t.Errorf("%+v", c)
	}

	// A body that never ends is given up, and its place is free again.
	h.set("issues.sdk.read_timeout", 5000)
	h.set("issues.sdk.parallel", 4) // one per service
	conn, err := net.Dial("tcp", h.srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: kild\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n", at)
	eventually(t, "a slow request to hold the only place", h.api.IssuesBeingRead) // a request that asks could take the place itself
	if res, body := h.sends("POST", at, anError("a")); res.StatusCode != 429 {
		t.Fatal(res.StatusCode, body)
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Minute))
	answer, _ := io.ReadAll(conn)
	if !strings.HasPrefix(string(answer), "HTTP/1.1 408") {
		t.Fatalf("%s", answer)
	}
	if res, body := h.sends("POST", at, anError("a")); res.StatusCode != 200 {
		t.Fatal(res.StatusCode, body)
	}
	h.set("issues.sdk.parallel", 64)

	// By visitor: one of them floods, the others go on.
	h.set("server.http.trust_forwarded", true)
	h.set("issues.sdk.address_burst", 3)
	h.set("issues.sdk.address_rate", 1)
	from := func(ip string) *http.Response {
		res, _ := h.sends("POST", at, anError("a"), "X-Forwarded-For: "+ip, "Origin: https://shop.example.com")
		return res
	}
	limited := 0
	for range 10 {
		if res := from("203.0.113.7"); res.StatusCode == 429 {
			limited++
			if s, _ := strconv.Atoi(res.Header.Get("Retry-After")); s < 1 || !strings.HasSuffix(res.Header.Get("X-Sentry-Rate-Limits"), ":error;default:key") || res.Header.Get("Access-Control-Allow-Origin") != "*" {
				t.Errorf("how long to wait: %v", res.Header)
			}
		}
	}
	if limited < 5 || from("203.0.113.8").StatusCode != 200 {
		t.Fatal("limited", limited)
	}
	limited = 0
	for i := range 10 { // a home has a whole /64
		if from(fmt.Sprintf("2001:db8:1:2::%x", i+1)).StatusCode == 429 {
			limited++
		}
	}
	if limited < 5 {
		t.Fatal("one network of IPv6: limited", limited)
	}
	for range 10 { // the services of this machine
		if from("10.0.0.7").StatusCode != 200 {
			t.Fatal("a private address has a limit per visitor")
		}
	}

	// By service, whoever sends.
	h.set("issues.sdk.burst", 5)
	h.set("issues.sdk.rate", 1)
	limited = 0
	for i := range 20 {
		if from(fmt.Sprintf("198.51.100.%d", i+1)).StatusCode == 429 {
			limited++
		}
	}
	if limited < 10 || k.read().Counts.Limited < 20 {
		t.Fatalf("limited %d, %+v", limited, k.Counts)
	}
}

// TestIngestTogether: many at once, for the race detector, while the key changes.
func TestIngestTogether(t *testing.T) {
	h := newHarness(t)
	k := h.sdkService()
	bodies := make([][]byte, 60)
	for i := range bodies {
		bodies[i] = anError("together")
	}
	at := k.at("envelope") + "?sentry_key=" + k.Key
	var wg sync.WaitGroup
	for _, b := range bodies {
		wg.Go(func() {
			res, err := http.Post(h.srv.URL+at, "text/plain", bytes.NewReader(b)) //nolint:noctx // the test server
			if err != nil {
				t.Error(err)
				return
			}
			_ = res.Body.Close()
			if res.StatusCode != 200 && res.StatusCode != 429 {
				t.Error(res.StatusCode)
			}
		})
	}
	k.change(map[string]any{"renew": true}) // the old one stays good
	for range 5 {
		k.change(map[string]any{"origins": []string{}})
	}
	wg.Wait()
	n := k.read().Counts.Received
	k.wait("all of them", func(p issuePage) bool { return len(p.Items) == 1 && p.Items[0].Count == n })
}

// TestDsnAddress: SDKs send to Kild, whatever address the service itself has and whoever may open that.
func TestDsnAddress(t *testing.T) {
	h := newHarness(t)
	k := h.sdkService()
	k.domain("shop.example.com")
	if k.read(); k.Address != kildAddress || !strings.Contains(k.DSN, "@kild.example.com/") || strings.Contains(k.DSN, "shop") || len(k.Warnings) != 0 {
		t.Fatalf("%+v", k)
	}
	h.set("issues.sdk.url", "https://errors.example.com/kild/") // where apps reach it, when that is another one
	if k.read(); k.DSN != fmt.Sprintf("https://%s@errors.example.com/kild/%d", k.Key, k.Number) {
		t.Fatal(k.DSN)
	}
	h.set("issues.sdk.url", "")
	h.set("server.public_url", "")
	if k.read(); k.DSN != "" || len(k.Warnings) != 1 || !strings.Contains(k.Warnings[0], "server.public_url") {
		t.Fatalf("an unknown address: %+v", k)
	}
	h.set("server.public_url", kildAddress)
	h.set("issues.enabled", false)
	if k.read(); len(k.Warnings) != 1 || !strings.Contains(k.Warnings[0], "issues.enabled") {
		t.Fatalf("%+v", k)
	}
	if res, _ := h.sends("POST", k.at("envelope")+"?sentry_key="+k.Key, anError("a")); res.StatusCode != 404 {
		t.Fatal(res.StatusCode)
	}
}

func (k *errorsKey) domain(host string) {
	k.owner.h.t.Helper()
	env := "/v1/environments/" + k.p.Environment.ID
	k.owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": k.service, "patch": map[string]any{"config": map[string]any{"domains": []map[string]any{{"kind": "custom", "host": host}}}}}, nil)
	k.owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)
}

// TestDsnMixedContent: browsers do not send from an https page to http, and nobody sees why nothing arrives.
func TestDsnMixedContent(t *testing.T) {
	h := newHarness(t)
	k := h.sdkService()
	h.set("server.public_url", "http://203.0.113.5:3000")
	if k.read(); len(k.Warnings) != 0 {
		t.Fatalf("without an address of its own it has no page: %v", k.Warnings)
	}
	k.domain("shop.example.com")
	if k.read(); len(k.Warnings) != 1 || !strings.Contains(k.Warnings[0], "mixed content") || !strings.HasPrefix(k.DSN, "http://") {
		t.Fatalf("%+v", k)
	}
	h.set("server.public_url", "http://localhost:3000")
	if k.read(); len(k.Warnings) != 1 || !strings.Contains(k.Warnings[0], "from this machine only") {
		t.Fatalf("%+v", k)
	}
	h.set("server.public_url", kildAddress)
	if k.read(); len(k.Warnings) != 0 {
		t.Fatalf("%+v", k)
	}
}

// site makes a static site next to the service and goes on with it.
func (k *errorsKey) site() string {
	k.owner.h.t.Helper()
	env := k.p.Environment.ID
	k.owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{"name": "Site", "kind": "static", "config": map[string]any{}}}, nil)
	k.owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	k.service = resourcesOrDraft(k.owner, env)["Site"]
	k.path = "/v1/services/" + k.service + "/errors-key"
	return k.service
}

func (k *errorsKey) deploySite(content map[string]string) string {
	k.owner.h.t.Helper()
	var files []map[string]any
	by := map[string]string{}
	for p, b := range content {
		files = append(files, map[string]any{"path": p, "hash": sha(b), "size": len(b)})
		by[sha(b)] = b
	}
	var u staticUploadOut
	k.owner.ok("POST", "/v1/static/"+k.service+"/deploys", map[string]any{"files": files}, &u)
	for _, m := range u.Missing {
		if got := k.owner.putBlob(m, u.Deploy, by[m]); got != http.StatusCreated {
			k.owner.h.t.Fatal(got)
		}
	}
	var c struct{ Deployment struct{ ID string } }
	k.owner.ok("POST", "/v1/static/"+k.service+"/deploys/"+u.Deploy+"/commit", nil, &c)
	if st := k.owner.waitDeployment(c.Deployment.ID); st != "active" {
		k.owner.h.t.Fatal(st)
	}
	return c.Deployment.ID
}

// TestRealBrowserSDK: a Vite app with the newest @sentry/browser throws in Chromium, and its issue shows the line of
// TypeScript, what was clicked before, and the page. testdata/browsersdk has the app; CI's job browser-sdk runs it.
func TestRealBrowserSDK(t *testing.T) {
	if os.Getenv("KILD_TEST_BROWSER_SDK") == "" {
		t.Skip("KILD_TEST_BROWSER_SDK=1 runs it: it needs bun, node and a network")
	}
	h := newHarness(t)
	k := h.sdkService()
	h.set("server.public_url", h.srv.URL)
	k.site()
	k.change(map[string]any{"enabled": true})
	dir := t.TempDir()
	run := func(env, name string, args ...string) {
		t.Helper()
		c := exec.Command(name, args...)
		c.Dir, c.Env = dir, append(os.Environ(), env)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%s %v: %v\n%s", name, args, err, out)
		}
	}
	if err := os.CopyFS(dir, os.DirFS("testdata/browsersdk")); err != nil {
		t.Fatal(err)
	}
	run("", "bun", "install", "--frozen-lockfile")
	run("VITE_DSN="+k.DSN, "node", "node_modules/vite/bin/vite.js", "build")
	run("", "node", "node_modules/playwright/cli.js", "install", "--with-deps", "chromium")

	dist := filepath.Join(dir, "dist")
	content := map[string]string{}
	if err := filepath.WalkDir(dist, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		rel, _ := filepath.Rel(dist, p)
		content[filepath.ToSlash(rel)] = string(b)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	dep := k.deploySite(content)
	var maps struct{ Read bool }
	eventually(t, "the source maps of the site to be read", func() bool {
		k.owner.ok("GET", "/v1/deployments/"+dep+"/sourcemaps", nil, &maps)
		return maps.Read
	})
	page := httptest.NewServer(http.FileServer(http.Dir(dist))) // another address than Kild's, as in the world
	defer page.Close()
	k.change(map[string]any{"origins": []string{page.URL}})
	run("PAGE="+page.URL, "node", "drive.mjs")

	i := k.wait("the error of the page", func(p issuePage) bool { return len(p.Items) == 1 }).Items[0]
	var d struct {
		Kind  string
		Trace struct {
			Exceptions []struct {
				Frames []struct {
					File, Built string
					Line        int
					Code        []string
				}
			}
		}
		Latest struct {
			Report struct {
				Browser, Page string
				Breadcrumbs   []struct{ Category, Message string }
			}
		}
	}
	k.owner.ok("GET", k.base+"/"+i.ID, nil, &d)
	f, r := d.Trace.Exceptions[0].Frames[0], d.Latest.Report
	if d.Kind != "sdk" || i.FirstIn == nil || i.FirstIn.ID != dep || f.File != "src/cart.ts" || f.Line != 6 || !strings.HasPrefix(f.Built, "/assets/") || !strings.Contains(strings.Join(f.Code, "\n"), "item.price!.amount") {
		t.Errorf("the trace: %+v %+v", i, d)
	}
	if !strings.HasPrefix(r.Browser, "Chrome ") || r.Page != page.URL+"/" || !slices.ContainsFunc(r.Breadcrumbs, func(b struct{ Category, Message string }) bool {
		return b.Category == "ui.click" && strings.Contains(b.Message, "buy")
	}) {
		t.Errorf("what is around it: %+v", r)
	}
}

// TestErrorsKeyIsLive: who looks at the sheet sees what arrives, without asking again and again.
func TestErrorsKeyIsLive(t *testing.T) {
	h := newHarness(t)
	k := h.sdkService()
	sock := k.owner.dial()
	if ack := sock.subscribe("project." + k.p.Project.ID + ".issues"); len(ack.Denied) != 0 {
		t.Fatalf("%+v", ack)
	}
	told := func() {
		t.Helper()
		for { // read fails after ten seconds
			for _, ev := range sock.read().GetBatch().GetEvents() {
				if ev.Kind == "issues.sdk.changed" && strings.Contains(string(ev.GetJson()), k.service) {
					return
				}
			}
		}
	}
	if res, body := h.sends("POST", k.at("envelope")+"?sentry_key="+k.Key, anError("a")); res.StatusCode != 200 {
		t.Fatal(res.StatusCode, body)
	}
	told()
	if k.read(); k.Counts.Received != 1 {
		t.Fatalf("%+v", k.Counts)
	}
	k.change(map[string]any{"enabled": false})
	told()
}

// TestSourceMapsOfASite: the site is deployed with its maps, visitors do not get them, and an error in a browser
// shows the line of TypeScript.
func TestSourceMapsOfASite(t *testing.T) {
	h := newHarness(t)
	k := h.sdkService()
	env, site := k.p.Environment.ID, k.site()
	k.owner.fails(409, "no_key", "POST", k.path, map[string]any{"renew": true})
	k.change(map[string]any{"enabled": true})

	const js, in = "assets/index-CTMaL58O.js", "/assets/index-CTMaL58O.js"
	deploy := func() string {
		t.Helper()
		content := map[string]string{"index.html": "<h1>shop</h1>", js: string(recordedSDK(t, "index-CTMaL58O.js")), js + ".map": string(recordedSDK(t, "index-CTMaL58O.js.map"))}
		return k.deploySite(content)
	}
	dep := deploy()
	served := func() (out []string) {
		var l struct{ Files []struct{ Path string } }
		k.owner.ok("GET", "/v1/static/"+site+"/files", nil, &l)
		for _, f := range l.Files {
			out = append(out, f.Path)
		}
		return out
	}
	if l := served(); len(l) != 2 || slices.Contains(l, in+".map") {
		t.Fatalf("visitors get %v", l)
	}
	type mapsView struct {
		Items []struct {
			Path  string
			Bytes int64
		}
		Read bool
	}
	var maps mapsView
	path := "/v1/deployments/" + dep + "/sourcemaps"
	eventually(t, "the source maps of the site to be read", func() bool { k.owner.ok("GET", path, nil, &maps); return maps.Read })
	if len(maps.Items) != 1 || maps.Items[0].Path != in {
		t.Fatalf("%+v", maps)
	}
	if res, body := h.sends("POST", k.at("envelope")+"?sentry_key="+k.Key, recordedSDK(t, "browser-1.body"), "Origin: http://localhost:4179", "Content-Type: text/plain;charset=UTF-8"); res.StatusCode != 200 {
		t.Fatal(res.StatusCode, body)
	}
	i := k.wait("the error of the page", func(p issuePage) bool { return len(p.Items) == 1 }).Items[0]
	if i.File != "src/cart.ts" || i.FirstIn == nil || i.FirstIn.ID != dep {
		t.Fatalf("%+v", i)
	}
	var d struct {
		Trace struct {
			Exceptions []struct {
				Frames []struct {
					Line int
					Code []string
				}
			}
		}
	}
	k.owner.ok("GET", k.base+"/"+i.ID, nil, &d)
	if f := d.Trace.Exceptions[0].Frames[0]; f.Line != 6 || !strings.Contains(strings.Join(f.Code, "\n"), "item.price!.amount") {
		t.Fatalf("%+v", f)
	}

	// Uploaded ones: only by whoever may edit, only maps, only so large.
	put := func(c *client, name, body string) (*http.Response, string) {
		req, _ := http.NewRequest("POST", h.srv.URL+path+"?path="+name, strings.NewReader(body))
		res, err := c.hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(res.Body)
		return res, string(b)
	}
	const small = `{"version":3,"sources":["a.ts"],"names":[],"mappings":"AAAA"}`
	viewer, _ := h.member(k.owner, k.p, "vera@example.com", domain.ProjectViewer)
	stranger, _ := h.member(k.owner, k.p, "sam@example.com", "")
	h.set("issues.sourcemaps.max_file_bytes", 1<<20)
	for name, c := range map[string]struct {
		who        *client
		path, body string
		want       int
	}{
		"nobody": {h.client(), "/a.js", small, 401}, "a stranger": {stranger, "/a.js", small, 404}, "a viewer": {viewer, "/a.js", small, 403},
		"the owner": {k.owner, "/a.js", small, 200}, "no map": {k.owner, "/a.js", "{}", 422}, "no script": {k.owner, "/a.html", small, 422}, "too large": {k.owner, "/a.js", small + strings.Repeat(" ", 1<<20), 413},
	} {
		if res, body := put(c.who, c.path, c.body); res.StatusCode != c.want {
			t.Errorf("%s: %d %s", name, res.StatusCode, body)
		}
	}
	stranger.fails(404, "", "GET", path, nil)
	if viewer.ok("GET", path, nil, &maps); len(maps.Items) != 2 {
		t.Errorf("%+v", maps)
	}
	if res, _ := h.sends("GET", path+"?sentry_key="+k.Key, nil); res.StatusCode != 401 {
		t.Error("the key reads source maps:", res.StatusCode)
	}

	// Who wants them public says so.
	k.owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", map[string]any{"op": "update", "resourceId": site, "patch": map[string]any{"config": map[string]any{"publicSourceMaps": true}}}, nil)
	k.owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	deploy()
	if l := served(); !slices.Contains(l, in+".map") {
		t.Fatalf("public ones: %v", l)
	}

	// The service goes, and its key with it.
	k.owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", map[string]any{"op": "delete", "resourceId": site}, nil)
	k.owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": true, "confirmDestructive": true}, nil)
	eventually(t, "the key to go with its service", func() bool {
		res, _ := h.sends("POST", k.at("envelope")+"?sentry_key="+k.Key, anError("a"))
		return res.StatusCode == 404
	})
}

// TestSourceMapsOfAService: they are read out of its image once it is live, only from folders with files for
// browsers, also when the key comes after the deployment.
func TestSourceMapsOfAService(t *testing.T) {
	h := newHarness(t)
	var layer bytes.Buffer
	z := gzip.NewWriter(&layer)
	w := tar.NewWriter(z)
	for name, body := range map[string]string{"app/dist/assets/index-CTMaL58O.js.map": string(recordedSDK(t, "index-CTMaL58O.js.map")), "app/dist/assets/index-CTMaL58O.js": "x",
		"app/node_modules/lib/dist/lib.js.map": "{}", "app/server/main.js.map": "{}", "etc/passwd": "root"} {
		if err := w.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(body))
	}
	if err := errors.Join(w.Close(), z.Close()); err != nil {
		t.Fatal(err)
	}
	conf := `{"os":"linux","architecture":"amd64"}`
	manifest := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:%s","size":%d},"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":"sha256:%s","size":%d}]}`,
		sha(conf), len(conf), sha(layer.String()), layer.Len())
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v2/acme/shop/manifests/"):
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			w.Header().Set("Docker-Content-Digest", "sha256:"+sha(manifest))
			_, _ = io.WriteString(w, manifest)
		case strings.HasSuffix(r.URL.Path, sha(conf)):
			_, _ = io.WriteString(w, conf)
		case strings.HasSuffix(r.URL.Path, sha(layer.String())):
			_, _ = w.Write(layer.Bytes())
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(hub.Close)
	set(t, h, "registry.mirror.upstreams", []any{map[string]any{"name": "docker.io", "url": hub.URL, "enabled": true}})
	reg, err := registry.Open(registry.Options{Dir: filepath.Join(h.dir, "registry"), Config: h.cfg})
	if err != nil {
		t.Fatal(err)
	}
	h.api.SetRegistry(reg)

	k := h.sdkService()
	env := k.p.Environment.ID
	k.owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{"name": "Shop", "kind": "service", "source": map[string]string{"image": "acme/shop:1"}}}, nil)
	k.owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": true}, nil)
	k.service = resourcesOrDraft(k.owner, env)["Shop"]
	k.path = "/v1/services/" + k.service + "/errors-key"
	dep := k.owner.waitStatus(env, k.service, func(s statusOut) bool { return s.State == "active" }).DeploymentID
	k.change(map[string]any{"enabled": true}) // after it went live
	var maps struct {
		Items []struct{ Path string }
		Read  bool
		Note  string
	}
	eventually(t, "the source maps of the image to be read", func() bool {
		k.owner.ok("GET", "/v1/deployments/"+dep+"/sourcemaps", nil, &maps)
		return maps.Read
	})
	if len(maps.Items) != 1 || maps.Items[0].Path != "/app/dist/assets/index-CTMaL58O.js" || maps.Note != "" {
		t.Fatalf("%+v", maps)
	}
	h.sends("POST", k.at("envelope")+"?sentry_key="+k.Key, recordedSDK(t, "browser-1.body"))
	if i := k.wait("the error of the page", func(p issuePage) bool { return len(p.Items) == 1 }).Items[0]; i.File != "src/cart.ts" || i.FirstIn == nil || i.FirstIn.ID != dep {
		t.Fatalf("%+v", i)
	}
}

package api_test

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// deployedService applies a staged service and waits until its deployment is active.
func deployedService(t *testing.T, owner *client, envID string) string {
	t.Helper()
	owner.h.fakes()
	resID, _ := owner.stageService(envID, "Web app")
	owner.ok("POST", "/v1/environments/"+envID+"/changeset/apply", map[string]any{"message": "Add web", "deploy": true}, nil)
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		var deps []struct{ State string }
		owner.ok("GET", "/v1/resources/"+resID+"/deployments", nil, &deps)
		if len(deps) == 1 && deps[0].State == "active" {
			return resID
		}
	}
	t.Fatal("deployment never became active")
	return ""
}

type logLine struct {
	Seq          uint64
	TimeMs       int64
	Stream, Text string
	Level        string
	Marker       string
}

func TestLogFiltersThroughAPI(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("logs")
	resID := deployedService(t, owner, p.Environment.ID)
	base := "/v1/resources/" + resID + "/logs"

	var all, sys, rx, none, older []logLine
	owner.ok("GET", base, nil, &all)
	if len(all) < 3 {
		t.Fatalf("too few lines: %+v", all)
	}
	steps := 0
	for _, l := range all {
		if l.Level != "error" && l.Level != "warn" && l.Level != "info" && l.Level != "debug" {
			t.Fatalf("line without a level: %+v", l)
		}
		if strings.HasPrefix(l.Text, "[kild:") {
			t.Fatalf("marker left in the text: %+v", l)
		}
		if l.Marker == "step" {
			steps++
		}
	}
	if steps == 0 {
		t.Fatalf("the deploy's start is not marked as a step: %+v", all)
	}
	var infos []logLine
	owner.ok("GET", base+"?levels=info", nil, &infos)
	if len(infos) == 0 {
		t.Fatal("levels=info: no lines")
	}
	for _, l := range infos {
		if l.Level != "info" {
			t.Fatalf("levels=info let through %+v", l)
		}
	}
	owner.ok("GET", base+"?streams=system,stderr", nil, &sys)
	if len(sys) == 0 {
		t.Fatal("streams filter: no system lines")
	}
	for _, l := range sys {
		if l.Stream != "system" {
			t.Fatalf("streams filter let through %+v", l)
		}
	}
	owner.ok("GET", base+"?q="+url.QueryEscape(`^health CHECK`)+"&regex=true", nil, &rx)
	if len(rx) != 1 || rx[0].Text != "Health check passed" {
		t.Fatalf("regex: %+v", rx)
	}
	owner.ok("GET", base+"?q=health+CHECK&case=true", nil, &none)
	if len(none) != 0 {
		t.Fatalf("case-sensitive: %+v", none)
	}
	owner.ok("GET", base+"?since="+url.QueryEscape(time.Now().Add(time.Hour).Format(time.RFC3339)), nil, &none)
	if len(none) != 0 {
		t.Fatalf("since in the future: %+v", none)
	}
	owner.ok("GET", base+"?levels=debug", nil, &none)
	if len(none) != 0 {
		t.Fatalf("no debug lines expected: %+v", none)
	}
	owner.ok("GET", base+"?beforeSeq="+strconv.FormatUint(all[2].Seq, 10)+"&limit=1", nil, &older)
	if len(older) != 1 || older[0].Seq != all[1].Seq {
		t.Fatalf("beforeSeq: %+v", older)
	}
	owner.fails(422, "invalid_regex", "GET", base+"?q=(&regex=true", nil)
	owner.fails(422, "invalid_level", "GET", base+"?levels=loud", nil)

	// The filtered stream: matching kept lines first, each with its level.
	u, _ := url.Parse(h.srv.URL)
	req, _ := http.NewRequest("GET", h.srv.URL+base+"/stream?streams=system&q=check+passed", nil)
	req.Header.Set("Accept", "application/x-ndjson")
	for _, ck := range owner.hc.Jar.Cookies(u) {
		req.AddCookie(ck)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("stream: %v %v", res, err)
	}
	defer func() { _ = res.Body.Close() }()
	line, err := bufio.NewReader(res.Body).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	var first logLine
	if err := json.Unmarshal([]byte(line), &first); err != nil || first.Text != "Health check passed" || first.Level != "info" {
		t.Fatalf("stream first line %q: %v", line, err)
	}
	if r := owner.do("GET", base+"/stream?q=(&regex=true", nil, nil); r.StatusCode != 422 {
		t.Fatalf("stream bad regex: %d", r.StatusCode)
	}
}

func TestLogShare(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("share")
	resID, _ := owner.stageService(p.Environment.ID, "api")
	owner.ok("POST", "/v1/environments/"+p.Environment.ID+"/changeset/apply", map[string]any{"message": "Add", "deploy": false}, nil)

	// A fake paste service: never the real ones.
	var mu sync.Mutex
	var got []string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, r.Method+" "+string(b))
		mu.Unlock()
		switch r.URL.Path {
		case "/pastebin":
			f, _ := url.ParseQuery(string(b))
			if f.Get("api_dev_key") != "dev123" || f.Get("api_option") != "paste" || f.Get("api_paste_private") != "1" || f.Get("api_paste_expire_date") != "1D" {
				_, _ = io.WriteString(w, "Bad API request, invalid api_dev_key")
				return
			}
			_, _ = io.WriteString(w, "https://pastebin.com/AbCd1234")
		case "/shock/documents":
			_, _ = io.WriteString(w, `{"key":"q1w2e3"}`)
		case "/fail/documents":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, "<!DOCTYPE html><html><head><title>400 Bad Request</title></head><body>…</body></html>")
		default:
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, "https://paste.rs/Xyz")
		}
	}))
	defer fake.Close()
	inst := config.Ref{Scope: config.ScopeInstance}
	set := func(k string, v any) {
		t.Helper()
		if err := h.cfg.Set(inst, k, v, ""); err != nil {
			t.Fatal(k, err)
		}
	}
	set("logs.share.paste_rs.url", fake.URL+"/")
	set("logs.share.pastebin.url", fake.URL+"/pastebin")
	set("logs.share.shockbin.url", fake.URL+"/shock/")
	set("logs.share.pastebin.expiry", "1D")

	type provider struct {
		ID      string
		Enabled bool
		Reason  string
	}
	var provs []provider
	owner.ok("GET", "/v1/logs/share/providers", nil, &provs)
	if len(provs) != 3 || provs[0].ID != "paste.rs" || provs[1].Enabled || provs[1].Reason == "" || !provs[2].Enabled {
		t.Fatalf("providers: %+v", provs)
	}

	share := "/v1/resources/" + resID + "/logs/share"
	text := "GET /login 200\nlogin ok password=hunter22\n"
	type result struct {
		URL                      string
		Lines, Bytes, Redactions int
	}
	var dry result
	owner.ok("POST", share, map[string]any{"provider": "paste.rs", "text": text, "dryRun": true}, &dry)
	if dry.URL != "" || dry.Lines != 2 || dry.Redactions != 1 || len(got) != 0 {
		t.Fatalf("dry run: %+v, uploads %v", dry, got)
	}

	var r result
	owner.ok("POST", share, map[string]any{"provider": "paste.rs", "text": text}, &r)
	if r.URL != "https://paste.rs/Xyz" || len(got) != 1 || strings.Contains(got[0], "hunter22") || !strings.HasPrefix(got[0], "POST ") {
		t.Fatalf("paste.rs: %+v, sent %q", r, got)
	}
	owner.ok("POST", share, map[string]any{"provider": "shockbin", "text": text, "redact": false}, &r)
	if r.URL != fake.URL+"/shock/q1w2e3" || !strings.HasPrefix(got[1], "POST ") || !strings.Contains(got[1], "hunter22") {
		t.Fatalf("shockbin: %+v, sent %q", r, got[1])
	}

	owner.fails(409, "provider_disabled", "POST", share, map[string]any{"provider": "pastebin", "text": text})
	set("logs.share.pastebin.dev_key", "dev123")
	owner.ok("POST", share, map[string]any{"provider": "pastebin", "text": text}, &r)
	if r.URL != "https://pastebin.com/AbCd1234" {
		t.Fatalf("pastebin: %+v", r)
	}

	owner.fails(422, "unknown_provider", "POST", share, map[string]any{"provider": "gist", "text": text})
	set("logs.share.paste_rs.max_bytes", 10)
	owner.fails(413, "too_large", "POST", share, map[string]any{"provider": "paste.rs", "text": text})
	set("logs.share.shockbin.url", fake.URL+"/fail/")
	if pr := owner.fails(502, "upload_failed", "POST", share, map[string]any{"provider": "shockbin", "text": text}); !strings.Contains(pr.Detail, "HTTP 400: 400 Bad Request") || strings.Contains(pr.Detail, "<") {
		t.Fatalf("an HTML error page should be summed up by its title: %q", pr.Detail)
	}
	set("logs.share.shockbin.url", "http://kild-no-such-host.invalid/")
	if pr := owner.fails(502, "upload_failed", "POST", share, map[string]any{"provider": "shockbin", "text": text}); !strings.Contains(pr.Detail, "logs.share.shockbin.url") {
		t.Fatalf("a DNS failure should name the address setting: %q", pr.Detail)
	}

	set("logs.share.rate.count", 5) // five uploads so far (the failed ones count)
	if res := owner.do("POST", share, map[string]any{"provider": "pastebin", "text": text}, nil); res.StatusCode != 429 || res.Header.Get("Retry-After") == "" {
		t.Fatalf("rate limit: %d %v", res.StatusCode, res.Header)
	}
}

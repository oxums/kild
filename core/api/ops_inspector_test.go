package api_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/lu2000luk/kild/core/config"
)

type captureURLView struct {
	ID, Name, Address, Warning string
	Masked                     bool
}

type capturePage struct {
	Items []struct {
		ID, Path, Method, Source, ReplayOf, Error, Target string
		Status                                           int
		Replay, Failed                                   bool
	}
}

type captureDetail struct {
	ID             string
	Revealed       bool
	Replayable     bool
	Status         int
	Error          string
	ReplayOf       string
	RequestHeaders []struct {
		Name, Value string
		Masked      bool
	}
	Request struct{ Kind, Text string }
}

// memberID is a user's id by email (GET /v1/team/users).
func memberID(t *testing.T, owner *client, email string) string {
	t.Helper()
	var page struct{ Items []struct{ ID, Email string } }
	owner.ok("GET", "/v1/team/users", nil, &page)
	for _, u := range page.Items {
		if u.Email == email {
			return u.ID
		}
	}
	t.Fatalf("no user %s", email)
	return ""
}

func (d captureDetail) header(name string) (string, bool) {
	for _, h := range d.RequestHeaders {
		if strings.EqualFold(h.Name, name) {
			return h.Value, h.Masked
		}
	}
	return "", false
}

// The inspector API end to end on a capture URL: every route answers (the
// Huma embedded-input gotcha), masking for a viewer (TestMasking at the API),
// TestReplayPermission, TestReplayIdempotent, the outbound guard on a replay
// address (TestForwardSSRF), the rate limit, rotate and delete, the flag.
func TestInspectorAPI(t *testing.T) {
	h := newHarness(t)
	inst := config.Ref{Scope: config.ScopeInstance}
	var mu sync.Mutex
	var got []*http.Request
	var bodies []string
	recv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got, bodies = append(got, r), append(bodies, string(b))
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(recv.Close)
	hits := func() int { mu.Lock(); defer mu.Unlock(); return len(got) }

	owner := h.setupOwner()
	p := owner.project("hooks")
	env := p.Environment.ID
	base := "/v1/environments/" + env

	// A capture URL, created in one step; its address is shown to Edit.
	var u captureURLView
	owner.ok("POST", base+"/capture-urls", map[string]any{"name": "stripe", "status": 202}, &u)
	if u.ID == "" || u.Masked || !strings.Contains(u.Address, "/v1/capture/") {
		t.Fatalf("created %+v", u)
	}
	path := u.Address[strings.Index(u.Address, "/v1/capture/"):]
	send := func(p string) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, h.srv.URL+p+"/events?x=1", strings.NewReader(`{"type":"invoice.paid"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Stripe-Signature", "t=1,v1=s3cr3t")
		req.Header.Set("Authorization", "Bearer s3cr3t")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res
	}
	if res := send(path); res.StatusCode != 202 {
		t.Fatalf("capture: %d", res.StatusCode)
	}
	var page capturePage
	owner.ok("GET", base+"/capture-urls/"+u.ID+"/captures", nil, &page)
	if len(page.Items) != 1 || page.Items[0].Path != "/events" || page.Items[0].Status != 202 {
		t.Fatalf("captures %+v", page)
	}
	id := page.Items[0].ID

	// Masked by default, revealed for Edit.
	var d captureDetail
	owner.ok("GET", base+"/captures/"+id, nil, &d)
	if v, masked := d.header("Stripe-Signature"); !masked || strings.Contains(v, "s3cr3t") || d.Request.Kind != "json" {
		t.Fatalf("masked view %+v", d)
	}
	owner.ok("GET", base+"/captures/"+id+"?reveal=true", nil, &d)
	if v, _ := d.header("Authorization"); v != "Bearer s3cr3t" || !d.Revealed {
		t.Fatalf("revealed view %+v", d)
	}
	var curl struct{ Command string }
	owner.ok("GET", base+"/captures/"+id+"/curl?base=https://x.example.com", nil, &curl)
	if !strings.HasPrefix(curl.Command, "curl -X POST 'https://x.example.com/events?x=1'") || strings.Contains(curl.Command, "s3cr3t") {
		t.Fatalf("curl %q", curl.Command)
	}

	// A viewer sees the list masked and cannot reveal, replay or create.
	viewer := h.user(owner, "viewer@example.com", "user")
	owner.ok("PUT", "/v1/workspaces/"+p.Project.WorkspaceID+"/members/"+memberID(t, owner, "viewer@example.com"), map[string]any{"role": "viewer"}, nil)
	var urls []captureURLView
	viewer.ok("GET", base+"/capture-urls", nil, &urls)
	if len(urls) != 1 || !urls[0].Masked || strings.Contains(urls[0].Address, path) {
		t.Fatalf("viewer urls %+v", urls)
	}
	viewer.ok("GET", base+"/captures/"+id, nil, &d)
	viewer.fails(403, "", "GET", base+"/captures/"+id+"?reveal=true", nil)
	viewer.fails(403, "", "GET", base+"/captures/"+id+"/curl?reveal=true", nil)
	viewer.fails(403, "", "POST", base+"/captures/"+id+"/replay", map[string]any{"target": "url", "url": recv.URL})
	viewer.fails(403, "", "POST", base+"/capture-urls", map[string]any{"name": "x"})

	// TestForwardSSRF: a private address is refused, and the refusal is recorded with why.
	var rep captureDetail
	owner.ok("POST", base+"/captures/"+id+"/replay", map[string]any{"target": "url", "url": recv.URL}, &rep)
	if hits() != 0 || rep.Error == "" || rep.ReplayOf != id {
		t.Fatalf("a private address was reached: %+v", rep)
	}
	if err := h.cfg.Set(inst, "outbound.allowed_hosts", "127.0.0.0/8", ""); err != nil {
		t.Fatal(err)
	}

	// TestReplayIdempotent: the same Idempotency-Key delivers once.
	var a, b captureDetail
	owner.ok("POST", base+"/captures/"+id+"/replay", map[string]any{"target": "url", "url": recv.URL}, &a, "Idempotency-Key: rp-1")
	owner.ok("POST", base+"/captures/"+id+"/replay", map[string]any{"target": "url", "url": recv.URL}, &b, "Idempotency-Key: rp-1")
	if hits() != 1 || a.ID != b.ID || a.Status != 202 {
		t.Fatalf("hits %d, replays %s %s status %d", hits(), a.ID, b.ID, a.Status)
	}
	mu.Lock()
	first := got[0]
	if bodies[0] != `{"type":"invoice.paid"}` || first.URL.Path != "/events" || first.Header.Get("Stripe-Signature") != "" || first.Header.Get("X-Kild-Replay") != "1" {
		t.Fatalf("delivered %s %v %q", first.URL, first.Header, bodies[0])
	}
	mu.Unlock()
	// Keep sends the signature as recorded (Edit).
	owner.ok("POST", base+"/captures/"+id+"/replay", map[string]any{"target": "url", "url": recv.URL, "signatures": "keep"}, nil)
	mu.Lock()
	if got[1].Header.Get("Stripe-Signature") != "t=1,v1=s3cr3t" {
		t.Fatalf("keep: %v", got[1].Header)
	}
	mu.Unlock()

	// TestReplayPermission: a deployer of the workspace can replay, but not into a protected environment only admins deploy.
	editor := h.user(owner, "editor@example.com", "user")
	owner.ok("PUT", "/v1/workspaces/"+p.Project.WorkspaceID+"/members/"+memberID(t, owner, "editor@example.com"), map[string]any{"role": "deployer"}, nil)
	editor.ok("POST", base+"/captures/"+id+"/replay", map[string]any{"target": "url", "url": recv.URL}, nil)
	owner.ok("PATCH", base, map[string]any{"protected": true, "protection": map[string]any{"roles": []string{"admin"}}}, nil)
	editor.fails(403, "", "POST", base+"/captures/"+id+"/replay", map[string]any{"target": "url", "url": recv.URL})
	owner.ok("PATCH", base, map[string]any{"protected": false}, nil)
	// Another environment the deployer may not deploy to: refused there, before anything is sent.
	var staging struct{ ID string }
	owner.ok("POST", "/v1/projects/"+p.Project.ID+"/environments", map[string]any{"name": "staging"}, &staging)
	owner.ok("PATCH", "/v1/environments/"+staging.ID, map[string]any{"protected": true, "protection": map[string]any{"roles": []string{"admin"}}}, nil)
	before := hits()
	editor.fails(403, "", "POST", base+"/captures/"+id+"/replay", map[string]any{"target": "environment", "environment": staging.ID})
	if hits() != before {
		t.Fatal("a refused replay was delivered")
	}

	// The rate limit, per user.
	if err := h.cfg.Set(inst, "inspector.replay.per_minute", 1, ""); err != nil {
		t.Fatal(err)
	}
	r := owner.fails(429, "rate_limited", "POST", base+"/captures/"+id+"/replay", map[string]any{"target": "url", "url": recv.URL})
	if !strings.Contains(r.Detail, "inspector.replay.per_minute") {
		t.Fatalf("429 detail %q", r.Detail)
	}

	// Rotate: the old address stops; delete: the new one stops too.
	var rot captureURLView
	owner.ok("POST", base+"/capture-urls/"+u.ID+"/rotate", nil, &rot)
	if res := send(path); res.StatusCode != 404 {
		t.Fatalf("old address after rotate: %d", res.StatusCode)
	}
	newPath := rot.Address[strings.Index(rot.Address, "/v1/capture/"):]
	if res := send(newPath); res.StatusCode != 202 {
		t.Fatalf("new address: %d", res.StatusCode)
	}
	owner.ok("PUT", base+"/capture-urls/"+u.ID, map[string]any{"name": "stripe live", "status": 200}, &u)
	if u.Name != "stripe live" {
		t.Fatalf("update %+v", u)
	}
	owner.ok("DELETE", base+"/captures/"+id, nil, nil)
	owner.fails(404, "capture_not_found", "GET", base+"/captures/"+id, nil)
	owner.ok("DELETE", base+"/capture-urls/"+u.ID, nil, nil)
	if res := send(newPath); res.StatusCode != 404 {
		t.Fatalf("address after delete: %d", res.StatusCode)
	}

	// A service's Webhooks tab: the rules come from config.capture; a bad pattern is refused with why.
	owner.ok("POST", base+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{
		"name": "api", "kind": "service", "source": map[string]string{"image": "nginx:1"}, "config": map[string]any{"capture": []map[string]any{{"path": "/hooks/*", "keepCount": 50}}}}}, nil)
	owner.ok("POST", base+"/changeset/apply", map[string]any{"deploy": false}, nil)
	svc := resourcesOrDraft(owner, env)["api"]
	var list struct {
		Items   []any
		Rules   []struct{ Path string }
		Enabled bool
		CanSend bool
	}
	owner.ok("GET", "/v1/services/"+svc+"/captures", nil, &list)
	if len(list.Rules) != 1 || list.Rules[0].Path != "/hooks/*" || !list.Enabled || !list.CanSend {
		t.Fatalf("service captures %+v", list)
	}
	owner.ok("POST", "/v1/services/"+svc+"/captures/clear", nil, nil)
	owner.fails(422, "", "POST", base+"/changeset/changes", map[string]any{"op": "update", "resourceId": svc, "patch": map[string]any{"config": map[string]any{"capture": []map[string]any{{"path": "hooks"}}}}})

	// The flag off: the API says how to turn it on; capture addresses answer 404.
	if err := h.cfg.Set(inst, "flags.inspector", false, ""); err != nil {
		t.Fatal(err)
	}
	r = owner.fails(403, "feature_off", "GET", base+"/capture-urls", nil)
	if !strings.Contains(r.Detail, "flags.inspector") {
		t.Fatalf("flag off detail %q", r.Detail)
	}
}

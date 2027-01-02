package api_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/store"
	"github.com/oxums/kild/core/webhooks/outbound"
	"github.com/oxums/kild/core/workflows"
)

type hookView struct {
	Address, Check string
	Secret         bool
	Calls          []struct {
		Status      int
		Reason, Run string
	}
}

// hooked is an app with one workflow for each way to check a call, named after it. They have no steps.
func hooked(t *testing.T) *flows {
	f := emptyFlows(t)
	f.code, f.on = map[string][]workflows.Asked{}, map[string][]workflows.Trigger{}
	for _, check := range workflows.HookKinds {
		f.code[check], f.on[check] = nil, []workflows.Trigger{{Webhook: check}}
	}
	f.res = f.service("api")
	f.list("its workflows are not known", func(l flowList) bool { return len(l.Workflows) == len(f.code) })
	return f
}

func (f *flows) hookOf(name string) string {
	return "/v1/services/" + f.res + "/workflows/" + name + "/webhook"
}

func (f *flows) hook(name string) (v hookView) {
	f.h.t.Helper()
	f.owner.ok("GET", f.hookOf(name), nil, &v)
	return v
}

// secret changes the secret of a webhook. Empty: Kild makes one.
func (f *flows) secret(name, secret string, now bool) string {
	f.h.t.Helper()
	var out struct{ Secret string }
	f.owner.ok("POST", f.hookOf(name)+"/secret", map[string]any{"secret": secret, "now": now}, &out)
	return out.Secret
}

// call is a call from outside: no cookie, no token. The body of res can still be read.
func (f *flows) call(address string, h http.Header, body io.Reader) (status int, run string, res *http.Response) {
	f.h.t.Helper()
	_, path, ok := strings.Cut(address, "/wf/")
	if !ok {
		f.h.t.Fatalf("no address of a webhook: %q", address)
	}
	req, _ := http.NewRequest(http.MethodPost, f.h.srv.URL+"/wf/"+path, body)
	req.Header = h.Clone()
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.h.t.Fatal(err)
	}
	b, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if err != nil {
		f.h.t.Fatal(err)
	}
	res.Body = io.NopCloser(bytes.NewReader(b))
	var out struct{ Run string }
	_ = json.Unmarshal(b, &out)
	return res.StatusCode, out.Run, res
}

func (f *flows) started(name string) int {
	f.h.t.Helper()
	var pg struct{ Items []flowRun }
	f.owner.ok("GET", f.base+"/runs?limit=200&workflow="+name, nil, &pg)
	return len(pg.Items)
}

func hexMAC(secret, text string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(text))
	return hex.EncodeToString(m.Sum(nil))
}

// signs is what the sender puts into the headers of a call, by its own documentation.
func signs(t *testing.T, check, secret, id, body string, at time.Time) http.Header {
	h := http.Header{}
	switch check {
	case "github":
		h.Set("X-Hub-Signature-256", "sha256="+hexMAC(secret, body))
		h.Set("X-GitHub-Event", "push")
		h.Set("X-GitHub-Delivery", id)
	case "stripe":
		ts := strconv.FormatInt(at.Unix(), 10)
		h.Set("Stripe-Signature", "t="+ts+",v1="+hexMAC(secret, ts+"."+body)+",v0=of-a-test")
	case "standard":
		if err := outbound.SetHeaders(h, id, at, []byte(body), secret); err != nil {
			t.Fatal(err)
		}
	case "secret":
		h.Set("X-Gitlab-Token", secret)
		h.Set("Idempotency-Key", id)
	}
	return h
}

// TestWebhookCalls: for each way to check a call, a good one starts one run however often and however changed it comes,
// and none without the secret starts any. The app gets neither the secret nor the signature.
func TestWebhookCalls(t *testing.T) {
	f := hooked(t)
	var mu sync.Mutex
	got := map[string]map[string]string{} // workflow → headers
	f.mu.Lock()
	f.heard = func(r *workflows.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Type == "run" {
			got[r.Workflow] = r.Event.Headers
		}
	}
	f.mu.Unlock()
	for check, own := range map[string]string{"github": "", "secret": "", "stripe": "whsec_of_the_page_at_stripe", "standard": outbound.NewSecret()} {
		t.Run(check, func(t *testing.T) {
			v, now := f.hook(check), time.Now()
			if v.Check != check {
				t.Fatalf("the webhook: %+v", v)
			}
			const body = `{"id":"evt_1","object":"event"}`
			// Before the sender's secret is here, nobody is believed, and an empty one is none.
			if !v.Secret {
				if st, _, _ := f.call(v.Address, signs(t, check, map[bool]string{true: "", false: outbound.NewSecret()}[check == "stripe"], "msg_1", body, now), strings.NewReader(body)); st != 401 {
					t.Errorf("without a secret a call is answered with %d", st)
				}
			}
			secret := f.secret(check, own, false)
			good := signs(t, check, secret, "msg_1", body, now)
			good.Set("X-Of-The-Sender", "hello")
			good.Set("Cookie", "kild_session="+secret)

			bad := map[string]http.Header{
				"no signature":               {},
				"the signature of no secret": {},
				"another secret":             signs(t, check, secret[:len(secret)-4]+"AAA=", "msg_1", body, now),
			}
			if check != "standard" { // whose empty secret signs nothing
				bad["the signature of no secret"] = signs(t, check, "", "msg_1", body, now)
			}
			if check == "stripe" || check == "standard" {
				bad["an old call"] = signs(t, check, secret, "msg_1", body, now.Add(-10*time.Minute))
				bad["a call of tomorrow"] = signs(t, check, secret, "msg_1", body, now.Add(24*time.Hour))
				late := signs(t, check, secret, "msg_1", body, now.Add(-10*time.Minute))
				ts := strconv.FormatInt(now.Unix(), 10)
				if check == "stripe" {
					_, rest, _ := strings.Cut(late.Get("Stripe-Signature"), ",")
					late.Set("Stripe-Signature", "t="+ts+","+rest)
				} else {
					late.Set("webhook-timestamp", ts)
				}
				bad["an old call with a new time"] = late
			}
			if check == "standard" {
				other := good.Clone()
				other.Set("webhook-id", "msg_2")
				bad["a call under another id"] = other
			}
			for what, h := range bad {
				if st, run, res := f.call(v.Address, h, strings.NewReader(body)); st != 401 || run != "" {
					t.Errorf("%s is answered with %d %q", what, st, run)
				} else if b, _ := io.ReadAll(res.Body); strings.Contains(string(b), secret) {
					t.Errorf("%s: the answer has the secret", what)
				}
			}
			if check != "secret" { // which is all there is to it
				if st, _, _ := f.call(v.Address, good, strings.NewReader(`{"id":"evt_2","object":"event"}`)); st != 401 {
					t.Errorf("another body with this signature is answered with %d", st)
				}
			}
			if n := f.started(check); n != 0 {
				t.Fatalf("calls that were refused started %d runs", n)
			}

			st, run, _ := f.call(v.Address, good, strings.NewReader(body))
			if st != 202 || run == "" {
				t.Fatalf("a good call is answered with %d %q: %+v", st, run, f.hook(check).Calls)
			}
			// Sent again, by the sender or by somebody who recorded it and changes what is not signed.
			again := good.Clone()
			again.Set("X-GitHub-Delivery", "another one")
			again.Set("Origin", "https://elsewhere.example")
			again.Set("Sec-Fetch-Site", "cross-site")
			if check != "secret" {
				again.Set("Idempotency-Key", "another one")
			}
			if check != "standard" && check != "secret" {
				again.Set("Webhook-Id", "another one")
			}
			if check == "stripe" {
				again.Set("Stripe-Signature", "v1=00,"+again.Get("Stripe-Signature")+",v1=zz")
			}
			if check == "standard" {
				again.Set("webhook-signature", "v1,AAAA v2,AAAA "+again.Get("webhook-signature"))
				again.Set("svix-id", "another one")
			}
			for range 2 {
				if st, twice, _ := f.call(v.Address, again, strings.NewReader(body)); st != 200 || twice != run {
					t.Errorf("sent again it is answered with %d %q, and the first started %q", st, twice, run)
				}
			}
			if n := f.started(check); n != 1 {
				t.Errorf("one call started %d runs", n)
			}
			f.until(run, "done")
			mu.Lock()
			defer mu.Unlock()
			if got[check]["x-of-the-sender"] != "hello" {
				t.Errorf("the app did not get the header of the sender: %v", got[check])
			}
			for name, x := range got[check] {
				if strings.Contains(x, secret) || strings.Contains(strings.ToLower(name), "signature") {
					t.Errorf("the app got %s: %s", name, x)
				}
			}
		})
	}
}

// TestWebhookSecret: a new secret lets the one before go on for the time that is set and no longer, and at once when
// somebody says so. A new address takes the secret along, and the old one leads nowhere.
func TestWebhookSecret(t *testing.T) {
	f := hooked(t)
	n := 0
	works := func(address, secret string) int {
		t.Helper()
		n++
		body := fmt.Sprintf(`{"n":%d}`, n) // or it is the same call as before
		st, _, _ := f.call(address, signs(t, "github", secret, "", body, time.Now()), strings.NewReader(body))
		return st
	}
	a := f.hook("github").Address
	first := f.secret("github", "", false)
	second := f.secret("github", "", false)
	if x, y := works(a, first), works(a, second); x != 202 || y != 202 {
		t.Fatalf("with both secrets: %d and %d", x, y)
	}
	third := f.secret("github", "", true)
	if x, y, z := works(a, first), works(a, second), works(a, third); x != 401 || y != 401 || z != 202 {
		t.Fatalf("the ones before are to stop now: %d, %d and %d", x, y, z)
	}
	f.h.set("workflows.webhook.secret_overlap", 1)
	fourth := f.secret("github", "", false)
	time.Sleep(20 * time.Millisecond)
	if x, y := works(a, third), works(a, fourth); x != 401 || y != 202 {
		t.Fatalf("after the time of the one before: %d and %d", x, y)
	}

	f.h.set("workflows.webhook.secret_overlap", 60_000)
	fifth := f.secret("github", "", false)
	var moved hookView
	f.owner.ok("POST", f.hookOf("github")+"/address", nil, &moved)
	if moved.Address == a {
		t.Fatal("it has the same address")
	}
	if x := works(a, fifth); x != 404 {
		t.Errorf("the old address answers %d", x)
	}
	if x, y := works(moved.Address, fourth), works(moved.Address, fifth); x != 202 || y != 202 {
		t.Errorf("the new address with the secrets from before: %d and %d", x, y)
	}
	var key struct{ Rewrapped int }
	if f.owner.ok("POST", "/v1/admin/secrets/rotate", map[string]any{"confirm": true, "password": "correct horse battery"}, &key); key.Rewrapped == 0 {
		t.Fatal("no master key was changed")
	}
	if x := works(moved.Address, fifth); x != 202 {
		t.Errorf("after the change of the master key: %d %+v", x, f.hook("github").Calls[0])
	}
}

// TestWebhookLimits: what is too large, too slow or too much is sent away before it is looked at, also without a
// length, and what is not there has no more to say than that.
func TestWebhookLimits(t *testing.T) {
	f := hooked(t)
	f.h.set("workflows.webhook.max_body", 1024)
	f.h.set("workflows.webhook.read_timeout", 1000)
	a := f.hook("open").Address
	if st, _, _ := f.call(a, nil, struct{ io.Reader }{strings.NewReader(`"` + strings.Repeat("x", 2000) + `"`)}); st != 413 { // in chunks
		t.Errorf("one that is too large is answered with %d", st)
	}
	if st, _, _ := f.call(a, http.Header{"X-Large": {strings.Repeat("x", 2000)}}, strings.NewReader("1")); st != 413 {
		t.Errorf("one with headers that are too large is answered with %d", st)
	}
	slow, end := io.Pipe()
	defer func() { _ = end.Close() }()
	go func() { _, _ = end.Write([]byte(`{"a":`)) }()
	began := time.Now()
	if st, _, _ := f.call(a, nil, slow); st != 408 || time.Since(began) > 10*time.Second {
		t.Errorf("one that never ends is answered with %d after %s", st, time.Since(began))
	}
	nobody := a[:len(a)-4] + map[bool]string{true: "aaaa", false: "bbbb"}[!strings.HasSuffix(a, "aaaa")]
	if st, _, _ := f.call(nobody, nil, strings.NewReader("1")); st != 404 {
		t.Errorf("an address that nobody has answers %d", st)
	}
	if n := f.started("open"); n != 0 {
		t.Errorf("they started %d runs", n)
	}
	f.h.set("workflows.webhook.rate", 1)
	var got []int
	var last *http.Response
	for range 6 {
		st, _, res := f.call(a, nil, strings.NewReader("1"))
		if got = append(got, st); st == 429 {
			last = res
		}
	}
	if last == nil || last.Header.Get("Retry-After") == "" || f.started("open") != len(slices.DeleteFunc(got, func(st int) bool { return st != 202 })) {
		t.Errorf("one call in a second is allowed, and six at once are answered with %v", got)
	}
}

// TestWebhookRights: only who may deploy sees the address, the secret and the calls, also not by the way of a list.
func TestWebhookRights(t *testing.T) {
	f := hooked(t)
	v, secret := f.hook("secret"), f.secret("secret", "", false)
	_, run, _ := f.call(v.Address, signs(t, "secret", secret, "1", "1", time.Now()), strings.NewReader("1"))
	f.until(run, "done")
	_, address, _ := strings.Cut(v.Address, "/wf/")
	viewer, _ := f.h.member(f.owner, f.p, "vera@example.com", domain.ProjectViewer)
	stranger, _ := f.h.member(f.owner, f.p, "sam@example.com", "")
	for _, a := range [][2]string{{"GET", ""}, {"POST", "/secret"}, {"POST", "/reveal-secret?confirm=true"}, {"POST", "/address"}, {"POST", "/test"}} {
		var body any
		if a[0] == "POST" && a[1] != "/address" && !strings.HasPrefix(a[1], "/reveal") {
			body = map[string]any{}
		}
		viewer.fails(403, "", a[0], f.hookOf("secret")+a[1], body)
		stranger.fails(404, "", a[0], f.hookOf("secret")+a[1], body)
	}
	for _, u := range []string{f.base, f.base + "/runs", f.base + "/runs/" + run, f.base + "/runs/" + run + "/steps/0"} {
		if _, b := viewer.raw("GET", u, nil); strings.Contains(string(b), address) || strings.Contains(string(b), secret) {
			t.Errorf("a viewer reads the address or the secret at %s: %s", u, b)
		}
	}
	if w := f.hook("secret"); w.Address != v.Address || len(w.Calls) != 1 || w.Calls[0].Run != run {
		t.Errorf("somebody without the right changed it: %+v", w)
	}
	if st, _, _ := f.call(v.Address, signs(t, "secret", secret, "2", "1", time.Now()), strings.NewReader("1")); st != 202 {
		t.Errorf("somebody without the right changed the secret: %d", st)
	}
}

// records are the webhooks that are stored.
func (f *flows) records() (ids []string) {
	f.h.t.Helper()
	l, err := f.h.st.ListRecords(context.Background(), store.RecordFilter{Kind: "workflow.webhook"}, store.Page{Limit: 500})
	if err != nil {
		f.h.t.Fatal(err)
	}
	for _, r := range l.Items {
		ids = append(ids, r.ID)
	}
	return ids
}

// TestWebhookIsMadeOnce: several who open the page at the same moment get one address, and it goes with its service.
func TestWebhookIsMadeOnce(t *testing.T) {
	f := hooked(t)
	for _, id := range f.records() { // the page of the owner made them already
		if err := f.h.st.DeleteRecord(context.Background(), "workflow.webhook", id); err != nil {
			t.Fatal(err)
		}
	}
	got := make([]hookView, 8)
	var wg sync.WaitGroup
	for i := range got {
		wg.Go(func() { f.owner.ok("GET", f.hookOf("github"), nil, &got[i]) })
	}
	wg.Wait()
	for _, v := range got {
		if v.Address == "" || v.Address != got[0].Address {
			t.Fatalf("they have different addresses: %+v", got)
		}
	}
	if l := f.records(); len(l) != 1 {
		t.Fatalf("there are %d", len(l))
	}
	env := "/v1/environments/" + f.p.Environment.ID
	f.owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "delete", "resourceId": f.res}, nil)
	f.owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true, "confirmDestructive": true}, nil)
	for end := time.Now().Add(15 * time.Second); slices.Contains(f.records(), got[0].Address[strings.LastIndex(got[0].Address, "/")+1:]); time.Sleep(30 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the webhook of a service that was deleted is still there")
		}
	}
	if st, _, _ := f.call(got[0].Address, nil, strings.NewReader("1")); st != 404 {
		t.Errorf("its address answers %d", st)
	}
}

// TestWebhookOfMany: however many webhooks an environment has, each keeps the address that its sender has.
func TestWebhookOfMany(t *testing.T) {
	f := hooked(t)
	a := f.hook("github").Address
	for i := range 501 { // more than the store lists at once, and before this one in its order
		if err := f.h.st.PutRecord(t.Context(), &store.Record{Kind: "workflow.webhook", ID: fmt.Sprintf("0%d", i), Scope: "environment", ScopeID: f.p.Environment.ID,
			Data: json.RawMessage(fmt.Sprintf(`{"project":%q,"service":"res_of_others","workflow":"w%d","check":"open"}`, f.p.Project.ID, i))}); err != nil {
			t.Fatal(err)
		}
	}
	if b := f.hook("github").Address; b != a {
		t.Errorf("the page shows another address than the one the sender has: %s, before %s", b, a)
	}
}

// TestWebhookAfterRollback: a version checks calls in another way, somebody looks at it, and the version before comes
// back. The sender still has the secret of then.
func TestWebhookAfterRollback(t *testing.T) {
	f := hooked(t)
	a, secret := f.hook("github").Address, f.secret("github", "", false)
	for _, check := range []string{"secret", "github"} {
		f.mu.Lock()
		f.on["github"] = []workflows.Trigger{{Webhook: check}}
		f.mu.Unlock()
		f.owner.ok("POST", "/v1/services/"+f.res+"/workflows/refresh", nil, nil)
		if v := f.hook("github"); v.Check != check || v.Address != a {
			t.Fatalf("its calls are to be checked by %s: %+v", check, v)
		}
	}
	if st, _, _ := f.call(a, signs(t, "github", secret, "", "1", time.Now()), strings.NewReader("1")); st != 202 {
		t.Errorf("the sender's call is answered with %d: %+v", st, f.hook("github").Calls[0])
	}
}

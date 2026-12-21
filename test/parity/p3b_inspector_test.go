package parity

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// P3b webhook inspector (D210): a service's capture rule reaches the router
// as a managed rule (the fake ingress counts its hits on synthetic traffic),
// and a capture URL on the real server records a signed webhook, forwards it,
// and a replay with the signature kept delivers the same body and signature
// header. Recording through a real router's listener, with fall-through when
// Kild is down, is covered by core/inspector and n/caddy's TestFallThrough.

func TestInspectorRecordReplay(t *testing.T) {
	c := item(t, "inspector.record-replay")
	opsAllowLoopback(t, c)
	p := newProject(t, c)

	// The managed rule reaches the router.
	id, _ := routerService(t, p, "hooks", nil)
	p.update(t, id, map[string]any{"config": map[string]any{"capture": []map[string]any{{"path": "/*"}}}})
	p.deployOne(t, id)
	var hits ruleHits
	eventually(t, func() string { return "no hits for capture-0: " + toJSON(hits) }, func() bool {
		c.ok(t, "GET", "/v1/resources/"+id+"/router/hits?hours=1", nil, &hits)
		return hits.Hits["capture-0"] > 0
	})

	// A capture URL records and forwards; a replay delivers the same body and signature.
	rec := &opsRecorder{}
	recv := opsFake(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { rec.add(r); w.WriteHeader(http.StatusNoContent) }))
	base := p.envPath() + "/capture-urls"
	var u struct{ ID, Address string }
	c.ok(t, "POST", base, map[string]any{"name": "stripe", "targets": []map[string]any{{"url": recv.URL}}}, &u)
	path := u.Address[strings.Index(u.Address, "/v1/capture/"):]
	body := `{"id":"evt_1","type":"invoice.paid"}`
	req, _ := http.NewRequest(http.MethodPost, c.base+path+"/stripe", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Stripe-Signature", "t=1700000000,v1=abc123")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("capture answered %d", res.StatusCode)
	}
	eventually(t, func() string { return "the capture URL did not forward" }, func() bool { return len(rec.all()) == 1 })
	var page struct{ Items []struct{ ID string } }
	c.ok(t, "GET", base+"/"+u.ID+"/captures", nil, &page)
	if len(page.Items) != 1 {
		t.Fatalf("recorded %d", len(page.Items))
	}
	c.ok(t, "POST", p.envPath()+"/captures/"+page.Items[0].ID+"/replay", map[string]any{"target": "url", "url": recv.URL, "signatures": "keep"}, nil, "Idempotency-Key: parity-replay")
	got := rec.all()
	if len(got) != 2 {
		t.Fatalf("delivered %d, want the forward and the replay", len(got))
	}
	for i, r := range got {
		if string(r.Body) != body || r.Header.Get("Stripe-Signature") != "t=1700000000,v1=abc123" || r.Path != "/stripe" {
			t.Fatalf("delivery %d: %s %v %q", i, r.Path, r.Header, r.Body)
		}
	}
	if got[1].Header.Get("X-Kild-Replay") != "1" {
		t.Fatalf("the replay is not marked: %v", got[1].Header)
	}
}

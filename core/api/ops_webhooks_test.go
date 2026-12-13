package api_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

func TestWebhooksAPI(t *testing.T) {
	h := newHarness(t)
	inst := config.Ref{Scope: config.ScopeInstance}
	for k, v := range map[string]any{"webhooks.allow_http": true, "outbound.allowed_hosts": "127.0.0.0/8"} {
		if err := h.cfg.Set(inst, k, v, ""); err != nil {
			t.Fatal(err)
		}
	}
	got := make(chan http.Header, 4)
	var secret string
	recv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if err := outbound.Verify(secret, r.Header, body, 0, time.Now()); err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		got <- r.Header.Clone()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(recv.Close)

	owner := h.setupOwner()
	p := owner.project("hooks")
	base := "/v1/projects/" + p.Project.ID + "/webhooks"

	var types []struct{ Name, Group string }
	owner.ok("GET", "/v1/webhooks/event-types", nil, &types)
	if len(types) < 10 {
		t.Fatalf("catalog has %d types", len(types))
	}

	owner.fails(422, "", "POST", base, map[string]any{"name": "x", "url": recv.URL, "events": []string{"no.such"}})
	var created struct {
		Webhook struct{ ID, Name, EffectiveFormat string }
		Secret  string
	}
	owner.ok("POST", base, map[string]any{"name": "ops", "url": recv.URL, "events": []string{"*"}, "headers": map[string]string{"Authorization": "Bearer x"}}, &created)
	secret = created.Secret
	if !strings.HasPrefix(secret, "whsec_") || created.Webhook.EffectiveFormat != "standard" {
		t.Fatalf("create: %+v", created)
	}
	id := created.Webhook.ID

	// A viewer of another workspace cannot see it.
	eve := h.user(owner, "eve@example.com", "user")
	eve.fails(404, "not_found", "GET", "/v1/webhooks/"+id, nil)

	var list []struct {
		ID          string
		HeaderNames []string
	}
	owner.ok("GET", base, nil, &list)
	if len(list) != 1 || list[0].HeaderNames[0] != "Authorization" {
		t.Fatalf("list: %+v", list)
	}

	// ETag / If-Match.
	res := owner.do("GET", "/v1/webhooks/"+id, nil, nil)
	tag := res.Header.Get("ETag")
	owner.ok("PATCH", "/v1/webhooks/"+id, map[string]any{"description": "first"}, nil, "If-Match: "+tag)
	owner.fails(412, "precondition_failed", "PATCH", "/v1/webhooks/"+id, map[string]any{"description": "stale"}, "If-Match: "+tag)

	// Test event: delivered, signed, synchronous.
	var d struct {
		ID       string
		Status   string
		Attempts []struct{ StatusCode int }
	}
	owner.ok("POST", "/v1/webhooks/"+id+"/test", nil, &d)
	if d.Status != "succeeded" || d.Attempts[0].StatusCode != 204 {
		t.Fatalf("test delivery: %+v", d)
	}
	if hd := <-got; hd.Get("Authorization") != "Bearer x" || hd.Get(outbound.HeaderID) != d.ID {
		t.Fatalf("headers: %v", hd)
	}
	var page struct {
		Items []struct{ ID, EventType string }
	}
	owner.ok("GET", "/v1/webhooks/"+id+"/deliveries?eventType=webhook.*", nil, &page)
	if len(page.Items) != 1 || page.Items[0].ID != d.ID {
		t.Fatalf("deliveries: %+v", page)
	}
	owner.ok("POST", "/v1/webhook-deliveries/"+d.ID+"/redeliver", nil, &d)
	if len(d.Attempts) != 2 || (<-got).Get(outbound.HeaderID) != d.ID {
		t.Fatal("redelivery changed the webhook-id")
	}

	// The delivery log reaches live clients on the project topic.
	evs, err := h.st.EventsBefore(context.Background(), 0, []string{domain.TopicProject(p.Project.ID)}, "webhook.delivery.updated", 10)
	if err != nil || len(evs) == 0 {
		t.Fatalf("no live delivery events: %v", err)
	}

	// Secrets: reveal needs confirmation.
	owner.fails(428, "confirmation_required", "POST", "/v1/webhooks/"+id+"/reveal-secret", nil)
	var sec struct{ Secret string }
	owner.ok("POST", "/v1/webhooks/"+id+"/reveal-secret?confirm=true", nil, &sec)
	if sec.Secret != secret {
		t.Fatal("revealed a different secret")
	}

	owner.ok("POST", "/v1/webhooks/"+id+"/pause", map[string]string{"reason": "maintenance"}, nil)
	owner.ok("POST", "/v1/webhooks/"+id+"/resume", nil, nil)

	// Delete needs the name.
	owner.fails(428, "confirmation_required", "DELETE", "/v1/webhooks/"+id, nil)
	owner.ok("DELETE", "/v1/webhooks/"+id+"?confirm=ops", nil, nil)
	owner.fails(404, "not_found", "GET", "/v1/webhooks/"+id, nil)
}

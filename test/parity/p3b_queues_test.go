package parity

import (
	"fmt"
	"strings"
	"testing"
)

// P3b queues (docs/30, queues builder, D251-D254): a service is connected to
// a queue by referencing its URL and publish token; what it publishes through
// the data API reaches a function by push, and another queue's messages reach
// a function by its queue trigger. The dev instance runs fake containers that
// serve no HTTP, so push lands on an f/fake function, which records it.

type queueParityView struct {
	ID   string
	Push []struct {
		Target, State, Message string
		Delivered              int
	}
	Stats struct{ Ready, Inflight, Dead int }
}

func TestQueuesPushAndTrigger(t *testing.T) {
	c := item(t, "queues.push-and-trigger")
	p := newProject(t, c)
	runner, _, _ := runnerOf(t, c, "f/fake")
	billing := newFunction(t, p, "billing", runner, false)
	worker := newFunction(t, p, "worker", runner, false)

	orders := p.create(t, map[string]any{"name": "orders", "kind": "queue", "config": map[string]any{
		"push": []any{map[string]any{"target": billing.ID, "concurrency": 2}},
	}})
	jobs := p.create(t, map[string]any{"name": "jobs", "kind": "queue", "config": map[string]any{}})
	shop := p.service(t, "shop", nil, map[string]string{
		"ORDERS_URL":   "${{ orders.QUEUE_URL }}",
		"ORDERS_TOKEN": "${{ orders.QUEUE_PUBLISH_TOKEN }}",
	})
	p.apply(t, false, "parity: queues")
	saveSpec(t, c, worker, func(sp map[string]any) { sp["queues"] = []any{map[string]any{"queue": "jobs", "batchSize": 5}} })

	// The publisher gets the address, and the token sealed: never shown in a preview.
	got, warnings := p.resolved(t, shop)
	if u := got["ORDERS_URL"]; !strings.HasSuffix(u.Value, "/v1/data/queues/"+orders) || u.Secret {
		t.Fatalf("ORDERS_URL %+v (warnings %v): want the data API address of %s", u, warnings, orders)
	}
	if tok := got["ORDERS_TOKEN"]; !tok.Secret || tok.Value != "" {
		t.Fatalf("ORDERS_TOKEN %+v: want it sealed", tok)
	}

	publish := func(id string, body map[string]any) {
		t.Helper()
		var conn struct{ URL, Token, PublishToken string }
		c.ok(t, "GET", "/v1/queues/"+id+"/connection", nil, &conn)
		_, path, ok := strings.Cut(conn.URL, "/v1/data/")
		if !ok || !strings.HasPrefix(conn.PublishToken, "kdt_") {
			t.Fatalf("connection %+v: want a data API URL and a kdt_ token", conn)
		}
		var out struct{ ID string }
		eventually(t, func() string { return "publishing to " + id + " never succeeded" }, func() bool {
			return c.call("POST", "/v1/data/"+path+"/messages", body, &out, "Authorization: Bearer "+conn.PublishToken) == nil && out.ID != ""
		})
		// A publish-only token may not consume, and is refused on another queue.
		if code, _, b, err := c.raw("POST", "/v1/data/"+path+"/pull", map[string]any{}, "Authorization: Bearer "+conn.PublishToken); err != nil || code != 403 {
			t.Errorf("pull with the publish token: %d %s %v, want 403", code, b, err)
		}
	}
	queueTriggered := func(fn string) bool {
		for _, inv := range invocations(t, c, fn) {
			if inv.Trigger == "queue" && inv.Status == 200 {
				return true
			}
		}
		return false
	}

	publish(orders, map[string]any{"order": 1})
	var q queueParityView
	eventually(t, func() string { return fmt.Sprintf("orders was never pushed to billing: %s", toJSON(q)) }, func() bool {
		q = queueParityView{}
		c.ok(t, "GET", "/v1/queues/"+orders, nil, &q)
		return len(q.Push) == 1 && q.Push[0].Delivered >= 1 && q.Stats.Ready == 0 && q.Stats.Inflight == 0 && queueTriggered(billing.ID)
	})

	publish(jobs, map[string]any{"job": 1})
	eventually(t, func() string { return fmt.Sprintf("jobs never reached worker by its trigger: %s", toJSON(q)) }, func() bool {
		q = queueParityView{}
		c.ok(t, "GET", "/v1/queues/"+jobs, nil, &q)
		return q.Stats.Ready == 0 && q.Stats.Inflight == 0 && queueTriggered(worker.ID)
	})

	// A token for one queue never opens another.
	var conn struct{ Token string }
	c.ok(t, "GET", "/v1/queues/"+orders+"/connection", nil, &conn)
	if code, _, b, err := c.raw("POST", "/v1/data/queues/"+jobs+"/messages", map[string]any{"x": 1}, "Authorization: Bearer "+conn.Token); err != nil || code != 403 {
		t.Errorf("orders' token on jobs: %d %s %v, want 403", code, b, err)
	}
}

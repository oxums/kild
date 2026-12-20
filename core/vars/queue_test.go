package vars

import (
	"context"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

// TestQueueKindValues: a queue's QUEUE_URL and tokens resolve through a
// reference like any platform value, and the tokens are secret (redacted
// and stored sealed on the deployment), the URL is not.
func TestQueueKindValues(t *testing.T) {
	SetKindValues(domain.KindQueue, func(p Platform) map[string]string {
		return map[string]string{"QUEUE_URL": "https://k.example/v1/data/queues/" + p.ResourceID, "QUEUE_TOKEN": "kdt_tok", "QUEUE_PUBLISH_TOKEN": "kdt_pub", "NOT_LISTED": "x"}
	})
	d := domain.NewDocument()
	d.Resources["res_q"] = &domain.Resource{Kind: domain.KindQueue, Name: "orders"}
	d.Resources["res_api"] = &domain.Resource{Kind: domain.KindService, Name: "api", Variables: map[string]domain.Variable{
		"ORDERS_QUEUE_URL":   {Value: "${{ orders.QUEUE_URL }}"},
		"ORDERS_QUEUE_TOKEN": {Value: "Bearer ${{ orders.QUEUE_TOKEN }}"},
	}}
	platform := func(id string) map[string]string {
		out := map[string]string{}
		for _, v := range PlatformVars(Platform{ResourceID: id, Resource: d.Resources[id]}) {
			out[v.Name] = v.Value
		}
		return out
	}
	if got := platform("res_q"); got["NOT_LISTED"] != "" || got["QUEUE_TOKEN"] != "kdt_tok" {
		t.Errorf("queue platform values: %v (only PlatformDefs names are kept)", got)
	}
	if got := platform("res_api"); got["QUEUE_URL"] != "" {
		t.Errorf("a service has no queue values of its own: %v", got)
	}
	res, err := Resolve(context.Background(), Input{Doc: d, ResourceID: "res_api", Platform: platform})
	if err != nil {
		t.Fatal(err)
	}
	if res.Run["ORDERS_QUEUE_URL"] != "https://k.example/v1/data/queues/res_q" || res.Run["ORDERS_QUEUE_TOKEN"] != "Bearer kdt_tok" {
		t.Errorf("resolved: %v", res.Run)
	}
	if !res.Secret["ORDERS_QUEUE_TOKEN"] || res.Secret["ORDERS_QUEUE_URL"] {
		t.Errorf("secret marks: %v, want the token secret and the URL not", res.Secret)
	}
	if to, kind := NewResolver(d).Resolve("res_api", Parse("${{ orders.QUEUE_TOKEN }}")[0]); to != "res_q/QUEUE_TOKEN" || kind != "platform" {
		t.Errorf("the reference is an edge to the queue (a wire on the canvas): %q %q", to, kind)
	}
}

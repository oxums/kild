package vars

import (
	"context"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

// TestKVKindValues: a key-value store's KV_URL and tokens resolve through a
// reference, the tokens are secret and the URL is not, and the reference
// draws a wire to the store.
func TestKVKindValues(t *testing.T) {
	SetKindValues(domain.KindKV, func(p Platform) map[string]string {
		return map[string]string{"KV_URL": "https://k.example/v1/data/kv/" + p.ResourceID, "KV_TOKEN": "kdt_rw", "KV_READ_TOKEN": "kdt_r"}
	})
	d := domain.NewDocument()
	d.Resources["res_kv"] = &domain.Resource{Kind: domain.KindKV, Name: "sessions"}
	d.Resources["res_api"] = &domain.Resource{Kind: domain.KindService, Name: "api", Variables: map[string]domain.Variable{
		"SESSIONS_KV_URL":   {Value: "${{ sessions.KV_URL }}"},
		"SESSIONS_KV_TOKEN": {Value: "${{ sessions.KV_TOKEN }}"},
	}}
	platform := func(id string) map[string]string {
		out := map[string]string{}
		for _, v := range PlatformVars(Platform{ResourceID: id, Resource: d.Resources[id]}) {
			out[v.Name] = v.Value
		}
		return out
	}
	if got := platform("res_kv"); got["KV_READ_TOKEN"] != "kdt_r" || got["KV_TOKEN"] != "kdt_rw" {
		t.Errorf("kv platform values: %v", got)
	}
	res, err := Resolve(context.Background(), Input{Doc: d, ResourceID: "res_api", Platform: platform})
	if err != nil {
		t.Fatal(err)
	}
	if res.Run["SESSIONS_KV_URL"] != "https://k.example/v1/data/kv/res_kv" || res.Run["SESSIONS_KV_TOKEN"] != "kdt_rw" {
		t.Errorf("resolved: %v", res.Run)
	}
	if !res.Secret["SESSIONS_KV_TOKEN"] || res.Secret["SESSIONS_KV_URL"] {
		t.Errorf("secret marks: %v, want the token secret and the URL not", res.Secret)
	}
	if to, kind := NewResolver(d).Resolve("res_api", Parse("${{ sessions.KV_TOKEN }}")[0]); to != "res_kv/KV_TOKEN" || kind != "platform" {
		t.Errorf("the reference is an edge to the store: %q %q", to, kind)
	}
}

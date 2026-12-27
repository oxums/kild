package api_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/component"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	nfake "github.com/lu2000luk/kild/plugins/ingress/fake"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// TestPublishingUsesTheStoredSecret: the check and every edit of a saved n/cf
// or n/ts hand its component the real token, never the encrypted one of the
// database (Cloudflare answered that with "Invalid request headers").
func TestPublishingUsesTheStoredSecret(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	type conf struct {
		Token           string `json:"token"`
		HaveCertificate bool   `json:"haveCertificate"`
	}
	tested, running := make(chan conf, 10), make(chan conf, 10)
	send := func(ch chan conf, raw json.RawMessage) {
		var c conf
		_ = json.Unmarshal(raw, &c)
		ch <- c
	}
	next := func(ch chan conf) conf {
		t.Helper()
		select {
		case c := <-ch:
			return c
		case <-time.After(20 * time.Second):
			t.Fatal("the component got no config")
			return conf{}
		}
	}
	for _, id := range []string{"n/cf", "n/ts"} {
		h.host.Register(component.Definition{ID: id, Mode: component.ModeInProc, Factory: func(env *sdk.Env) (*sdk.Plugin, error) {
			p, err := nfake.New(env)
			if err != nil {
				return nil, err
			}
			p.Info.ID, p.Info.Role = id, "exposure"
			p.Info.InstanceSchema = []byte(`{"type":"object","properties":{"token":{"type":"string","x-secret":true},"wildcard":{"type":"string"},"haveCertificate":{"type":"boolean"},"dnsFree":{"type":"boolean"}}}`)
			p.Configure = func(_ context.Context, raw json.RawMessage) error { send(running, raw); return nil }
			p.Test = func(_ context.Context, raw json.RawMessage) *componentv1.TestConfigResponse {
				send(tested, raw)
				return &componentv1.TestConfigResponse{Ok: true}
			}
			return p, nil
		}})
		check := func(want string, body map[string]any) {
			t.Helper()
			owner.ok("POST", "/v1/publishing/check", body, nil)
			if got := next(tested); got.Token != want {
				t.Errorf("%s: checked with %q, want %q", id, got.Token, want)
			}
		}
		runs := func(want conf) {
			t.Helper()
			if got := next(running); got != want {
				t.Errorf("%s: runs with %+v, want %+v", id, got, want)
			}
		}
		var ci struct{ ID string }
		check("typed", map[string]any{"create": map[string]any{"component": id, "config": map[string]any{"token": "typed"}}})
		owner.ok("POST", "/v1/components", map[string]any{"component": id, "name": id, "config": map[string]any{"token": "first"}}, &ci)
		runs(conf{Token: "first"})
		check("first", map[string]any{"via": ci.ID})
		if id == "n/cf" { // the only one whose publishing keys are edited here
			owner.ok("PUT", "/v1/publishing", map[string]any{"exposure": map[string]any{"id": ci.ID, "haveCertificate": true}}, nil)
			runs(conf{"first", true})
			owner.ok("PUT", "/v1/publishing", map[string]any{"exposure": map[string]any{"id": ci.ID, "wildcard": "*.example.com", "dnsFree": true}, "confirm": true}, nil)
			if got := next(tested); got.Token != "first" {
				t.Errorf("a new wildcard was checked with %q", got.Token)
			}
			runs(conf{"first", true})
		}
		owner.ok("PUT", "/v1/components/"+ci.ID+"/config", map[string]any{"config": map[string]any{"token": "second"}}, nil)
		runs(conf{Token: "second"})
		check("second", map[string]any{"via": ci.ID, "haveCertificate": true})
		owner.ok("PUT", "/v1/components/"+ci.ID+"/config", map[string]any{"config": map[string]any{"token": nil}}, nil)
		runs(conf{})
		check("", map[string]any{"via": ci.ID}) // no secret stored
	}
}

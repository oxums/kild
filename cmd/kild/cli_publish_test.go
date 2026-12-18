package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"
)

// TestPublishKild: a name is checked with a dry run before the confirmed
// change, a refusal comes back as the server's what/why/fix, and --off sends
// an empty host.
func TestPublishKild(t *testing.T) {
	var bodies []map[string]any
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/publishing/kild" || r.Method != http.MethodPut {
			http.NotFound(w, r)
			return
		}
		var b map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &b)
		bodies = append(bodies, b)
		if b["host"] == "bad.example.org" {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"title":"Can't serve Kild there","detail":"bad.example.org is outside the zone example.com.","code":"host_outside_zone","status":409}`)
			return
		}
		_, _ = io.WriteString(w, `{"serving":{"items":[{"via":"cmp_cf","name":"Cloudflare","kind":"cf","host":"kild.example.com","url":"https://kild.example.com","state":"pending"}]},"publicUrlChange":"set"}`)
	})
	flagYes = true
	t.Cleanup(func() { flagYes = false })
	cf := kildServe{Via: "cmp_cf", Name: "Cloudflare", Kind: "cf"}
	ctx := context.Background()

	out, err := setKildServe(ctx, c, cf, "Kild.Example.com.", false, true)
	if err != nil || out == nil || len(out.Items) != 1 {
		t.Fatalf("serve: %+v, %v", out, err)
	}
	if len(bodies) != 2 || bodies[0]["dryRun"] != true || bodies[1]["confirm"] != true || bodies[1]["host"] != "kild.example.com" || bodies[1]["setPublicUrl"] != true {
		t.Fatalf("want a dry run, then the confirmed change: %v", bodies)
	}

	bodies = nil
	_, err = setKildServe(ctx, c, cf, "bad.example.org", false, false)
	var ce *cliError
	if !errors.As(err, &ce) || ce.Code != "host_outside_zone" || len(bodies) != 1 {
		t.Fatalf("a refused name: %v (%d requests), want the server's code after the dry run alone", err, len(bodies))
	}

	bodies = nil
	cf.Host, cf.URL = "kild.example.com", "https://kild.example.com"
	if _, err := setKildServe(ctx, c, cf, "", true, false); err != nil || len(bodies) != 1 || bodies[0]["host"] != "" || bodies[0]["confirm"] != nil {
		t.Fatalf("--off: %v %v", err, bodies)
	}

	// Without --yes and no terminal, a change asks for --yes instead of going ahead.
	flagYes = false
	bodies = nil
	_, err = setKildServe(ctx, c, kildServe{Via: "cmp_cf", Name: "Cloudflare", Kind: "cf"}, "kild.example.com", false, false)
	if !errors.As(err, &ce) || ce.Code != "confirmation_required" || len(bodies) != 1 {
		t.Fatalf("unconfirmed: %v %v, want confirmation_required after the dry run", err, bodies)
	}
}

func TestPickExposure(t *testing.T) {
	items := []kildServe{{Via: "cmp_cf", Name: "Cloudflare"}, {Via: "cmp_ts", Name: "Tailscale"}}
	if k, err := pickExposure(items, "tailscale"); err != nil || k.Via != "cmp_ts" {
		t.Fatalf("by name: %+v %v", k, err)
	}
	if k, err := pickExposure(items, "cmp_cf"); err != nil || k.Name != "Cloudflare" {
		t.Fatalf("by id: %+v %v", k, err)
	}
	var ce *cliError
	if _, err := pickExposure(items, "nope"); !errors.As(err, &ce) || ce.Code != "publish_via_missing" {
		t.Fatalf("unknown: %v", err)
	}
	if _, err := pickExposure(nil, "x"); !errors.As(err, &ce) || ce.Cmd == "" {
		t.Fatalf("none: %v", err)
	}
}

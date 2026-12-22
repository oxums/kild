package parity

import (
	"strings"
	"testing"
)

// P3c connection strings (docs/32, D314 to D323): off until applied, read by a
// service through references, keys that rotate without an outage, and gone from
// the services in the change that turns them off.

func TestConnectionStrings(t *testing.T) {
	c := item(t, "kv.connection-strings")
	p := newProject(t, c)
	on := map[string]any{"compat": map[string]any{"enabled": true}}
	store := p.create(t, map[string]any{"name": "sessions", "kind": "kv", "config": on})
	queue := p.create(t, map[string]any{"name": "mails", "kind": "queue", "config": on})
	api := p.service(t, "api", nil, map[string]string{
		"REDIS_URL":             "${{ sessions.REDIS_URL }}",
		"SQS_QUEUE_URL":         "${{ mails.SQS_QUEUE_URL }}",
		"AWS_SECRET_ACCESS_KEY": "${{ mails.AWS_SECRET_ACCESS_KEY }}",
		"OTHER":                 "1",
	})
	p.apply(t, false, "parity: connection strings on")

	got, warnings := p.resolved(t, api)
	if u := got["REDIS_URL"]; !u.Secret || u.Value != "" {
		t.Errorf("REDIS_URL %+v (warnings %v): want it sealed", u, warnings)
	}
	if u := got["SQS_QUEUE_URL"]; !strings.HasPrefix(u.Value, "http://kild-queue.internal/") || !strings.HasSuffix(u.Value, "/mails") {
		t.Errorf("SQS_QUEUE_URL %+v", u)
	}
	type secret struct {
		Key    struct{ ID string }
		Values map[string]string
	}
	var first, second secret
	c.ok(t, "POST", "/v1/compat/"+store+"/reveal", map[string]any{}, &first)
	if u := first.Values["REDIS_URL"]; !strings.HasPrefix(u, "redis://default:") || !strings.HasSuffix(u, "@kv-sessions.internal:6379/0") {
		t.Errorf("the revealed string does not name the store: %d values", len(first.Values))
	}

	// The SQS API answers on Kild's own address, and only to signed requests.
	if code, _, b, err := c.raw("POST", "/sqs/", nil); err != nil || code < 400 || code >= 500 {
		t.Errorf("an unsigned SQS request: %d %s %v", code, b, err)
	}

	// Rotate: another key in the variables, the old one stays until revoked.
	var rot struct {
		Key       struct{ ID string }
		Old       string
		Connected []string
	}
	c.ok(t, "POST", "/v1/compat/"+store+"/rotate", map[string]any{}, &rot)
	c.ok(t, "POST", "/v1/compat/"+store+"/reveal", map[string]any{}, &second)
	if rot.Old != first.Key.ID || second.Key.ID != rot.Key.ID || len(rot.Connected) != 1 {
		t.Errorf("rotated %+v, the first key was %s and the primary one is %s", rot, first.Key.ID, second.Key.ID)
	}
	c.ok(t, "DELETE", "/v1/compat/"+store+"/keys/"+rot.Old+"?confirm=true", nil, nil)

	// Off: staged first, then gone with the variables that read it.
	for _, id := range []string{store, queue} {
		c.ok(t, "POST", "/v1/environments/"+p.Env+"/changeset/changes", map[string]any{"op": "update", "resourceId": id,
			"patch": map[string]any{"config": map[string]any{"compat": map[string]any{"enabled": false}}}}, nil)
	}
	var v struct{ Enabled bool }
	if c.ok(t, "GET", "/v1/compat/"+store, nil, &v); !v.Enabled {
		t.Error("turning it off cut the clients before the change was applied")
	}
	p.apply(t, false, "parity: connection strings off")
	got, _ = p.resolved(t, api)
	if _, ok := got["REDIS_URL"]; ok || got["OTHER"].Value != "1" {
		t.Errorf("variables after turning it off: %+v", got)
	}
}

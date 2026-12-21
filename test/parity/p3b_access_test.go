package parity

import (
	"strings"
	"testing"
	"time"
)

// P3b access policies and share links (D199) through the public API on the
// dev instance: a policy stages (and one that needs SMTP is refused while
// none is set up, naming the setting), the password, machine tokens, "sign
// everyone out" and the project default each ask first where they should,
// and a share link is made, listed, extended, revoked, and runs out. The
// sign-in round trips themselves (password, emailed code, Kild handoff,
// tokens, the share pass) need a real router in front: core/access,
// core/router/gate and the template routers' tests run them against fakes.

func TestAccessPolicyAndShare(t *testing.T) {
	c := item(t, "access.policy-share")
	p := newProject(t, c)
	id, _ := routerService(t, p, "private", nil)
	p.apply(t, true, "parity: add private")

	// Emailed codes need SMTP: refused when staged, naming the setting.
	var cfg struct {
		Values []struct {
			Key   string `json:"key"`
			Value any    `json:"value"`
		} `json:"values"`
	}
	c.ok(t, "GET", "/v1/config", nil, &cfg)
	smtp := ""
	for _, v := range cfg.Values {
		if v.Key == "notify.smtp.host" {
			smtp, _ = v.Value.(string)
		}
	}
	if smtp == "" {
		err := c.call("POST", p.envPath()+"/changeset/changes", map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"config": map[string]any{
			"access": map[string]any{"protected": true, "methods": map[string]any{"email": map[string]any{"allow": []string{"@example.com"}}}},
		}}}, nil)
		wantStatus(t, err, 422)
		if !strings.Contains(err.Error(), "notify.smtp.host") {
			t.Fatalf("the refusal names the setting: %v", err)
		}
	}

	// A password and machine tokens: stages, applies, and the view says so.
	p.update(t, id, map[string]any{"config": map[string]any{"access": map[string]any{"protected": true, "bypass": []string{"/healthz"},
		"methods": map[string]any{"password": true, "tokens": true, "addresses": []string{"10.0.0.0/8"}}}}})
	p.apply(t, true, "parity: protect private")
	type accessView struct {
		Policy struct {
			Protected bool     `json:"protected"`
			Bypass    []string `json:"bypass"`
		} `json:"policy"`
		Own    bool `json:"own"`
		Status struct {
			HasPassword bool `json:"hasPassword"`
			Tokens      []struct {
				ID, Name, Hash string
			} `json:"tokens"`
		} `json:"status"`
		Suggest []string `json:"suggest"`
	}
	var v accessView
	c.ok(t, "GET", "/v1/resources/"+id+"/access", nil, &v)
	if !v.Policy.Protected || !v.Own || v.Status.HasPassword || len(v.Suggest) == 0 {
		t.Fatalf("view: %s", toJSON(v))
	}
	wantStatus(t, c.call("PUT", "/v1/resources/"+id+"/access/password", map[string]any{"password": "short"}, nil), 422)
	c.ok(t, "PUT", "/v1/resources/"+id+"/access/password", map[string]any{"password": "parity horse battery"}, nil)
	var tok struct {
		Token struct{ ID, Name string } `json:"token"`
		Value string                    `json:"value"`
	}
	c.ok(t, "POST", "/v1/resources/"+id+"/access/tokens", map[string]any{"name": "ci"}, &tok)
	if !strings.HasPrefix(tok.Value, "kat_") {
		t.Fatalf("token: %s", toJSON(tok))
	}
	c.ok(t, "GET", "/v1/resources/"+id+"/access", nil, &v)
	if !v.Status.HasPassword || len(v.Status.Tokens) != 1 || v.Status.Tokens[0].Hash != "" || strings.Contains(toJSON(v), tok.Value) {
		t.Fatalf("names only, never the value: %s", toJSON(v))
	}
	wantStatus(t, c.call("DELETE", "/v1/resources/"+id+"/access/tokens/"+tok.Token.ID, nil, nil), 428)
	c.ok(t, "DELETE", "/v1/resources/"+id+"/access/tokens/"+tok.Token.ID+"?confirm=true", nil, nil)
	wantStatus(t, c.call("POST", "/v1/services/"+id+"/access/sign-out-all", nil, nil), 428)
	c.ok(t, "POST", "/v1/services/"+id+"/access/sign-out-all?confirm=true", nil, nil)
	wantStatus(t, c.call("DELETE", "/v1/resources/"+id+"/access/password", nil, nil), 428)
	c.ok(t, "DELETE", "/v1/resources/"+id+"/access/password?confirm=true", nil, nil)

	// The project default: every PR preview needs a password.
	dflt := "/v1/projects/" + p.ID + "/access-default"
	c.ok(t, "PUT", dflt, map[string]any{"policy": map[string]any{"protected": true, "methods": map[string]any{"password": true}}, "previewsOnly": true}, nil)
	var d *struct {
		PreviewsOnly bool `json:"previewsOnly"`
	}
	c.ok(t, "GET", dflt, nil, &d)
	if d == nil || !d.PreviewsOnly {
		t.Fatalf("default: %s", toJSON(d))
	}
	wantStatus(t, c.call("DELETE", dflt, nil, nil), 428)
	c.ok(t, "DELETE", dflt+"?confirm=true", nil, nil)

	// The same above it (D313), previews only so nothing else on the instance changes; the overview lists all three.
	type scopeRow struct {
		Kind, ID, WorkspaceID string
		Set, CanManage        bool
	}
	var over struct{ Scopes []scopeRow }
	c.ok(t, "GET", "/v1/access-defaults?projectId="+p.ID, nil, &over)
	if len(over.Scopes) != 3 {
		t.Fatalf("the project and the scopes above it: %s", toJSON(over))
	}
	row := over.Scopes[2]
	if over.Scopes[0].Kind != "instance" || over.Scopes[1].Kind != "workspace" || row.ID != p.ID || row.Set || !row.CanManage {
		t.Fatalf("overview: %s", toJSON(over))
	}
	upper := "/v1/workspaces/" + row.WorkspaceID + "/access-default"
	c.ok(t, "PUT", upper, map[string]any{"policy": map[string]any{"protected": true, "methods": map[string]any{"password": true}}, "previewsOnly": true}, nil)
	c.ok(t, "GET", "/v1/access-defaults?projectId="+p.ID, nil, &over)
	if !over.Scopes[1].Set {
		t.Fatalf("the workspace sets one: %s", toJSON(over))
	}
	wantStatus(t, c.call("DELETE", upper, nil, nil), 428)
	c.ok(t, "DELETE", upper+"?confirm=true", nil, nil)
	c.ok(t, "GET", "/v1/instance/access-default", nil, nil)
	wantStatus(t, c.call("DELETE", "/v1/instance/access-default", nil, nil), 428)

	// A share link: made, listed, extended, revoked (asking first).
	type shareView struct {
		ID, Host, URL string
		ExpiresAt     time.Time `json:"expiresAt"`
		Version       int       `json:"version"`
		Live          bool      `json:"live"`
		HasPassword   bool      `json:"hasPassword"`
		Password      string    `json:"password"`
	}
	var s shareView
	c.ok(t, "POST", "/v1/resources/"+id+"/shares", map[string]any{"lifetimeSeconds": 3600, "password": "share pw", "maxUses": 3, "note": "parity"}, &s)
	if !strings.HasPrefix(s.Host, "share-") || s.URL != "https://"+s.Host || !s.Live || !s.HasPassword || s.Password != "" {
		t.Fatalf("share: %s", toJSON(s))
	}
	var list []shareView
	c.ok(t, "GET", p.envPath()+"/shares?resource="+id, nil, &list)
	if len(list) != 1 || list[0].ID != s.ID {
		t.Fatalf("list: %s", toJSON(list))
	}
	var ext shareView
	c.ok(t, "POST", "/v1/shares/"+s.ID+"/extend", map[string]any{"bySeconds": 3600, "ifVersion": s.Version}, &ext)
	if !ext.ExpiresAt.After(s.ExpiresAt) || ext.Version != s.Version+1 {
		t.Fatalf("extend: %s", toJSON(ext))
	}
	wantStatus(t, c.call("POST", "/v1/shares/"+s.ID+"/extend", map[string]any{"bySeconds": 3600, "ifVersion": s.Version}, nil), 409)
	wantStatus(t, c.call("DELETE", "/v1/shares/"+s.ID, nil, nil), 428)
	c.ok(t, "DELETE", "/v1/shares/"+s.ID+"?confirm=true", nil, nil)
	c.ok(t, "GET", p.envPath()+"/shares", nil, &list)
	if len(list) != 0 {
		t.Fatalf("revoked: %s", toJSON(list))
	}

	// A one-minute link runs out by itself.
	c.ok(t, "POST", "/v1/resources/"+id+"/shares", map[string]any{"lifetimeSeconds": 60}, &s)
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(time.Second) { // longer than eventually's default: the shortest link lasts a minute
		c.ok(t, "GET", p.envPath()+"/shares", nil, &list)
		if len(list) == 1 && !list[0].Live {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the link is still live: %s", toJSON(list))
		}
	}
}

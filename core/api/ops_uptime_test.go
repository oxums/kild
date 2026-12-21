package api_test

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Every route of uptime (D218, D283 to D286) answers: probes and their
// token, the subscribe form and API, subscribers, and the static copy.
func TestUptimeRoutes(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("shop")
	base := "/v1/projects/" + p.Project.ID

	var mon struct{ ID, CheckType string }
	owner.ok("POST", base+"/monitors", map[string]any{"name": "Database port", "kind": "uptime", "checkType": "tcp", "host": "db.example.com", "port": 5432}, &mon)
	if mon.CheckType != "tcp" {
		t.Fatalf("monitor %+v", mon)
	}
	owner.fails(422, "", "POST", base+"/monitors", map[string]any{"name": "No port", "kind": "uptime", "checkType": "tcp", "host": "db.example.com"})

	// Probes: the token once, redacted fallbacks, the plan, results, revocation.
	var pr struct {
		ID, Name, Token, Command string
		Fallback                 []string
		Reporting                bool
	}
	owner.ok("POST", base+"/probes", map[string]any{"name": "eu-west", "fallback": []string{"https://hooks.example.com/services/T0/B0/secret"}}, &pr)
	if !strings.HasPrefix(pr.Token, "kpr_") || !strings.Contains(pr.Command, "KILD_PROBE_TOKEN=") {
		t.Fatalf("create: %+v", pr)
	}
	owner.fails(422, "", "POST", base+"/probes", map[string]any{"name": "bad", "fallback": []string{"http://hooks.example.com/x"}})
	var lv struct {
		Items []struct {
			Token     string
			Fallback  []string
			Reporting bool
		}
	}
	owner.ok("GET", base+"/probes", nil, &lv)
	list := lv.Items
	if len(list) != 1 || list[0].Token != "" || strings.Contains(list[0].Fallback[0], "secret") || list[0].Reporting {
		t.Fatalf("list leaks or lies: %+v", list)
	}
	anon := h.client()
	anon.fails(401, "", "GET", "/v1/probe/checks", nil)
	anon.fails(401, "probe_revoked", "GET", "/v1/probe/checks", nil, "X-Kild-Probe-Token: kpr_nope.0000")
	var plan struct {
		ProbeName string
		Checks    []struct{ MonitorID string }
	}
	anon.ok("GET", "/v1/probe/checks", nil, &plan, "X-Kild-Probe-Token: "+pr.Token)
	if plan.ProbeName != "eu-west" || len(plan.Checks) != 1 || plan.Checks[0].MonitorID != mon.ID {
		t.Fatalf("plan %+v", plan)
	}
	anon.ok("POST", "/v1/probe/results", map[string]any{"results": []map[string]any{
		{"monitorId": mon.ID, "up": false, "message": "connection refused", "at": time.Now().UTC()},
		{"monitorId": "mon_not_assigned", "up": true, "message": "ignored", "at": time.Now().UTC()},
	}}, nil, "X-Kild-Probe-Token: "+pr.Token)
	owner.ok("GET", base+"/probes", nil, &lv)
	if !lv.Items[0].Reporting {
		t.Fatal("a probe that just asked for its checks is reporting")
	}
	var renewed struct{ Token string }
	owner.ok("PUT", base+"/probes/"+pr.ID, map[string]any{"newToken": true}, &renewed)
	anon.fails(401, "probe_revoked", "GET", "/v1/probe/checks", nil, "X-Kild-Probe-Token: "+pr.Token)
	anon.ok("GET", "/v1/probe/checks", nil, nil, "X-Kild-Probe-Token: "+renewed.Token)
	owner.fails(428, "", "DELETE", base+"/probes/"+pr.ID, nil)
	owner.ok("DELETE", base+"/probes/"+pr.ID+"?confirm=eu-west", nil, nil)
	anon.fails(401, "probe_revoked", "GET", "/v1/probe/checks", nil, "X-Kild-Probe-Token: "+renewed.Token)

	// Subscriptions: off while the page is off; with the page on but no SMTP,
	// the answer names the setting. Subscribers are admins only.
	anon.fails(503, "unavailable", "POST", "/v1/status-page/subscribe", map[string]any{"email": "a@example.com"})
	owner.ok("PUT", "/v1/config/instance/statuspage.page.enabled", map[string]any{"value": true}, nil)
	if pb := anon.fails(503, "unavailable", "POST", "/v1/status-page/subscribe", map[string]any{"email": "a@example.com"}); !strings.Contains(pb.Detail, "notify.smtp.host") {
		t.Fatalf("no fix: %+v", pb)
	}
	res, err := http.Post(h.srv.URL+"/status/subscribe", "application/x-www-form-urlencoded", strings.NewReader("email=a%40example.com"))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != 503 || !strings.Contains(string(body), "notify.smtp.host") || !strings.Contains(res.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatalf("form: %d %s", res.StatusCode, body)
	}
	if res := anon.do("GET", "/status/confirm?t=sub_x.y", nil, nil, "Accept: text/html"); res.StatusCode != 410 {
		t.Fatalf("a bad confirmation link: %d", res.StatusCode)
	}
	if res := anon.do("POST", "/status/unsubscribe?t=sub_x.y", nil, nil); res.StatusCode != 200 {
		t.Fatalf("one-click unsubscribe answers the same for any token: %d", res.StatusCode)
	}
	var subs struct{ Items []any }
	owner.ok("GET", "/v1/status-page/subscribers", nil, &subs)
	if subs.Items == nil {
		t.Fatal("items must be a list")
	}
	other := h.user(owner, "eve@example.com", "user")
	other.fails(403, "", "GET", "/v1/status-page/subscribers", nil)
	owner.fails(404, "", "POST", "/v1/status-page/subscribers/sub_missing/enable", nil)
	owner.ok("DELETE", "/v1/status-page/subscribers/sub_missing", nil, nil)

	// The static copy: nothing chosen yet, publish says how to choose.
	var pub struct {
		Choices    []any
		PageURL    string
		PagePublic bool
	}
	owner.ok("GET", "/v1/status-page/publish", nil, &pub)
	if pub.Choices == nil || !pub.PagePublic || !strings.HasSuffix(pub.PageURL, "/status") {
		t.Fatalf("publish view %+v", pub)
	}
	if pb := owner.fails(409, "no_site", "POST", "/v1/status-page/publish", nil); !strings.Contains(pb.Detail, "statuspage.publish.site") {
		t.Fatalf("no fix: %+v", pb)
	}
	other.fails(403, "", "GET", "/v1/status-page/publish", nil)
}

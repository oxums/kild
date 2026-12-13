package api_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

func TestNotificationsThroughAPI(t *testing.T) {
	h := newHarness(t)
	inst := config.Ref{Scope: config.ScopeInstance}
	for k, v := range map[string]any{"notify.allow_http": true, "outbound.allowed_hosts": "127.0.0.0/8", "notify.api.rate.max": 3} {
		if err := h.cfg.Set(inst, k, v, ""); err != nil {
			t.Fatal(k, err)
		}
	}
	var mu sync.Mutex
	var got []string
	slack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, string(b))
		mu.Unlock()
	}))
	defer slack.Close()

	owner := h.setupOwner()
	pr := owner.project("Shop").Project
	outsider := h.user(owner, "eve@example.com", "user")
	base := "/v1/projects/" + pr.ID + "/notification-channels"

	// Catalog.
	var evs []struct{ Name, Group string }
	owner.ok("GET", "/v1/notifications/events", nil, &evs)
	if len(evs) < 10 {
		t.Fatalf("catalog: %d events", len(evs))
	}

	// Project channels: the outsider cannot see or add them.
	outsider.fails(404, "not_found", "GET", base, nil)
	outsider.fails(404, "not_found", "POST", base, map[string]any{"name": "x", "type": "inapp"})
	var ch struct {
		ID, Name, URL string
		Enabled       bool
	}
	owner.ok("POST", base, map[string]any{"name": "#ops", "type": "slack", "url": slack.URL + "/services/T/B/secretpart", "events": []string{"custom.*"}, "minSeverity": "info"}, &ch)
	if ch.ID == "" || strings.Contains(ch.URL, "secretpart") || !ch.Enabled {
		t.Fatalf("created: %+v", ch)
	}
	owner.fails(422, "", "POST", base, map[string]any{"name": "bad", "type": "slack", "url": "ftp://x"})

	// Send a custom notification: the Slack channel and the owner's inbox get it, the token is masked.
	var sent struct{ Deduped bool }
	owner.ok("POST", "/v1/projects/"+pr.ID+"/notifications", map[string]any{"title": "Import done", "severity": "warning",
		"body": "token ghp_abcdefghijklmnopqrstuvwxyz0123456789", "dedupKey": "imp"}, &sent)
	owner.ok("POST", "/v1/projects/"+pr.ID+"/notifications", map[string]any{"title": "Import done", "dedupKey": "imp"}, &sent)
	if !sent.Deduped {
		t.Error("second send with the same dedupKey was not deduped")
	}
	outsider.fails(404, "not_found", "POST", "/v1/projects/"+pr.ID+"/notifications", map[string]any{"title": "x"})

	deadline := time.Now().Add(10 * time.Second)
	for {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("slack channel got nothing")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if strings.Contains(got[0], "ghp_") || !strings.Contains(got[0], "Import done") {
		t.Errorf("slack body: %s", got[0])
	}

	var inbox struct {
		Items []struct {
			ID, Title, Body string
			Read            bool
		}
		Unread int
	}
	owner.ok("GET", "/v1/me/notifications", nil, &inbox)
	if len(inbox.Items) != 1 || inbox.Unread != 1 || strings.Contains(inbox.Items[0].Body, "ghp_") {
		t.Fatalf("inbox: %+v", inbox)
	}
	var cnt struct{ Unread int }
	owner.ok("POST", "/v1/me/notifications/read", map[string]any{"ids": []string{inbox.Items[0].ID}}, &cnt)
	if cnt.Unread != 0 {
		t.Errorf("unread after read: %d", cnt.Unread)
	}
	owner.ok("GET", "/v1/me/notifications/unread-count", nil, &cnt)
	owner.ok("GET", "/v1/me/notifications?unread=true", nil, &inbox)
	if cnt.Unread != 0 || len(inbox.Items) != 0 {
		t.Errorf("unread filter: %d %+v", cnt.Unread, inbox)
	}
	outsider.ok("GET", "/v1/me/notifications", nil, &inbox)
	if len(inbox.Items) != 0 {
		t.Error("outsider sees the project's notification")
	}

	// Test, disable, delete with typed confirmation.
	var res struct {
		OK     bool
		Status int
	}
	owner.ok("POST", base+"/"+ch.ID+"/test", nil, &res)
	if !res.OK || res.Status != 200 {
		t.Errorf("test: %+v", res)
	}
	owner.ok("PATCH", base+"/"+ch.ID, map[string]any{"enabled": false}, &ch)
	if ch.Enabled {
		t.Error("still enabled")
	}
	owner.fails(428, "confirmation_required", "DELETE", base+"/"+ch.ID, nil)
	owner.ok("DELETE", base+"/"+ch.ID+"?confirm=%23ops", nil, nil)

	// Personal channels and preferences.
	var mine struct{ ID string }
	owner.ok("POST", "/v1/me/notification-channels", map[string]any{"name": "inbox", "type": "inapp", "minSeverity": "critical"}, &mine)
	owner.ok("POST", "/v1/me/notification-channels/"+mine.ID+"/test", nil, &res)
	if !res.OK {
		t.Errorf("in-app test: %+v", res)
	}
	outsider.fails(404, "not_found", "POST", "/v1/me/notification-channels/"+mine.ID+"/test", nil)
	var prefs struct{ Muted []string }
	owner.ok("PUT", "/v1/me/notification-preferences", map[string]any{"muted": []string{"preview.*"}, "quietHours": map[string]any{"enabled": false, "start": "22:00", "end": "07:00", "timezone": "Europe/Rome"}}, &prefs)
	if len(prefs.Muted) != 1 {
		t.Errorf("prefs: %+v", prefs)
	}
	owner.fails(422, "", "PUT", "/v1/me/notification-preferences", map[string]any{"muted": []string{"nothing.here"}, "quietHours": map[string]any{"start": "22:00", "end": "07:00"}})

	// SMTP check: admins only; unconfigured explains what to set.
	outsider.fails(403, "forbidden", "POST", "/v1/admin/notifications/smtp-test", map[string]any{})
	var smtp struct {
		OK      bool
		Message string
		Fix     string
	}
	owner.ok("POST", "/v1/admin/notifications/smtp-test", map[string]any{}, &smtp)
	if smtp.OK || !strings.Contains(smtp.Fix, "notify.smtp.host") {
		t.Errorf("smtp test: %+v", smtp)
	}

	// Rate limit (notify.api.rate.max = 3; two sends above).
	owner.ok("POST", "/v1/projects/"+pr.ID+"/notifications", map[string]any{"title": "3"}, nil)
	res429 := owner.do("POST", "/v1/projects/"+pr.ID+"/notifications", map[string]any{"title": "4"}, nil)
	if res429.StatusCode != 429 || res429.Header.Get("Retry-After") == "" {
		t.Errorf("rate limit: %d", res429.StatusCode)
	}
}

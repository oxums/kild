package api_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
)

// A service that needs longer than deploy.sleep.wake_timeout goes on starting,
// so the schedule that wakes it did not fail.
func TestScheduleWakesASlowService(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	envID := owner.project("nights").Environment.ID
	id, _ := owner.stageService(envID, "api")
	owner.ok("POST", "/v1/environments/"+envID+"/changeset/apply", map[string]any{"deploy": true}, nil)
	owner.waitStatus(envID, id, func(s statusOut) bool { return s.State == "active" })

	path := "/v1/environments/" + envID + "/sleep-schedule"
	in3days := strings.ToLower(time.Now().UTC().Add(72 * time.Hour).Weekday().String()[:3])
	schedule := func(on bool) (lastError string) {
		t.Helper()
		owner.ok("PUT", path, map[string]any{"enabled": on, "timeZone": "UTC", "windows": []any{map[string]any{"days": []string{in3days}, "wake": "08:00", "sleep": "20:00"}}}, nil)
		var v struct {
			Schedule struct {
				Asleep    bool
				LastError string
			}
		}
		for end := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if owner.ok("GET", path, nil, &v); v.Schedule.Asleep == on {
				return v.Schedule.LastError
			}
			if time.Now().After(end) {
				t.Fatalf("the schedule did nothing: %+v", v)
			}
		}
	}
	schedule(true)
	owner.waitStatus(envID, id, func(s statusOut) bool { return s.State == "sleeping" })

	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "deploy.sleep.wake_timeout", 1000, ""); err != nil {
		t.Fatal(err)
	}
	for _, c := range h.host.List() {
		if c.Component == "c/fake" {
			if _, err := h.host.Update(t.Context(), c.ID, component.UpdateRequest{Config: json.RawMessage(`{"startSeconds":0.05,"healthSeconds":2,"logLinesPerMinute":0,"tickMillis":20}`)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if msg := schedule(false); msg != "" {
		t.Errorf("a service that is slow to start counts as failed: %s", msg)
	}
	owner.waitStatus(envID, id, func(s statusOut) bool { return s.State == "active" })
}

package parity

import (
	"strings"
	"testing"
	"time"
)

// D466: with pauseWhenSleeping a sleeping service is paused, and wakes without a start.
func TestPauseWhenSleeping(t *testing.T) {
	c := item(t, "runtime.pause-when-sleeping")
	p := newProject(t, c)
	id := p.service(t, "api", map[string]any{"sleepWhenIdle": true, "pauseWhenSleeping": true}, nil)
	awake := p.deployOne(t, id)
	started := func() any { // of its container
		var out struct {
			Replicas []map[string]any `json:"replicas"`
		}
		c.ok(t, "GET", "/v1/resources/"+id+"/replicas", nil, &out)
		if len(out.Replicas) != 1 || out.Replicas[0]["startedMs"] == nil {
			t.Fatalf("its replicas: %+v", out.Replicas)
		}
		return out.Replicas[0]["startedMs"]
	}
	began := started()
	c.ok(t, "POST", "/v1/resources/"+id+"/sleep", nil, nil)
	p.waitStatus(t, id, "asleep, paused", func(s status) bool {
		return s.State == "sleeping" && s.Message == "Asleep, paused: put to sleep by hand. The next request wakes it"
	})
	c.fails(t, 409, "sleeping", "GET", "/v1/resources/"+id+"/replicas", nil) // showing them wakes nothing
	var woke deployment
	c.ok(t, "POST", "/v1/resources/"+id+"/wake", nil, &woke)
	if woke.State != "active" || woke.ID != awake.DeploymentID {
		t.Fatalf("wake answered %+v, want the same deployment active", woke)
	}
	if now := started(); now != began {
		t.Errorf("its container was started again (%v, then %v)", began, now)
	}

	// Switched off while it sleeps: nothing restarts, and it is stopped for real.
	c.ok(t, "POST", "/v1/resources/"+id+"/sleep", nil, nil)
	p.waitStatus(t, id, "asleep, paused", func(s status) bool { return strings.HasPrefix(s.Message, "Asleep, paused") })
	opsSet(t, c, "deploy.sleep.check_interval", 1000)
	p.stage(t, map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"config": map[string]any{"pauseWhenSleeping": false}}}) // applied at once: it needs nothing (D74)
	slept := p.waitStatus(t, id, "stopped instead", func(s status) bool { return strings.HasPrefix(s.Message, "Sleeping") })
	if slept.State != "sleeping" || slept.DeploymentID != awake.DeploymentID {
		t.Errorf("the switch made a deployment: %+v", slept)
	}

	// A backup in its sleep hours wakes it, and lets it sleep on.
	b := newProject(t, c)
	db := b.create(t, map[string]any{"name": "db", "kind": "service", "source": map[string]string{"image": "postgres:17"}, "config": map[string]any{"pauseWhenSleeping": true}})
	b.setVars(t, db, map[string]string{"POSTGRES_USER": "app", "POSTGRES_PASSWORD": "not-a-secret", "POSTGRES_DB": "app"})
	b.deployOne(t, db)
	day := strings.ToLower(time.Now().UTC().Add(72 * time.Hour).Weekday().String()[:3])
	c.ok(t, "PUT", b.envPath()+"/sleep-schedule", map[string]any{"enabled": true, "timeZone": "UTC",
		"windows": []any{map[string]any{"days": []string{day}, "wake": "08:00", "sleep": "20:00"}}}, nil)
	b.waitStatus(t, db, "asleep, paused", func(s status) bool { return strings.HasPrefix(s.Message, "Asleep, paused") })
	b.backupNow(t, db)
	b.waitStatus(t, db, "asleep again", func(s status) bool {
		return s.State == "sleeping" && s.Message == "Asleep, paused: a backup had woken it. The schedule or Start wakes it"
	})
}

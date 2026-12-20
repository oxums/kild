package parity

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/rotation"
	"github.com/lu2000luk/kild/core/rotation/rotationtest"
)

// P3b secret rotation (D205), the exit checks: a Postgres template's
// password rotates against a fake database engine seam (core/rotation's
// Host) and the services using it redeploy in dependency order; a second
// run, whose dependent comes up unhealthy, takes the rollback path. The
// engine's 18 edge cases are pinned in core/rotation and core/dbx.

func TestSecretRotation(t *testing.T) {
	item(t, "secrets.rotation")
	run := func(unhealthy bool) (*rotationtest.Host, *rotation.Run) {
		h := rotationtest.New(time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC))
		h.PostgresTemplate("env_1", "prj_1")
		h.Unhealthy["worker"] = unhealthy
		e := rotation.New(h, config.NewResolver(config.NewMemStore(), nil), nil)
		e.Now = func() time.Time { return h.Now }
		ctx := context.Background()
		r, err := e.Start(ctx, rotation.StartRequest{EnvironmentID: "env_1", Owner: "db", Name: "POSTGRES_PASSWORD", Trigger: rotation.TriggerManual})
		if err != nil {
			t.Fatal(err)
		}
		for range 200 {
			if got := h.Run(r.ID); got.Terminal() {
				return h, got
			}
			if at := h.Booked[r.ID]; at.After(h.Now) {
				h.Now = at
			}
			_ = e.Advance(ctx, r.ID)
			if err := h.Working("env_1", "api", "worker"); err != nil {
				t.Fatal(err)
			}
		}
		t.Fatal("the rotation did not end")
		return nil, nil
	}

	h, r := run(false)
	if r.State != rotation.StateSucceeded || !slices.Equal(h.Deploys, []string{"api@2", "worker@2"}) {
		t.Fatalf("%s, deploys %v: %s", r.State, h.Deploys, r.Error)
	}
	h, r = run(true)
	if r.State != rotation.StateRolledBack || !slices.Equal(h.Deploys, []string{"api@2", "worker@2", "api@3", "worker@3"}) {
		t.Fatalf("%s, deploys %v: %s", r.State, h.Deploys, r.Error)
	}
	if u, p := h.Creds("env_1", 3); u != "app" || p != "old-pass" {
		t.Fatalf("rolled back to %s", u)
	}
}

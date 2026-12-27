package deploy_test

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
)

// TestWakeTimes measures how long a request is held while its service wakes, on
// top of what the service itself needs (KILD_WAKE_TIMES=1). It is the measurement
// of D373, with the settings as they are shipped:
//
//	KILD_WAKE_TIMES=1 go test ./core/deploy -run TestWakeTimes -v
func TestWakeTimes(t *testing.T) {
	if os.Getenv("KILD_WAKE_TIMES") == "" {
		t.Skip("a measurement, not a check: KILD_WAKE_TIMES=1 runs it")
	}
	// The fake backend's addresses exist nowhere: they listen at once.
	deploy.SetDialReplica(t, func(context.Context, string, string) (net.Conn, error) { return nil, syscall.EHOSTUNREACH })
	for _, c := range []struct {
		name           string
		start, healthy float64 // seconds the process takes to run, and then to be seen healthy
		check          string
	}{
		{"no health check, starts in 0.3 s", 0.3, 0, ""},
		{"health check, seen healthy after 0.4 s", 0.3, 0.4, "/health"},
		{"health check, seen healthy after 2 s", 0.3, 2, "/health"},
		{"health check, seen healthy after 10 s", 0.3, 10, "/health"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			raw, _ := json.Marshal(map[string]any{"pullSeconds": 0, "startSeconds": c.start, "stopSeconds": 0.02, "healthSeconds": c.healthy, "logLinesPerMinute": 0, "tickMillis": 20})
			_, err := w.spy.Host.Update(w.ctx, w.inst["c"], component.UpdateRequest{Config: raw})
			must(t, err)
			w.set("deploy.health.poll_interval", 500) // as shipped
			w.boot(nil)
			w.setSpec(`{"source":{"image":"grafana/grafana"},"config":{"healthcheckPath":"` + c.check + `","sleepWhenIdle":true,"domains":[{"host":"` + host + `","port":8080}]}}`)
			w.waitState(w.deploy("v1").ID, domain.DeployActive, 30*time.Second)
			var sum time.Duration
			const runs = 4
			for range runs {
				_, err := w.engine().SleepResource(w.ctx, w.env.ID, w.resID)
				must(t, err)
				began := time.Now()
				_, err = w.engine().WakeResource(w.ctx, w.env.ID, w.resID)
				must(t, err)
				sum += time.Since(began)
			}
			t.Logf("%4d ms", (sum / runs).Milliseconds())
		})
	}
}

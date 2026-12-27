package parity

import (
	"errors"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// D373: a wake is one however many ask, says its steps, and its limits are settings.
func TestWakeSteps(t *testing.T) {
	c := item(t, "runtime.wake-steps")
	p := newProject(t, c)
	id := p.service(t, "api", map[string]any{"sleepWhenIdle": true}, nil)
	awake := p.deployOne(t, id)
	c.ok(t, "POST", "/v1/resources/"+id+"/sleep", nil, nil)
	p.waitStatus(t, id, "sleeping on demand", func(s status) bool { return s.State == "sleeping" })

	var wg sync.WaitGroup
	var woke [2]deployment
	var errs [2]error
	for i := range woke {
		wg.Go(func() { errs[i] = c.call("POST", "/v1/resources/"+id+"/wake", nil, &woke[i]) })
	}
	wg.Wait()
	for i, d := range woke {
		if e := (*apiError)(nil); errs[1-i] == nil && errors.As(errs[i], &e) && e.Status == 409 {
			continue // it came when the other wake was over: nothing sleeps any more
		}
		if errs[i] != nil || d.State != "active" || d.ID != awake.DeploymentID {
			t.Errorf("wake %d answered %+v, %v; want the same deployment active", i+1, d, errs[i])
		}
	}
	system := url.Values{"streams": {"system"}, "deploymentId": {awake.DeploymentID}}
	waitLog(t, c, id, system, "awake", func(l logLine) bool { return strings.HasPrefix(l.Text, "Awake in ") })
	starts := 0
	for _, l := range logs(t, c, id, system) {
		if strings.Contains(l.Text, "Waking up") {
			starts++
		}
	}
	if starts != 1 {
		t.Errorf("two requests to wake it started %d wakes", starts)
	}
	_, _, settings, err := c.raw("GET", "/v1/config", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"deploy.sleep.page_after", "deploy.sleep.machine_wait", "deploy.sleep.listen_wait", "deploy.sleep.retry_after"} {
		if !strings.Contains(string(settings), `"`+k+`"`) {
			t.Errorf("%s is no setting", k)
		}
	}
}

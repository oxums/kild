package parity

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// P2 runtime area (OXU-642): serverless, cron, pre-deploy, TCP ports, replicas.
// On kild dev the ingress and network are fakes: no packet reaches a service,
// so what is checked is the platform's side (states, schedules, port
// assignment, replica sets), each through the public API.

type opsReplicas struct {
	Replicas []struct {
		Index   int    `json:"index"`
		Handle  string `json:"handle"`
		Healthy bool   `json:"healthy"`
	} `json:"replicas"`
	DeploymentID string `json:"deploymentId"`
}

func TestRuntimeServerless(t *testing.T) {
	c := item(t, "runtime.serverless")
	opsSet(t, c, "deploy.sleep.check_interval", 1000)
	p := newProject(t, c)
	id := p.service(t, "api", map[string]any{"sleepWhenIdle": true, "sleepAfter": 10}, nil)
	awake := p.deployOne(t, id)
	slept := p.waitStatus(t, id, "sleeping after 10 s without traffic", func(s status) bool { return s.State == "sleeping" })
	if slept.DeploymentID != awake.DeploymentID {
		t.Errorf("sleeping replaced the deployment (%s → %s); it must keep the same one", awake.DeploymentID, slept.DeploymentID)
	}
	if !strings.Contains(strings.ToLower(slept.Message), "wake") {
		t.Errorf("the sleeping status %q does not say that a request wakes it", slept.Message)
	}
	if pr := c.fails(t, 409, "sleeping", "GET", "/v1/resources/"+id+"/replicas", nil); pr.Detail == "" {
		t.Error("a sleeping service's replicas answer without explaining why there are none")
	}

	var woke deployment
	c.ok(t, "POST", "/v1/resources/"+id+"/wake", nil, &woke)
	if woke.State != "active" || woke.ID != awake.DeploymentID {
		t.Fatalf("wake answered %+v, want the same deployment active", woke)
	}
	var reps opsReplicas
	c.ok(t, "GET", "/v1/resources/"+id+"/replicas", nil, &reps)
	if len(reps.Replicas) != 1 {
		t.Errorf("after waking, %d replicas run, want 1", len(reps.Replicas))
	}

	// Sleep on demand works too, and a service without sleepWhenIdle stays up.
	c.ok(t, "POST", "/v1/resources/"+id+"/sleep", nil, nil)
	p.waitStatus(t, id, "sleeping on demand", func(s status) bool { return s.State == "sleeping" })
	always := p.service(t, "always-on", nil, nil)
	p.deployOne(t, always)
	time.Sleep(12 * time.Second) // past sleepAfter and several idle checks
	if st := p.waitActive(t, always); st.State != "active" {
		t.Errorf("a service without sleepWhenIdle went %s", st.State)
	}
}

func TestRuntimeCron(t *testing.T) {
	c := item(t, "runtime.cron")
	opsSet(t, c, "deploy.fake.task_runtime", 300)
	p := newProject(t, c)
	id := p.service(t, "nightly", map[string]any{"cronSchedule": "@every 3s", "cronOverlap": "skip"}, nil)
	p.deployOne(t, id)
	type cronView struct {
		Schedule     string   `json:"schedule"`
		Overlap      string   `json:"overlap"`
		DeploymentID string   `json:"deploymentId"`
		NextRuns     []string `json:"nextRuns"`
		Runs         []struct {
			ID       string `json:"id"`
			Trigger  string `json:"trigger"`
			Status   string `json:"status"`
			ExitCode *int   `json:"exitCode"`
		} `json:"runs"`
	}
	var cv cronView
	c.ok(t, "GET", "/v1/resources/"+id+"/cron", nil, &cv)
	if cv.Schedule != "@every 3s" || cv.Overlap != "skip" || cv.DeploymentID == "" || len(cv.NextRuns) != 5 {
		t.Fatalf("cron view %+v: want the schedule, its overlap, the deployment and 5 next runs", cv)
	}
	a, err1 := time.Parse(time.RFC3339, cv.NextRuns[0])
	b, err2 := time.Parse(time.RFC3339, cv.NextRuns[1])
	if err1 != nil || err2 != nil || b.Sub(a) != 3*time.Second {
		t.Errorf("next runs %v are not 3 s apart", cv.NextRuns)
	}
	has := func(trigger string) bool {
		c.ok(t, "GET", "/v1/resources/"+id+"/cron", nil, &cv)
		for _, r := range cv.Runs {
			if r.Trigger == trigger && r.Status == "succeeded" && r.ExitCode != nil && *r.ExitCode == 0 {
				return true
			}
		}
		return false
	}
	eventually(t, func() string { return fmt.Sprintf("no scheduled run succeeded; history %+v", cv.Runs) }, func() bool { return has("schedule") })

	var run struct{ ID, Trigger string }
	c.ok(t, "POST", "/v1/resources/"+id+"/cron/run", nil, &run)
	if run.Trigger != "manual" || run.ID == "" {
		t.Errorf("run now answered %+v, want a manual run", run)
	}
	eventually(t, func() string { return fmt.Sprintf("the manual run never succeeded; history %+v", cv.Runs) }, func() bool { return has("manual") })
	waitLog(t, c, id, url.Values{"streams": {"system"}}, "scheduled run", func(l logLine) bool { return strings.Contains(l.Text, "Scheduled run finished") })

	plain := p.service(t, "web", nil, nil)
	p.deployOne(t, plain)
	c.fails(t, 409, "no_cron", "POST", "/v1/resources/"+plain+"/cron/run", nil)
}

func TestRuntimePreDeploy(t *testing.T) {
	c := item(t, "runtime.pre-deploy")
	opsSet(t, c, "deploy.fake.task_runtime", 300)
	p := newProject(t, c)
	id := p.service(t, "web", map[string]any{"preDeployCommand": "bun run migrate"}, nil)
	good := p.deployOne(t, id)
	waitLog(t, c, id, url.Values{"streams": {"system"}}, "pre-deploy", func(l logLine) bool {
		return strings.Contains(l.Text, "pre-deploy command finished with exit code 0") && l.DeploymentID == good.DeploymentID
	})

	p.update(t, id, map[string]any{"config": map[string]any{"preDeployCommand": "bun run migrate; exit 3"}})
	p.apply(t, true, "a migration that fails")
	st := p.waitStatus(t, id, "flagged as a failed deploy", func(s status) bool { return s.LastDeployFailed })
	if st.State != "active" || st.DeploymentID != good.DeploymentID {
		t.Errorf("after a failed pre-deploy command the service is %s on %s, want the old deployment %s still active", st.State, st.DeploymentID, good.DeploymentID)
	}
	var d struct{ Deployment deployment }
	c.ok(t, "GET", "/v1/deployments/"+st.FailedDeploymentID, nil, &d)
	if d.Deployment.State != "failed" || !strings.Contains(d.Deployment.Message, "exited with code 3") || !strings.Contains(d.Deployment.Message, "Fix") {
		t.Errorf("the failed deployment reads %s %q: want failed, the exit code and a fix", d.Deployment.State, d.Deployment.Message)
	}
}

func TestRuntimeTcpPort(t *testing.T) {
	c := item(t, "runtime.tcp-port")
	p := newProject(t, c)
	_, hi := opsPorts()
	lo := hi - 8 // public ports come from the parity range (kild and the OTLP receiver hold its ends)
	for k, v := range map[string]int{"ui.forms.domains.tcp_port_min": lo, "ui.forms.domains.tcp_port_max": hi - 4} {
		c.ok(t, "PUT", "/v1/config/project/"+k+"?id="+p.ID, map[string]any{"value": v}, nil)
	}
	tcp := func(public int) map[string]any {
		d := map[string]any{"kind": "tcp", "port": 5432}
		if public > 0 {
			d["publicPort"] = public
		}
		return map[string]any{"config": map[string]any{"domains": []any{d}}}
	}
	publicPort := func(r resourceView) int {
		list, _ := r.Config["domains"].([]any)
		for _, x := range list {
			if m, _ := x.(map[string]any); m["kind"] == "tcp" {
				f, _ := m["publicPort"].(float64)
				return int(f)
			}
		}
		return 0
	}
	db := p.service(t, "db", nil, nil)
	p.update(t, db, tcp(0))
	got := publicPort(p.view(t).res(t, db))
	if got < lo || got > hi-4 {
		t.Fatalf("the assigned public port %d is outside ui.forms.domains.tcp_port_min/max (%d-%d)", got, lo, hi-4)
	}
	p.update(t, db, tcp(0)) // editing the domain again keeps its port
	if again := publicPort(p.view(t).res(t, db)); again != got {
		t.Errorf("the public port moved from %d to %d on an edit", got, again)
	}
	p.deployOne(t, db)

	q := newProject(t, c)
	other := q.service(t, "db2", nil, nil)
	pr := c.fails(t, 409, "port_taken", "POST", q.envPath()+"/changeset/changes", map[string]any{"op": "update", "resourceId": other, "patch": tcp(got)})
	if !strings.Contains(pr.Detail, strconv.Itoa(got)) {
		t.Errorf("port_taken detail %q does not name the port", pr.Detail)
	}
	held := hi - 5
	if held == got { // the assigned port is published already (port_taken would answer first)
		held = hi - 6
	}
	busy, err := net.Listen("tcp", ":"+strconv.Itoa(held))
	if err != nil {
		t.Fatalf("holding port %d for the in-use check: %v", held, err)
	}
	defer func() { _ = busy.Close() }()
	c.fails(t, 409, "port_in_use", "POST", q.envPath()+"/changeset/changes", map[string]any{"op": "update", "resourceId": other, "patch": tcp(held)})
	c.fails(t, 422, "", "POST", q.envPath()+"/changeset/changes", map[string]any{"op": "update", "resourceId": other,
		"patch": map[string]any{"config": map[string]any{"domains": []any{map[string]any{"kind": "tcp", "port": 0}}}}})
}

func TestRuntimeReplicas(t *testing.T) {
	c := item(t, "runtime.replicas")
	p := newProject(t, c)
	id := p.service(t, "web", map[string]any{"replicas": 3}, nil)
	st := p.deployOne(t, id)
	var reps opsReplicas
	c.ok(t, "GET", "/v1/resources/"+id+"/replicas", nil, &reps)
	handles := map[string]bool{}
	for _, r := range reps.Replicas {
		handles[r.Handle] = true
		if !r.Healthy {
			t.Errorf("replica %d is not healthy on an active deployment", r.Index)
		}
	}
	if len(reps.Replicas) != 3 || len(handles) != 3 || reps.DeploymentID != st.DeploymentID {
		t.Fatalf("replicas %+v: want 3 distinct replicas of %s", reps, st.DeploymentID)
	}
	p.update(t, id, map[string]any{"config": map[string]any{"replicas": 1}})
	next := p.apply(t, true, "scale down")
	p.waitStatus(t, id, "active on the scaled deployment", func(s status) bool {
		return s.State == "active" && len(next.Deployments) > 0 && s.DeploymentID == next.Deployments[0].ID
	})
	eventually(t, func() string { return fmt.Sprintf("still %d replicas after scaling to 1", len(reps.Replicas)) }, func() bool {
		c.ok(t, "GET", "/v1/resources/"+id+"/replicas", nil, &reps)
		return len(reps.Replicas) == 1
	})
}

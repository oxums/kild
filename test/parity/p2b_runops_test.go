package parity

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// P2b run operations (OXU-644): cron monitoring (heartbeat pings and Kild cron
// services), the memory policy and kill line settings, and live reload of a
// file mount without a new deployment, through the public API on the fakes.

type cronMonitorView struct {
	Monitor struct{ ID string }
	Status  struct {
		State, Problem, Message string
	}
	Runs []struct {
		ID, Status, Trigger string
		Problems            []string
	}
	PingURL string `json:"pingUrl"`
}

func TestRunopsCronHeartbeat(t *testing.T) {
	c := item(t, "runops.cron-heartbeat")
	p := newProject(t, c)
	var m struct{ ID string }
	c.ok(t, "POST", "/v1/projects/"+p.ID+"/monitors", map[string]any{
		"name": "backup job", "kind": "cron", "cron": map[string]any{"source": "heartbeat", "periodSeconds": 3600},
	}, &m)
	path := "/v1/projects/" + p.ID + "/monitors/" + m.ID + "/cron"
	var v cronMonitorView
	c.ok(t, "GET", path, nil, &v)
	if v.Status.State != "new" || !strings.HasPrefix(v.PingURL, "/v1/ping/"+m.ID+"/") {
		t.Fatalf("a fresh heartbeat: %+v, want state new and a ping URL", v)
	}
	ping := v.PingURL
	pub := newClient(c.base) // pings need no login
	pub.ok(t, "POST", ping+"/start", nil, nil)
	pub.ok(t, "POST", ping+"/fail", map[string]string{"why": "disk full"}, nil)
	eventually(t, func() string { return fmt.Sprintf("a failed run did not take the monitor down: %+v", v.Status) }, func() bool {
		v = cronMonitorView{}
		c.ok(t, "GET", path, nil, &v)
		return v.Status.State == "down" && v.Status.Problem == "failed"
	})
	pub.ok(t, "POST", ping, nil, nil)
	eventually(t, func() string { return fmt.Sprintf("a good run did not bring it back up: %+v", v.Status) }, func() bool {
		v = cronMonitorView{}
		c.ok(t, "GET", path, nil, &v)
		return v.Status.State == "up"
	})
	if len(v.Runs) < 2 {
		t.Errorf("runs %+v: want the failed and the good run", v.Runs)
	}

	// A wrong token is a 404 that does not say whether the monitor exists; rotating retires the old URL.
	pub.fails(t, 404, "", "POST", "/v1/ping/"+m.ID+"/not-the-token", nil)
	c.ok(t, "POST", path+"/rotate", nil, &v)
	if v.PingURL == ping {
		t.Fatal("rotating kept the same ping URL")
	}
	pub.fails(t, 404, "", "POST", ping, nil)
	pub.ok(t, "POST", v.PingURL+"/0", nil, nil)
}

func TestRunopsCronService(t *testing.T) {
	c := item(t, "runops.cron-service")
	opsSet(t, c, "deploy.fake.task_runtime", 300) // runs end well before the next one
	p := newProject(t, c)
	id := p.service(t, "nightly", map[string]any{"cronSchedule": "@every 3s"}, nil)
	p.deployOne(t, id)
	var m struct{ ID string }
	c.ok(t, "POST", "/v1/projects/"+p.ID+"/monitors", map[string]any{
		"name": "nightly on time", "kind": "cron", "serviceId": id, "environmentId": p.Env, "cron": map[string]any{"source": "service"},
	}, &m)
	var list struct{ Items []cronMonitorView }
	eventually(t, func() string { return fmt.Sprintf("the service's cron monitor never saw a good run: %+v", list.Items) }, func() bool {
		list.Items = nil // decode fresh: json reuses slice elements
		c.ok(t, "GET", "/v1/resources/"+id+"/cron/monitors", nil, &list)
		return len(list.Items) == 1 && list.Items[0].Monitor.ID == m.ID && list.Items[0].Status.State == "up" && len(list.Items[0].Runs) > 0
	})
	// A heartbeat needs a schedule or a period.
	if err := c.call("POST", "/v1/projects/"+p.ID+"/monitors", map[string]any{"name": "x", "kind": "cron", "cron": map[string]any{"source": "heartbeat"}}, nil); err == nil {
		t.Error("a heartbeat without a schedule or period was accepted")
	}
}

func TestRunopsMemoryPolicy(t *testing.T) {
	c := item(t, "runops.memory-policy")
	p := newProject(t, c)
	id := p.service(t, "api", map[string]any{"memoryLimit": 512 << 20, "memoryPriority": "critical", "memoryKillThreshold": true, "memoryKillAt": "+50%"}, nil)
	if st := p.deployOne(t, id); st.State != "active" {
		t.Fatalf("a service with a soft limit and a kill line went %s: %s", st.State, st.Message)
	}
	cfg := p.view(t).res(t, id).Config
	if cfg["memoryPriority"] != "critical" || cfg["memoryKillThreshold"] != true || cfg["memoryKillAt"] != "+50%" {
		t.Errorf("memory settings after deploying: %v", cfg)
	}
	for _, bad := range []map[string]any{{"memoryPriority": "urgent"}, {"memoryKillAt": "lots"}} {
		if err := c.call("POST", p.envPath()+"/changeset/changes", map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"config": bad}}, nil); err == nil {
			t.Errorf("staging %v was accepted", bad)
		}
	}
	var host map[string]any
	c.ok(t, "GET", "/v1/instance/memory", nil, &host)
}

func TestRunopsLiveFileReload(t *testing.T) {
	c := item(t, "runops.live-file-reload")
	p := newProject(t, c)
	id := p.service(t, "proxy", nil, nil)
	p.update(t, id, map[string]any{"files": []map[string]any{{"path": "/etc/proxy.conf", "content": "v1", "onChange": "signal", "reloadSignal": "HUP"}}})
	p.deployOne(t, id)
	before := len(p.deployments(t, id))
	var files []struct{ ID, OnChange, ReloadSignal string }
	c.ok(t, "GET", "/v1/resources/"+id+"/files", nil, &files)
	if len(files) != 1 || files[0].OnChange != "signal" || files[0].ReloadSignal != "SIGHUP" {
		t.Fatalf("files %+v: want onChange signal, SIGHUP", files)
	}

	p.update(t, id, map[string]any{"files": []map[string]any{{"id": files[0].ID, "path": "/etc/proxy.conf", "content": "v2", "onChange": "signal", "reloadSignal": "SIGHUP"}}})
	p.apply(t, true, "parity: edit the proxy config")
	q := url.Values{"path": {"/etc/proxy.conf"}}
	eventually(t, func() string { return "the running service never saw v2" }, func() bool {
		code, _, body, err := c.raw("GET", "/v1/resources/"+id+"/fs/download?"+q.Encode(), nil)
		return err == nil && code == 200 && string(body) == "v2"
	})
	if after := len(p.deployments(t, id)); after != before {
		t.Errorf("a reloadable file change made %d new deployments, want none", after-before)
	}
	var deps []deployment
	eventually(t, func() string { return fmt.Sprintf("no deployment says the files were reloaded: %+v", deps) }, func() bool {
		deps = p.deployments(t, id)
		for _, d := range deps {
			if strings.HasPrefix(d.Message, "Reloaded /etc/proxy.conf live") {
				return true
			}
		}
		return false
	})
}

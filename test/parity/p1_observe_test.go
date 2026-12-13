package parity

import (
	"bufio"
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// Rows: Private networks, automatic domains; Deploy, build and HTTP logs,
// metrics; Canvas with connections and groups (P1).

func TestNetPrivateHostname(t *testing.T) {
	c := item(t, "net.private-hostname")
	p := newProject(t, c)
	id := p.live(t, "Billing API", nil, nil)
	r := p.view(t).res(t, id)
	if r.Hostname != "billing-api" || r.InternalHost != "billing-api.internal" {
		t.Fatalf("hostname %q internal host %q, want billing-api / billing-api.internal", r.Hostname, r.InternalHost)
	}
	p.update(t, id, map[string]any{"hostname": "billing"})
	got, _ := p.resolved(t, id)
	if v := got["KILD_PRIVATE_DOMAIN"].Value; v != "billing.internal" {
		t.Fatalf("KILD_PRIVATE_DOMAIN = %q after setting the hostname, want billing.internal", v)
	}
}

// domainService stages a service with a generated public domain, as the dashboard does.
func domainService(t *testing.T, p project, name string) (id, host string) {
	host = name + "-" + p.ID[len(p.ID)-6:] + ".kild.localhost"
	host = strings.ToLower(host)
	id = p.service(t, name, map[string]any{"domains": []map[string]any{{"kind": "generated", "host": host, "port": 8080}}}, nil)
	return id, host
}

func TestNetAutomaticDomain(t *testing.T) {
	c := item(t, "net.automatic-domain")
	p := newProject(t, c)
	id, host := domainService(t, p, "shop")
	p.deployOne(t, id)
	got, _ := p.resolved(t, id)
	if got["KILD_PUBLIC_DOMAIN"].Value != host || got["RAILWAY_PUBLIC_DOMAIN"].Value != host {
		t.Fatalf("KILD_PUBLIC_DOMAIN = %q, want %s", got["KILD_PUBLIC_DOMAIN"].Value, host)
	}
	// Routed: the router reports requests for it (the fake ingress serves synthetic traffic on live routes).
	waitLog(t, c, id, url.Values{"streams": {"http"}}, "HTTP access", func(logLine) bool { return true })
}

func TestObsBuildLogs(t *testing.T) {
	c := item(t, "obs.build-logs")
	p := newProject(t, c)
	id := p.create(t, map[string]any{"name": "app", "kind": "service", "source": map[string]string{"repo": "github.com/acme/app", "branch": "main"}})
	st := p.deployOne(t, id)
	l := waitLog(t, c, id, url.Values{"streams": {"build"}}, "build", func(l logLine) bool { return l.Text != "" })
	if l.DeploymentID != st.DeploymentID {
		t.Errorf("build line belongs to %q, want the deployment %s", l.DeploymentID, st.DeploymentID)
	}
}

func TestObsDeployLogs(t *testing.T) {
	c := item(t, "obs.deploy-logs")
	p := newProject(t, c)
	id := p.service(t, "web", nil, nil)
	st := p.deployOne(t, id)
	waitLog(t, c, id, url.Values{"streams": {"stdout,stderr"}, "deploymentId": {st.DeploymentID}}, "runtime", func(l logLine) bool {
		return l.Text != "" && (l.Stream == "stdout" || l.Stream == "stderr")
	})
}

func TestObsHttpLogs(t *testing.T) {
	c := item(t, "obs.http-logs")
	p := newProject(t, c)
	id, _ := domainService(t, p, "api")
	p.deployOne(t, id)
	l := waitLog(t, c, id, url.Values{"streams": {"http"}}, "HTTP", func(l logLine) bool { return l.Stream == "http" })
	if !strings.ContainsAny(l.Text, "/") {
		t.Errorf("an access log line without a path: %q", l.Text)
	}
}

func TestObsLogSearch(t *testing.T) {
	c := item(t, "obs.log-search")
	p := newProject(t, c)
	id := p.service(t, "web", nil, nil)
	p.deployOne(t, id)
	all := waitLog(t, c, id, url.Values{"streams": {"stdout,stderr"}}, "runtime", func(l logLine) bool { return len(strings.Fields(l.Text)) > 0 })
	word := strings.Fields(all.Text)[0]
	for _, l := range logs(t, c, id, url.Values{"q": {word}}) {
		if !strings.Contains(strings.ToLower(l.Text), strings.ToLower(word)) {
			t.Fatalf("q=%s returned %q", word, l.Text)
		}
	}
	for _, l := range logs(t, c, id, url.Values{"streams": {"system"}}) {
		if l.Stream != "system" {
			t.Fatalf("streams=system returned a %s line", l.Stream)
		}
	}
	if n := len(logs(t, c, id, url.Values{"q": {"no-line-contains-this-zz9"}})); n != 0 {
		t.Fatalf("a search for nothing returned %d lines", n)
	}
}

func TestObsLogStream(t *testing.T) {
	c := item(t, "obs.log-stream")
	p := newProject(t, c)
	id := p.service(t, "web", nil, nil)
	p.deployOne(t, id)
	ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", c.base+"/v1/resources/"+id+"/logs/stream", nil)
	req.Header.Set("Accept", "text/event-stream")
	hc := &http.Client{Jar: c.hc.Jar} // no client timeout: the stream stays open
	res, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream answered %d %s", res.StatusCode, res.Header.Get("Content-Type"))
	}
	sc := bufio.NewScanner(res.Body)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "data:") && len(sc.Text()) > len("data:") {
			return
		}
	}
	t.Fatalf("no log event arrived on the stream within %s: %v", waitTimeout, sc.Err())
}

func TestObsMetrics(t *testing.T) {
	c := item(t, "obs.metrics")
	p := newProject(t, c)
	id := p.service(t, "web", nil, nil)
	p.deployOne(t, id)
	var m struct {
		T   []int64
		CPU []float64
		Mem []uint64
		Rx  []uint64
		Tx  []uint64
	}
	eventually(t, func() string { return "metrics never showed CPU and memory use" }, func() bool {
		c.ok(t, "GET", "/v1/resources/"+id+"/metrics?range=5m", nil, &m)
		return m.CPU[len(m.CPU)-1] > 0 && m.Mem[len(m.Mem)-1] > 0
	})
	if len(m.T) != 120 || len(m.CPU) != 120 || len(m.Mem) != 120 || len(m.Rx) != 120 || len(m.Tx) != 120 {
		t.Fatalf("want 120 points per series, got t=%d cpu=%d mem=%d rx=%d tx=%d", len(m.T), len(m.CPU), len(m.Mem), len(m.Rx), len(m.Tx))
	}
	if span := time.Duration(m.T[119]-m.T[0]) * time.Millisecond; span < 4*time.Minute || span > 6*time.Minute {
		t.Fatalf("range=5m spans %s", span)
	}
}

func TestCanvasWires(t *testing.T) {
	c := item(t, "canvas.wires")
	p := newProject(t, c)
	db := p.service(t, "db", nil, nil)
	web := p.service(t, "web", nil, map[string]string{"DB_HOST": "${{ db.KILD_PRIVATE_DOMAIN }}"})
	wired := func() bool {
		for _, w := range p.view(t).Wires {
			if (w.A == db && w.B == web) || (w.A == web && w.B == db) {
				return strings.Contains(strings.Join(w.Sources, ","), "vars")
			}
		}
		return false
	}
	if !wired() {
		t.Fatalf("no vars wire between db and web: %+v", p.view(t).Wires)
	}
	if refs := p.view(t).res(t, web).References; len(refs) != 1 || refs[0] != db {
		t.Fatalf("web references %v, want [%s]", refs, db)
	}
	p.update(t, web, map[string]any{"variables": map[string]*string{"DB_HOST": nil}})
	if wired() {
		t.Fatal("the wire stayed after its last reference was removed")
	}
}

func TestCanvasPositions(t *testing.T) {
	c := item(t, "canvas.positions")
	p := newProject(t, c)
	id := p.service(t, "web", nil, nil)
	p.apply(t, false, "place")
	c.ok(t, "PUT", p.envPath()+"/positions", map[string]any{"positions": map[string]any{id: map[string]float64{"x": 321, "y": -45}}}, nil)
	if pos := p.view(t).res(t, id).Position; pos.X != 321 || pos.Y != -45 {
		t.Fatalf("position after saving: %+v", pos)
	}
}

func TestCanvasGroups(t *testing.T) {
	item(t, "canvas.groups")
	unwritten(t)
}

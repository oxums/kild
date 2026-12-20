package parity

import (
	"strings"
	"testing"
	"time"
)

// P3b image scanning (D203) and base image watch (D204) through the public
// API on the dev instance, with the fake scanner (scan.scanner fake: an
// image whose reference contains "critical" has CVE-FAKE-0001) and the fake
// builder (its base image is the FAKE_BASE_IMAGE build variable).

type scanView struct {
	State, Policy, Severity string
	Flagged                 int
	Problem                 *struct{ What, Why, Fix string }
}

func scanOn(t *testing.T, c *client) {
	t.Helper()
	opsSet(t, c, "scan.scanner", "fake")
	opsSet(t, c, "scan.enabled", true)
}

func waitScan(t *testing.T, c *client, dep string) scanView {
	t.Helper()
	var v scanView
	eventually(t, func() string { return "the scan of " + dep + " never finished; last " + toJSON(v) }, func() bool {
		return c.call("GET", "/v1/deployments/"+dep+"/scan", nil, &v) == nil && v.State != "queued" && v.State != "scanning" && v.State != "none"
	})
	return v
}

func waitDeployment(t *testing.T, p project, res, id string, ok func(deployment) bool) deployment {
	t.Helper()
	var last deployment
	eventually(t, func() string { return "deployment " + id + " never got there; last " + toJSON(last) }, func() bool {
		for _, d := range p.deployments(t, res) {
			if d.ID == id {
				last = d
				return ok(d)
			}
		}
		return false
	})
	return last
}

// Warn, block, ignore and rollback on one image with a critical finding.
func TestScanPolicy(t *testing.T) {
	c := item(t, "scan.policy")
	scanOn(t, c)
	f := newFakeRegistry(t)
	f.push("parity/scan-critical", "1", "an image with a critical finding")
	host := tagRegistry(t, f)
	p := newProject(t, c)
	web := p.create(t, map[string]any{"name": "scanned", "kind": "service", "source": map[string]string{"image": host + "/parity/scan-critical:1"}})

	// warn (the default): it deploys, and the report flags the finding.
	p.deployOne(t, web)
	first := p.deployments(t, web)[0].ID
	if v := waitScan(t, c, first); v.State != "done" || v.Flagged != 1 || v.Policy != "warn" {
		t.Fatalf("warn: %+v", v)
	}
	var env struct {
		Services []struct {
			ResourceID string
			Flagged    int
		}
	}
	c.ok(t, "GET", "/v1/environments/"+p.Env+"/scan", nil, &env)
	if len(env.Services) != 1 || env.Services[0].Flagged != 1 {
		t.Fatalf("the service card's shield: %+v", env)
	}

	// block: the next deploy of the same digest fails, naming the policy.
	c.ok(t, "PUT", "/v1/config/project/scan.policy?id="+p.ID, map[string]any{"value": "block"}, nil)
	var d struct{ ID string }
	c.ok(t, "POST", "/v1/resources/"+web+"/redeploy", nil, &d)
	if got := waitDeployment(t, p, web, d.ID, func(d deployment) bool { return d.State == "failed" }); !strings.Contains(got.Message, "Blocked by the scan policy") {
		t.Fatalf("block: %+v", got)
	}

	// ignore with a reason and an expiry: the deploy goes through.
	var ig struct{ ID string }
	c.ok(t, "POST", "/v1/projects/"+p.ID+"/scan/ignores", map[string]any{"vuln": "CVE-FAKE-0001", "reason": "tolerable_risk",
		"expires": time.Now().Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339)}, &ig)
	c.ok(t, "POST", "/v1/resources/"+web+"/redeploy", nil, &d)
	waitDeployment(t, p, web, d.ID, func(d deployment) bool { return d.State == "active" })
	if v := waitScan(t, c, d.ID); v.Flagged != 0 {
		t.Fatalf("an ignored finding is not flagged: %+v", v)
	}
	if code := c.fails(t, 422, "scan", "POST", "/v1/projects/"+p.ID+"/scan/ignores", map[string]any{"vuln": "CVE-FAKE-0001", "reason": "tolerable_risk",
		"expires": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)}); code.Detail == "" {
		t.Fatal("an ignore in the past must explain itself")
	}

	// rollback: never blocked, even with the ignore gone.
	if err := c.call("DELETE", "/v1/projects/"+p.ID+"/scan/ignores/"+ig.ID, nil, nil); err != nil {
		t.Fatal(err)
	}
	c.ok(t, "POST", "/v1/deployments/"+first+"/rollback", nil, &d)
	waitDeployment(t, p, web, d.ID, func(d deployment) bool { return d.State == "active" })
}

// A base image moves on a fake registry: the built service gets a staged update.
func TestScanBaseImageMoves(t *testing.T) {
	c := item(t, "scan.base-watch")
	f := newFakeRegistry(t)
	f.push("parity/base", "1", "base v1")
	host := tagRegistry(t, f)
	p := newProject(t, c)
	id := p.create(t, map[string]any{"name": "based", "kind": "service", "source": map[string]string{"repo": "github.com/acme/based", "branch": "main"},
		"config": map[string]any{"imageUpdates": "stage"}})
	p.setVars(t, id, map[string]string{"FAKE_BASE_IMAGE": host + "/parity/base:1"})
	p.deployOne(t, id)

	var st tagUpdate
	c.ok(t, "POST", "/v1/resources/"+id+"/image-update/check", nil, &st)
	if st.Error != "" || st.Status != "up-to-date" || !strings.HasPrefix(st.Current, "sha256:") {
		t.Fatalf("after the build the base is followed at its digest: %+v", st)
	}
	before := st.Current
	f.push("parity/base", "1", "base v2") // the tag moves
	c.ok(t, "POST", "/v1/resources/"+id+"/image-update/check", nil, &st)
	if st.Status != "staged" || st.Current != before || st.Latest == before || !strings.HasPrefix(st.Latest, "sha256:") {
		t.Fatalf("a moved base is staged: %+v", st)
	}
}

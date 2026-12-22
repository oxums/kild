package parity

import (
	"net/url"
	"slices"
	"testing"
)

// P4 microVMs (docs/33, D357) through the public API: a machine that cannot
// start VMs says why, and everything else on it goes on. Real VMs are
// `just test-kvm`.

func TestMicrovmBackend(t *testing.T) {
	c := item(t, "backends.microvm")
	p := newProject(t, c)
	app := p.service(t, "app", nil, nil)
	vol := p.create(t, map[string]any{"name": "data", "kind": "volume", "config": map[string]any{"sizeBytes": 1 << 30}})
	p.update(t, app, map[string]any{"volumes": []map[string]string{{"volume": vol, "mountPath": "/data"}}})
	p.apply(t, true, "a service with a volume")
	p.waitActive(t, app)

	const name = "Parity microVMs"
	var ci struct{ ID string }
	c.ok(t, "POST", "/v1/components", map[string]any{"component": "c/microvm", "name": name}, &ci)
	t.Cleanup(func() { _ = c.call("DELETE", "/v1/components/"+ci.ID+"?confirm="+url.QueryEscape(name), nil, nil) })

	// Without KVM the reason is the machine's; with it, that a VM mounts disk images and v/dir makes none.
	type option struct {
		ID, State, Reason string
		Provides          []string
		Usable            bool
	}
	var got option
	eventually(t, func() string { return "it never said why it cannot run a service with a volume: " + toJSON(got) }, func() bool {
		var list struct{ Options []option }
		c.ok(t, "GET", "/v1/resources/"+app+"/backends", nil, &list)
		i := slices.IndexFunc(list.Options, func(o option) bool { return o.ID == ci.ID })
		if i < 0 {
			return false
		}
		got = list.Options[i]
		return slices.Contains([]string{"backoff", "degraded", "healthy", "serving"}, got.State) && got.Reason != ""
	})
	if got.Usable || !slices.Contains(got.Provides, "volume.block") {
		t.Errorf("the backend: %s", toJSON(got))
	}
	c.fails(t, 422, "", "POST", p.envPath()+"/changeset/changes", map[string]any{"op": "update", "resourceId": app,
		"patch": map[string]any{"bindings": map[string]any{"backend": ci.ID}}})

	// Nothing changed for the service.
	c.ok(t, "POST", "/v1/resources/"+app+"/redeploy", nil, nil)
	if d := latestDeployment(t, c, app, finished); d.State != "active" {
		t.Errorf("the service on its old backend: %q: %s", d.State, d.Message)
	}
}

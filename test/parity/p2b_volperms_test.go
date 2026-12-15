package parity

import (
	"fmt"
	"os"
	"testing"
)

// P2b volume permissions (D71): a service that runs as a non-root user gets
// its volume initialised for that user (c/fake pretends; c/container copies
// up), and an existing volume is fixed with "Fix volume permissions": the
// owner suggestion, the confirmation, and the walk where the driver can.

func TestVolumePermissions(t *testing.T) {
	c := item(t, "storage.volume-permissions")
	p := newProject(t, c)
	vol := p.create(t, map[string]any{"name": "node-home", "kind": "volume", "config": map[string]any{"sizeBytes": 1 << 30}})
	app := p.service(t, "n8n", map[string]any{"runAsUser": "1000"}, nil)
	p.update(t, app, map[string]any{"volumes": []map[string]string{{"volume": vol, "mountPath": "/home/node/.n8n"}}})
	p.deployOne(t, app)
	vp := p.envPath() + "/volumes/" + vol

	var o struct {
		Owner, Source, Service, ServiceID, Reason string
		Supported                                 bool
	}
	c.ok(t, "GET", vp+"/permissions", nil, &o)
	if o.Owner != "1000:1000" || o.Source != "runAsUser" || o.ServiceID != app {
		t.Fatalf("the owner suggestion is %+v, want 1000:1000 from n8n's runAsUser", o)
	}
	c.fails(t, 422, "confirmation_required", "POST", vp+"/fix-permissions", map[string]any{"owner": "1000"})
	c.fails(t, 422, "", "POST", vp+"/fix-permissions", map[string]any{"owner": "node", "confirm": true}) // numeric only
	if !o.Supported {                                                                                    // Windows: no owners to change
		if o.Reason == "" {
			t.Fatal("the driver can't change owners and the suggestion doesn't say why")
		}
		c.fails(t, 409, "set_owner_unsupported", "POST", vp+"/fix-permissions", map[string]any{"confirm": true})
		return
	}
	self := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()) // giving files to its own user works without root
	var r struct {
		Owner          string
		Files, Changed int64
		ServiceID      string
	}
	c.ok(t, "POST", vp+"/fix-permissions", map[string]any{"owner": self, "confirm": true}, &r)
	if r.Owner != self || r.Files < 1 || r.ServiceID != app {
		t.Fatalf("fixing the permissions answered %+v, want owner %s, at least the volume's root, and n8n to restart", r, self)
	}
}

package parity

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// P4 virtual machines (docs/33, D368) through the public API, on a pretend
// backend with c/kvm's contract. Real ones are `just test-incus`.

type vmState struct {
	ID, State, Message, Image, Name string
	DiskBytes                       int64
	Snapshots                       []struct {
		Name  string
		Clean bool
	}
}

func TestVirtualMachines(t *testing.T) {
	c := item(t, "vm.lifecycle")
	p := newProject(t, c)

	var images struct {
		Items []struct {
			Alias     string
			CloudInit bool
		}
	}
	c.ok(t, "GET", "/v1/vms/images?environment="+p.Env, nil, &images)
	if len(images.Items) == 0 {
		t.Fatal("no systems to make a machine from")
	}
	const gib = 1 << 30
	id := p.create(t, map[string]any{"name": "Box", "kind": "vm", "source": map[string]any{"image": images.Items[0].Alias},
		"config": map[string]any{"cpuLimit": 2, "memoryLimit": gib, "sizeBytes": 20 * gib, "cloudInit": "#cloud-config\npackages: [nginx]"}})
	p.apply(t, true, "a machine")
	p.waitActive(t, id)
	at := "/v1/vms/" + id
	read := func() (v vmState) {
		c.ok(t, "GET", at, nil, &v)
		return v
	}
	first := read()
	if first.State != "running" || first.Image != images.Items[0].Alias || first.DiskBytes != 20*gib {
		t.Fatalf("the machine: %s", toJSON(first))
	}

	// Its system stays and its disk only grows.
	for code, patch := range map[string]map[string]any{
		"vm_disk_shrink": {"config": map[string]any{"sizeBytes": 10 * gib}},
		"vm_made":        {"config": map[string]any{"cloudInit": "#cloud-config\n{}"}},
	} {
		c.fails(t, 422, code, "POST", p.envPath()+"/changeset/changes", map[string]any{"op": "update", "resourceId": id, "patch": patch})
	}
	p.update(t, id, map[string]any{"config": map[string]any{"sizeBytes": 30 * gib, "cpuLimit": 4}})
	p.apply(t, true, "larger")
	eventually(t, func() string { return "it did not grow: " + toJSON(read()) }, func() bool { v := read(); return v.DiskBytes == 30*gib && v.State == "running" })
	if v := read(); v.Name != first.Name {
		t.Errorf("a deployment replaced the machine %s with %s", first.Name, v.Name)
	}

	// Snapshots, and back to one only with the machine's name.
	var snap struct {
		Name  string
		Clean bool
	}
	c.ok(t, "POST", at+"/snapshot", map[string]any{"name": "Before the upgrade!"}, &snap)
	if !strings.HasPrefix(snap.Name, "before-the-upgrade-") || !snap.Clean {
		t.Errorf("snapshot %+v", snap)
	}
	c.fails(t, 428, "confirmation_required", "POST", at+"/snapshots/"+snap.Name+"/restore", map[string]any{})
	c.ok(t, "POST", at+"/snapshots/"+snap.Name+"/restore", map[string]any{"confirm": "Box"}, nil)
	eventually(t, func() string { return "it does not run after the restore: " + toJSON(read()) }, func() bool { return read().State == "running" })

	// Off, on, and again.
	var v vmState
	if c.ok(t, "POST", at+"/stop", map[string]any{}, &v); v.State != "stopped" {
		t.Fatalf("after stop: %s", toJSON(v))
	}
	c.fails(t, 409, "", "POST", at+"/stop", map[string]any{})
	if c.ok(t, "POST", at+"/start", nil, &v); v.State != "running" || v.Name != first.Name {
		t.Fatalf("after start: %s", toJSON(v))
	}
	if c.ok(t, "POST", at+"/restart", map[string]any{"force": true}, &v); v.State != "running" {
		t.Fatalf("after restart: %s", toJSON(v))
	}

	// A backup comes back as a second machine beside it.
	b := p.backupNow(t, id)
	if b.Method != "machine" {
		t.Errorf("method %q", b.Method)
	}
	var r struct{ ID, State, StagedVolumeID, ChangesetID string }
	c.ok(t, "POST", "/v1/restores", map[string]string{"backupId": b.ID}, &r)
	eventually(t, func() string { return "the restore is " + r.State }, func() bool {
		c.ok(t, "GET", "/v1/restores/"+r.ID, nil, &r)
		return r.State == "ready"
	})
	c.ok(t, "POST", "/v1/restores/"+r.ID+"/swap", map[string]any{"confirm": "Box"}, &r)
	p.apply(t, true, "the restored one")
	second := ""
	for _, res := range p.view(t).Resources {
		if strings.HasPrefix(res.Name, "Box (restored") {
			second = res.ID
		}
	}
	if second == "" {
		t.Fatalf("no restored machine in %s", toJSON(p.view(t).Resources))
	}
	p.waitActive(t, second)
	c.ok(t, "GET", "/v1/vms/"+second, nil, &v)
	if v.DiskBytes != 30*gib || v.Name == first.Name || read().Name != first.Name {
		t.Errorf("the restored machine: %s, the first: %s", toJSON(v), toJSON(read()))
	}

	var all struct{ Items []vmState }
	c.ok(t, "GET", "/v1/vms?environment="+p.Env, nil, &all)
	if len(all.Items) != 2 || toJSON(all.Items[0]) != toJSON(read()) && toJSON(all.Items[1]) != toJSON(read()) {
		t.Errorf("the list has %s, and the first machine is %s", toJSON(all.Items), toJSON(read()))
	}

	// Deleting needs a confirmation, as for a database.
	p.stage(t, map[string]any{"op": "delete", "resourceId": second})
	c.fails(t, 428, "confirmation_required", "POST", p.envPath()+"/changeset/apply", map[string]any{"deploy": true})
}

// P4b (docs/36, D396). The pretend machine echoes; a real one with a browser is TestRealIncus/display.
func TestVirtualMachineDisplay(t *testing.T) {
	c := item(t, "vm.display")
	p := newProject(t, c)
	id := p.create(t, map[string]any{"name": "Desk", "kind": "vm", "source": map[string]any{"image": "debian/13/cloud"},
		"config": map[string]any{"cpuLimit": 1, "memoryLimit": 1 << 30, "sizeBytes": 10 << 30}})
	at := "/v1/vms/" + id
	c.fails(t, 404, "not_found", "POST", at+"/display", map[string]any{}) // only staged
	p.apply(t, true, "a machine")
	p.waitActive(t, id)

	var one, two struct{ Session string }
	c.ok(t, "POST", at+"/display", map[string]any{}, &one)
	c.fails(t, 409, "display_in_use", "POST", at+"/display", map[string]any{})
	c.ok(t, "POST", at+"/display", map[string]any{"takeOver": true}, &two)

	dial := func(session string, kind byte) *websocket.Conn {
		hdr := http.Header{}
		if u, err := url.Parse(c.base); err == nil && c.hc.Jar != nil {
			for _, ck := range c.hc.Jar.Cookies(u) {
				hdr.Add("Cookie", ck.Name+"="+ck.Value)
			}
		}
		if c.token != "" {
			hdr.Set("Authorization", "Bearer "+c.token)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(c.base, "http")+at+"/display/"+session, &websocket.DialOptions{HTTPHeader: hdr})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.CloseNow() })
		hello := append([]byte("REDQ"), make([]byte, 30)...) // SPICE's first message; byte 20 is the channel
		hello[20] = kind
		if err := conn.Write(ctx, websocket.MessageBinary, hello); err != nil {
			t.Fatal(err)
		}
		return conn
	}
	read := func(conn *websocket.Conn) (string, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		_, b, err := conn.Read(ctx)
		return string(b), err
	}
	if got, err := read(dial(two.Session, 1)); err != nil || !strings.HasPrefix(got, "REDQ") {
		t.Errorf("the screen: %q %v", got, err)
	}
	if got, err := read(dial(one.Session, 1)); websocket.CloseStatus(err) != 4000 {
		t.Errorf("the one that was taken over: %q %v", got, err)
	}
	code, hdr, png, err := c.raw("GET", at+"/screenshot", nil)
	if err != nil || code != 200 || hdr.Get("Content-Type") != "image/png" || !strings.HasPrefix(string(png), "\x89PNG") {
		t.Errorf("screenshot: %d %s %v", code, hdr.Get("Content-Type"), err)
	}
	c.ok(t, "POST", at+"/stop", map[string]any{}, nil)
	c.fails(t, 409, "vm_off", "POST", at+"/display", map[string]any{})
}

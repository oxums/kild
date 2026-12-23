package deploy_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// TestNetworkJoin: replicas join the environment network's namespace, resolve
// through its DNS, and carry the service's speed limits.
func TestNetworkJoin(t *testing.T) {
	w := newWorld(t)
	w.doc.Resources[w.resID].Spec = json.RawMessage(`{"source":{"repo":"github.com/acme/web","branch":"main"},
		"config":{"healthcheckPath":"/health","replicas":2,"ingressLimit":1000,"egressLimit":2000,"domains":[{"host":"` + host + `","port":8080}]}}`)
	w.boot(nil)
	d := w.waitState(w.deploy("first").ID, domain.DeployActive, 10*time.Second)
	for _, wl := range w.workloads(d.ID) {
		n := wl.GetSpec().GetNetwork()
		if n.GetNetnsPath() == "" || len(n.GetDnsServers()) == 0 || n.GetHostname() != "web" {
			t.Fatalf("%s network %v", wl.GetSpec().GetWorkloadId(), n)
		}
	}
	nc, err := w.spy.Network(w.inst["net"])
	must(t, err)
	res, err := nc.ListAttachments(w.ctx, connect.NewRequest(&networkv1.ListAttachmentsRequest{NetworkId: w.env.ID}))
	must(t, err)
	n := 0
	for _, a := range res.Msg.Attachments {
		if strings.HasPrefix(a.WorkloadId, d.ID+"-") {
			n++
			if a.GetLimits().GetIngressBps() != 1000 || a.GetLimits().GetEgressBps() != 2000 {
				t.Fatalf("limits %v", a.GetLimits())
			}
		}
	}
	if n != 2 {
		t.Fatalf("%d attachments, want 2", n)
	}
}

// TestVolumeGroup: a volume in a size group (D48) is created in the driver's
// group, mounted with its lease, and the environment view reads the group back.
func TestVolumeGroup(t *testing.T) {
	w := newWorld(t)
	volID := domain.NewID("res")
	w.doc.VolumeGroups = map[string]domain.VolumeGroup{"vg1": {Name: "shared", MaxBytes: 1 << 30}}
	w.doc.Resources[volID] = &domain.Resource{Kind: domain.KindVolume, Name: "data", VolumeGroup: "vg1",
		Icon: domain.Icon{Kind: domain.IconLucide, Value: "database"}, Spec: json.RawMessage(`{"config":{}}`)}
	r := w.doc.Resources[w.resID]
	r.Spec = json.RawMessage(`{"source":{"repo":"github.com/acme/web","branch":"main"},"config":{"healthcheckPath":"/health","replicas":1}}`)
	r.Volumes = []domain.VolumeAttachment{{Volume: volID, MountPath: "/data"}}
	w.boot(nil)
	d := w.waitState(w.deploy("first").ID, domain.DeployActive, 10*time.Second)
	wl := w.workloads(d.ID)
	if len(wl) != 1 {
		t.Fatalf("%d workloads", len(wl))
	}
	m := wl[0].GetSpec().GetMounts()
	if len(m) != 1 || m[0].GetName() != "data" || m[0].GetLeaseGeneration() == 0 {
		t.Fatalf("mounts %v", m)
	}
	g := w.engine().VolumeGroups(w.ctx, w.env, w.doc)["vg1"]
	if g == nil || g.MaxBytes != 1<<30 || !slices.Contains(g.VolumeIds, m[0].GetVolumeId()) {
		t.Fatalf("group %v", g)
	}
}

// TestVolumeDriverOfMount: a volume is asked of the driver its service is bound to
// (disk images for a microVM, D357), not of the environment's.
func TestVolumeDriverOfMount(t *testing.T) {
	w := newWorld(t)
	disks, err := w.spy.Host.Create(w.ctx, component.CreateRequest{Component: "v/fake", Name: "disks"})
	must(t, err)
	for end := time.Now().Add(15 * time.Second); ; time.Sleep(5 * time.Millisecond) { // a new driver takes calls a moment later
		if s, _ := w.spy.Host.Get(disks.ID); s.State == component.StateServing {
			break
		} else if time.Now().After(end) {
			t.Fatalf("the driver is %s: %s", s.State, s.LastError)
		}
	}
	volID, loose := domain.NewID("res"), domain.NewID("res")
	for _, id := range []string{volID, loose} {
		w.doc.Resources[id] = &domain.Resource{Kind: domain.KindVolume, Name: "data-" + id[len(id)-4:],
			Icon: domain.Icon{Kind: domain.IconLucide, Value: "database"}, Spec: json.RawMessage(`{"config":{}}`)}
	}
	r := w.doc.Resources[w.resID]
	r.Spec = json.RawMessage(`{"source":{"repo":"github.com/acme/web","branch":"main"},"config":{"healthcheckPath":"/health","replicas":1}}`)
	r.Volumes = []domain.VolumeAttachment{{Volume: volID, MountPath: "/data"}}
	r.Bindings = map[string]string{"volumeDriver": disks.ID}
	w.boot(nil)
	w.waitState(w.deploy("first").ID, domain.DeployActive, 10*time.Second)

	for id, want := range map[string]string{volID: disks.ID, loose: w.inst["v"], w.resID: disks.ID} {
		b, err := w.engine().ResourceBindings(w.ctx, w.env, w.doc, id)
		if must(t, err); b[deploy.KindVolume] != want {
			t.Errorf("%s is kept by %q, want %q", w.doc.Resources[id].Name, b[deploy.KindVolume], want)
		}
	}
	usage := w.engine().VolumeUsage(w.ctx, w.env, w.doc)
	if !usage[volID].Exists || usage[loose].Exists {
		t.Errorf("usage %+v", usage)
	}
}

type agentConns struct{ h *component.Host }

func (a agentConns) Conn(name string) component.Conn {
	c, _ := a.h.Conn(name) // the test names instances by id
	return c
}

// TestAgentComponents: with an agent, its host-side instance is the default
// binding and is reached through it; without one, the error says how to fix it.
func TestAgentComponents(t *testing.T) {
	w := newWorld(t)
	hc := &deploy.HostComponents{Host: w.spy.Host, Store: w.st, Agent: agentConns{w.spy.Host}}
	list, err := hc.Instances(w.ctx, deploy.KindContainer)
	must(t, err)
	if len(list) == 0 || list[0].ID != deploy.AgentID("", "container") || !list[0].IsDefault {
		t.Fatalf("instances %v", list)
	}
	c, err := hc.Container(deploy.AgentID("", w.inst["c"]))
	must(t, err)
	_, err = c.List(w.ctx, connect.NewRequest(&containerv1.ListRequest{}))
	must(t, err)

	_, err = (&deploy.HostComponents{Host: w.spy.Host, Store: w.st}).Container(deploy.AgentID("", "container"))
	if err == nil || !strings.Contains(err.Error(), "kild agent") {
		t.Fatal(err)
	}
}

package deploy_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

// What the server believes about a volume and what is on the machines can
// differ: its database was restored from an older backup, a disk was replaced,
// a machine is silent. Then nothing is deleted, written over or started empty.

// rewind gives the server's database back what it said about a volume, and a
// move of it, as a restored backup does. The server has to be off.
func (c *cluster) rewind(key string, l store.VolumeLease, m *deploy.Move, workloads ...string) {
	c.t.Helper()
	ls, err := c.st.VolumeLeases(c.ctx)
	must(c.t, err)
	for _, x := range ls {
		if x.Volume == key {
			must(c.t, c.st.DeleteVolumeLease(c.ctx, key, x.Generation))
		}
	}
	if l.Volume != "" {
		must(c.t, c.st.PutVolumeLease(c.ctx, &l, 0))
	}
	if m != nil {
		c.putMove(m, "volume.move.live")
	}
	must(c.t, c.st.DeletePlacements(c.ctx, workloads...)) // no row: on the server
}

func (c *cluster) putMove(m *deploy.Move, scope string) {
	c.t.Helper()
	raw, err := json.Marshal(m)
	must(c.t, err)
	must(c.t, c.st.PutRecord(c.ctx, &store.Record{Kind: deploy.KindMove, ID: m.ID, Scope: scope, ScopeID: c.env.ID, Data: raw}))
}

func (c *cluster) liveMove() *deploy.Move {
	c.t.Helper()
	ms, err := c.engine().Moves(c.ctx, c.env.ID, true, 10)
	must(c.t, err)
	if len(ms) != 1 {
		c.t.Fatalf("%d moves are on their way", len(ms))
	}
	return ms[0]
}

// TestOlderDatabaseDuringMove: the database is from the middle of a move that
// ended long ago. The move is taken up again, and must neither copy the old data
// over the new nor delete the new as "what this move wrote".
func TestOlderDatabaseDuringMove(t *testing.T) {
	t.Parallel()
	for name, dropped := range map[string]bool{"the old copy is there": false, "the old copy was deleted": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, "fra")
			vol, key := c.onServer(nil)
			var was store.VolumeLease
			var during *deploy.Move
			c.boot(step("move."+deploy.MoveCopying+".done", func() {
				was, _ = c.lease(key)
				during = c.liveMove()
			}))
			d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
			c.write("server", key, "rows", "old")
			if m := c.moved(c.move(vol, "fra", "").ID); m.State != deploy.MoveDone || during == nil || !during.Volumes[0].Wrote {
				t.Fatalf("%+v; %+v", m, during)
			}
			c.write("fra", key, "rows", "newest")
			if dropped {
				must(t, c.engine().DropCopy(c.ctx, c.env.ID, vol, "server"))
				c.until("the old copy is deleted", 10*time.Second, func() bool { return c.data("server", key, "") == "" })
			}
			c.kill()
			c.rewind(key, was, during, d.ID+"-0")
			c.boot(nil)
			if m := c.moved(during.ID); m.State != deploy.MoveFailed {
				t.Fatalf("%+v", m)
			}
			time.Sleep(2500 * time.Millisecond) // two looks at old copies
			if got := c.read("fra", key, "rows"); got != "newest" || len(c.runs("server")) != 0 {
				t.Fatalf("fra has %q, the server runs %v", got, c.runs("server"))
			}
			if dropped { // nothing says where it is but a person
				if m := c.moved(c.move(vol, "fra", deploy.DataThere).ID); m.State != deploy.MoveDone {
					t.Fatalf("%+v", m)
				}
			}
			d2 := c.waitState(c.deploy("v2").ID, domain.DeployActive, 20*time.Second)
			if on := c.on(d2.ID); on != "fra" || c.read("fra", key, "rows") != "newest" || !slices.Equal(c.writers(key), []string{"fra"}) {
				t.Fatalf("on %s with %q, writers %v", on, c.read("fra", key, "rows"), c.writers(key))
			}
		})
	}
}

// TestOlderDatabaseKeepsUsedCopy: the database calls the copy "old, to be
// deleted" that has been in use again since.
func TestOlderDatabaseKeepsUsedCopy(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra")
	vol, key := c.onServer(nil)
	c.boot(nil)
	d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	if m := c.moved(c.move(vol, "fra", "").ID); m.State != deploy.MoveDone {
		t.Fatalf("%+v", m)
	}
	c.until("the lease is settled", 10*time.Second, func() bool { l, _ := c.lease(key); return l.State == placement.LeaseReady })
	was, detail := c.lease(key)
	if m := c.moved(c.move(vol, "server", "").ID); m.State != deploy.MoveDone {
		t.Fatalf("%+v", m)
	}
	c.write("server", key, "rows", "newest")
	c.kill()
	detail.Kept[0].Until = time.Now().Add(-time.Hour)
	was.Detail, _ = json.Marshal(detail)
	c.rewind(key, was, nil, d.ID+"-0")
	c.boot(nil)
	c.until("it is kept for a person", 10*time.Second, func() bool {
		ls, err := c.st.VolumeLeases(c.ctx)
		must(t, err)
		return len(ls) == 0 || slices.ContainsFunc(placement.ReadLease(ls[0]).Kept, func(k placement.Kept) bool { return k.Until.IsZero() })
	})
	if got := c.read("server", key, "rows"); got != "newest" {
		t.Fatalf("the server has %q", got)
	}
	if err := c.engine().DropCopy(c.ctx, c.env.ID, vol, "server"); err == nil {
		t.Error("the copy in use was deleted as an old one")
	}
}

// TestOlderDatabaseBeforeMove: the database is from before the volume had a
// lease. The server's own machine does not make an empty one for a service that ran.
func TestOlderDatabaseBeforeMove(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra")
	vol, key := c.onServer(nil)
	c.boot(nil)
	d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	c.write("server", key, "rows", "precious")
	if m := c.moved(c.move(vol, "fra", "").ID); m.State != deploy.MoveDone {
		t.Fatalf("%+v", m)
	}
	must(t, c.engine().DropCopy(c.ctx, c.env.ID, vol, "server"))
	c.until("the old copy is deleted", 10*time.Second, func() bool { return c.data("server", key, "") == "" })
	c.kill()
	c.rewind(key, store.VolumeLease{}, nil, d.ID+"-0")
	c.boot(nil)
	time.Sleep(1500 * time.Millisecond)
	if c.data("server", key, "") != "" || len(c.runs("server")) != 0 {
		t.Fatalf("it was started empty: the server runs %v", c.runs("server"))
	}
	d2 := c.waitState(c.deploy("v2").ID, domain.DeployActive, 20*time.Second)
	if on := c.on(d2.ID); on != "fra" || c.read("fra", key, "rows") != "precious" {
		t.Fatalf("on %s with %q", on, c.read("fra", key, "rows"))
	}
}

// TestLastCopyStays: the disk of the machine a volume moved to was replaced.
// The old copy's time runs out, and it is all there is.
func TestLastCopyStays(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra")
	must(t, c.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "placement.move.keep_old", 4000, ""))
	vol, key := c.onServer(nil)
	c.boot(nil)
	c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	c.write("server", key, "rows", "precious")
	if m := c.moved(c.move(vol, "fra", "").ID); m.State != deploy.MoveDone {
		t.Fatalf("%+v", m)
	}
	dirs, _ := filepath.Glob(filepath.Join(c.of("fra").dir, "*", "volumes", key))
	for _, p := range dirs {
		must(t, os.RemoveAll(p))
	}
	if len(dirs) == 0 {
		t.Fatal("fra never had it")
	}
	c.until("the last copy is kept for a person", 15*time.Second, func() bool {
		_, detail := c.lease(key)
		return len(detail.Kept) == 1 && detail.Kept[0].Until.IsZero()
	})
	if err := c.engine().DropCopy(c.ctx, c.env.ID, vol, "server"); !errors.Is(err, store.ErrConflict) {
		t.Errorf("deleting the last copy: %v", err)
	}
	if got := c.read("server", key, "rows"); got != "precious" {
		t.Fatalf("the server has %q", got)
	}
}

// TestSharedStorageUndo: on network storage two machines write the same files,
// so a move is only undone once the target said that nothing runs there.
func TestSharedStorageUndo(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra")
	root, err := json.Marshal(map[string]string{"sharedRoot": t.TempDir()})
	must(t, err)
	for _, m := range c.ms {
		_, err := m.host.Update(c.ctx, "dir", component.UpdateRequest{Config: root})
		must(t, err)
		m.serves(t)
	}
	if caps, err := c.driver("fra").GetCapabilities(c.ctx, connect.NewRequest(&volumev1.GetCapabilitiesRequest{})); err != nil || !caps.Msg.GetCapabilities().GetShared() {
		t.Skip("no file locks here, so storage is never shared:", err)
	}
	vol, _ := c.onServer(nil)
	c.boot(step("move."+deploy.MoveStarting, func() { c.lose("fra", time.Minute) }))
	c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	id := c.move(vol, "fra", "").ID
	c.until("it waits for fra", 20*time.Second, func() bool { return strings.Contains(c.liveMove().Message, "Waits for fra to answer") })
	time.Sleep(1500 * time.Millisecond)
	if n := len(c.runs("server")); n != 0 {
		t.Fatalf("the server runs %d, and fra may write", n)
	}
	c.comeBack("fra")
	if m := c.moved(id); m.State != deploy.MoveFailed || m.Error == "" {
		t.Fatalf("%+v", m)
	}
	c.until("it runs where it was", 10*time.Second, func() bool { return len(c.runs("server")) == 1 && len(c.runs("fra")) == 0 })
	if err := c.engine().DropCopy(c.ctx, c.env.ID, vol, "fra"); err == nil || errors.Is(err, store.ErrNotFound) {
		t.Errorf("deleting the volume as its own old copy: %v", err)
	}
}

// TestVolumesComeTogether: a service whose two volumes are on two machines
// cannot run, and moving one of them to the other is how it can.
func TestVolumesComeTogether(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra")
	vol, key := c.onServer(nil)
	other := domain.NewID("res")
	c.doc.Resources[other] = &domain.Resource{Kind: domain.KindVolume, Name: "more", Icon: domain.Icon{Kind: domain.IconLucide, Value: "database"}, Spec: json.RawMessage(`{"config":{}}`)}
	r := c.doc.Resources[c.resID]
	r.Volumes = append(r.Volumes, domain.VolumeAttachment{Volume: other, MountPath: "/more"})
	for _, x := range []struct{ id, on, node string }{{vol, "server", placement.Server}, {other, "fra", "nd_fra"}} {
		k := deploy.VolumeKey(c.env.ID, x.id)
		_, err := c.driver(x.on).Create(c.ctx, connect.NewRequest(&volumev1.CreateRequest{Spec: &volumev1.VolumeSpec{VolumeId: k}}))
		must(t, err)
		detail, _ := json.Marshal(placement.LeaseDetail{Driver: "dir"})
		must(t, c.st.PutVolumeLease(c.ctx, &store.VolumeLease{Volume: k, EnvironmentID: c.env.ID, ResourceID: x.id, Node: x.node, Generation: 1, State: placement.LeaseReady, Detail: detail}, 0))
		c.write(x.on, k, "rows", "of "+x.on)
	}
	c.boot(nil)
	d := c.deploy("v1")
	c.until("it says what is wrong", 10*time.Second, func() bool {
		cur, err := c.st.GetDeployment(c.ctx, d.ID)
		return err == nil && strings.Contains(cur.Message, "cannot use both")
	})
	if m := c.moved(c.move(vol, "fra", "").ID); m.State != deploy.MoveDone || len(m.Volumes) != 1 {
		t.Fatalf("%+v", m)
	}
	c.waitState(d.ID, domain.DeployActive, 20*time.Second)
	if on := c.on(d.ID); on != "fra" || c.read("fra", key, "rows") != "of server" || c.read("fra", deploy.VolumeKey(c.env.ID, other), "rows") != "of fra" {
		t.Fatalf("on %s", on)
	}
}

// TestMoveNothingYet: a volume that was given a machine and never made there
// goes elsewhere without data, and stays what it is when that is undone.
func TestMoveNothingYet(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra")
	vol, key := c.onServer(nil)
	detail, _ := json.Marshal(placement.LeaseDetail{Driver: "dir"})
	must(t, c.st.PutVolumeLease(c.ctx, &store.VolumeLease{Volume: key, EnvironmentID: c.env.ID, ResourceID: vol, Node: "nd_fra", Generation: 1, State: placement.LeaseNew, Detail: detail}, 0))
	c.boot(step("move."+deploy.MoveFinishing, func() {
		_, err := c.engine().CancelMove(c.ctx, c.env.ID, vol)
		must(t, err)
	}))
	if m := c.moved(c.move(vol, "server", "").ID); m.State != deploy.MoveFailed {
		t.Fatalf("%+v", m)
	}
	if l, _ := c.lease(key); l.State != placement.LeaseNew || l.Node != "nd_fra" {
		t.Fatalf("after the undo: %+v", l)
	}
	if m := c.moved(c.move(vol, "server", "").ID); m.State != deploy.MoveDone {
		t.Fatalf("%+v", m)
	}
	d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	if on := c.on(d.ID); on != "server" || c.data("fra", key, "") != "" {
		t.Fatalf("on %s", on)
	}
}

// TestMoveTakenOver: a server that slept through its job's lease does not write
// over what another one made of the move meanwhile.
func TestMoveTakenOver(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra")
	vol, _ := c.onServer(nil)
	c.boot(step("move."+deploy.MoveFinishing, func() {
		m := c.liveMove()
		m.Rev, m.State, m.Message = m.Rev+1, deploy.MoveFailed, "The other server was here"
		c.putMove(m, "environment")
	}))
	c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	id := c.move(vol, "fra", "").ID
	c.moved(id)
	time.Sleep(time.Second)
	if m := c.moved(id); m.Message != "The other server was here" {
		t.Fatalf("%+v", m)
	}
}

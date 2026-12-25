package deploy_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	cfake "github.com/lu2000luk/kild/plugins/container/fake"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func TestPlaceOf(t *testing.T) {
	dirs, named, disks := []string{"dir"}, []string{"named"}, []string{"block"}
	for _, c := range []struct {
		name string
		a, b deploy.VolumePlace
		same bool
	}{
		{"two backends, one driver", deploy.PlaceOf("agent:container", "agent:dir", dirs), deploy.PlaceOf("agent:gvisor", "agent:dir", dirs), true},
		{"another machine", deploy.PlaceOf("agent:container", "agent:dir", dirs), deploy.PlaceOf("agent@nd_x:container", "agent@nd_x:dir", dirs), true},
		{"another driver", deploy.PlaceOf("agent:container", "agent:dir", dirs), deploy.PlaceOf("agent:container", "agent:zfs", dirs), false},
		{"disk images", deploy.PlaceOf("agent:container", "agent:dir", dirs), deploy.PlaceOf("agent:microvm", "agent:image", disks), false},
		{"the backend's own", deploy.PlaceOf("agent:container", "agent:dir", dirs), deploy.PlaceOf("cmp_docker", "agent:dir", named), false},
		{"its own whatever the driver", deploy.PlaceOf("cmp_docker", "agent:zfs", named), deploy.PlaceOf("cmp_docker", "agent:dir", named), true},
	} {
		if got := c.a.Same(c.b); got != c.same {
			t.Errorf("%s: %s and %s: same %v", c.name, c.a, c.b, got)
		}
	}
}

// namedVolumes is c/fake as a backend that keeps volumes itself, like c/docker.
func namedVolumes(env *sdk.Env) (*sdk.Plugin, error) {
	p, err := cfake.New(env)
	if err != nil {
		return nil, err
	}
	mount := p.Mount
	p.Info.ID, p.Info.Provides = "c/named", []string{"netns", "volume.named"}
	p.Mount = func(mux *http.ServeMux, opts ...connect.HandlerOption) {
		mount(mux, opts...)
		at := containerv1connect.ContainerServiceGetCapabilitiesProcedure
		mux.Handle(at, connect.NewUnaryHandler(at, func(context.Context, *connect.Request[containerv1.GetCapabilitiesRequest]) (*connect.Response[containerv1.GetCapabilitiesResponse], error) {
			return connect.NewResponse(&containerv1.GetCapabilitiesResponse{Capabilities: &containerv1.Capabilities{
				VolumeKinds: []string{"named"}, Network: containerv1.NetworkAttachment_NETWORK_ATTACHMENT_NETNS}}), nil
		}, opts...))
	}
	return p, nil
}

// places is a server with one more backend and volume driver of each sort.
func places(t *testing.T, hook func(ctx context.Context, step, depID string) error) (c *cluster, vol string) {
	t.Helper()
	c = newCluster(t)
	c.one = true
	c.cfg.WorkspacesFrom(func(string) (string, error) { return c.proj.WorkspaceID, nil })
	must(t, c.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "deploy.component.retry_budget", 200, ""))
	server := c.of("server").host
	server.Register(component.Definition{ID: "c/named", Mode: component.ModeInProc, Factory: namedVolumes})
	fast := `{"pullSeconds":0.01,"startSeconds":0.05,"stopSeconds":0.02,"healthSeconds":0.1,"logLinesPerMinute":0,"tickMillis":20}`
	for _, f := range [][3]string{{"gvisor", "c/fake", fast}, {"docker", "c/named", fast}, {"image", "v/fake", `{}`}} {
		_, err := server.Create(c.ctx, component.CreateRequest{ID: f[0], Component: f[1], Name: f[0], Config: json.RawMessage(f[2])})
		must(t, err)
	}
	c.of("server").serves(t)
	vol = c.service(nil, true)
	c.boot(hook)
	return c, vol
}

func (c *cluster) set(scope config.Scope, id, kind, to string) {
	c.t.Helper()
	ref := config.Ref{Scope: scope, ID: id}
	if to == "" {
		must(c.t, c.cfg.Reset(ref, "deploy.instance."+kind))
		return
	}
	must(c.t, c.cfg.Set(ref, "deploy.instance."+kind, to, ""))
}

// refused deploys, and wants it stopped before it touched anything, with a message that says all of want.
func (c *cluster) refused(live *domain.Deployment, want ...string) {
	c.t.Helper()
	d := c.waitState(c.deploy("changed").ID, domain.DeployFailed, 15*time.Second)
	for _, w := range want {
		if !strings.Contains(d.Message, w) {
			c.t.Errorf("no %q in: %s", w, d.Message)
		}
	}
	if why, err := c.engine().StartsEmpty(c.ctx, c.env, c.doc, c.resID); err != nil || why != d.Message {
		c.t.Errorf("asked before, it says %q (%v), and the deployment %q", why, err, d.Message)
	}
	if now, err := c.st.GetDeployment(c.ctx, live.ID); err != nil || now.State != domain.DeployActive {
		c.t.Fatalf("what ran is %v now (%v)", now.State, err)
	}
}

func (c *cluster) goes() *domain.Deployment {
	c.t.Helper()
	return c.waitState(c.deploy("next").ID, domain.DeployActive, 15*time.Second)
}

func (c *cluster) rollback(to *domain.Deployment) string {
	c.t.Helper()
	var d *domain.Deployment
	must(c.t, c.st.Tx(c.ctx, func(tx store.Tx) (err error) {
		d, err = c.engine().Rollback(c.ctx, tx, to, "Rollback")
		return err
	}))
	return d.ID
}

// TestNoEmptyVolumes: a setting, an environment's binding or a default that
// moves a service away from its volumes' data stops its next deployment, and
// what runs goes on. A choice on the service itself is let through.
func TestNoEmptyVolumes(t *testing.T) {
	t.Parallel()
	c, vol := places(t, nil)
	key := deploy.VolumeKey(c.env.ID, vol)
	live := c.goes()
	first := live
	c.write("server", key, "rows", "precious")

	// The volume driver, at every level.
	c.set(config.ScopeInstance, "", "v", "agent:image")
	c.refused(live, "volume data would start empty", "the directories of agent:dir", "the directories of agent:image", "deploy.instance.v is agent:image for the whole server",
		"kild config set deploy.instance.v agent:dir,", "choose agent:container under Container backend", "kild backup now web")
	if m, _ := filepath.Glob(filepath.Join(c.of("server").dir, "*image*", "volumes", key)); len(m) != 0 {
		t.Fatalf("an empty volume was made: %v", m)
	}
	c.set(config.ScopeInstance, "", "v", "agent:dir")
	for scope, id := range map[config.Scope]string{config.ScopeWorkspace: c.proj.WorkspaceID, config.ScopeProject: c.proj.ID, config.ScopeEnvironment: c.env.ID} {
		c.set(scope, id, "v", "agent:image")
		c.refused(live, "for this "+string(scope), "kild config set deploy.instance.v agent:dir --scope "+string(scope)+" --id "+id)
		c.set(scope, id, "v", "")
	}
	c.doc.Bindings = map[string]string{"volumeDriver": "agent:image"}
	c.refused(live, "the environment's bindings.volumeDriver is agent:image", `bindings.volumeDriver to "agent:dir" in the project file`)
	c.doc.Bindings = nil

	// The backend is the service's own choice, the driver is not: it would have kept its data there.
	r := c.doc.Resources[c.resID]
	r.Bindings = map[string]string{"backend": "agent:gvisor"}
	live = c.goes()
	c.set(config.ScopeInstance, "", "v", "agent:image")
	c.refused(live, "deploy.instance.v is agent:image", `(3) Move it: make a backup (kild backup now web), choose agent:image under Volume driver in its Settings, Deploy`, "choose agent:dir under Volume driver")
	r.Bindings = nil

	// A project's own setting is gone: going back is setting it there again, not for the whole server.
	c.set(config.ScopeProject, c.proj.ID, "v", "agent:dir")
	live = c.goes() // and a refused deployment left nothing behind that counts as the last place
	c.set(config.ScopeProject, c.proj.ID, "v", "")
	c.refused(live, "kild config set deploy.instance.v agent:dir --scope project --id "+c.proj.ID)
	c.set(config.ScopeInstance, "", "v", "agent:dir")

	// Another backend with the same driver has the same data. One that keeps volumes itself has not.
	c.set(config.ScopeInstance, "", "c", "agent:gvisor")
	live = c.goes()
	c.set(config.ScopeInstance, "", "c", "agent:docker")
	c.refused(live, "the named volumes of agent:docker", "kild config set deploy.instance.c agent:gvisor", "choose agent:gvisor under Container backend")

	// A driver that came with the backend's volumes is no consent: only the choice that changed counts.
	r.Bindings = map[string]string{"volumeDriver": "agent:image"}
	c.refused(live, "would start empty")

	// Chosen on the service itself.
	r.Bindings = map[string]string{"backend": "agent:docker"}
	named := c.goes()
	c.set(config.ScopeInstance, "", "c", "agent:container")
	live = c.goes()

	// It no longer names one, and what it inherits is another place: going back is the service's own choice.
	r.Bindings = nil
	c.refused(live, "no longer names its own container backend", "the named volumes of agent:docker", "(1) Leave only this service")

	// Rollbacks bring their own backend, and find their old data there.
	c.waitState(c.rollback(first), domain.DeployActive, 15*time.Second)
	live = c.waitState(c.rollback(named), domain.DeployActive, 15*time.Second)

	// Without its data it would be a new, empty volume.
	must(t, os.RemoveAll(filepath.Dir(c.data("server", key, ""))))
	d := c.waitState(c.rollback(first), domain.DeployFailed, 15*time.Second)
	if !strings.Contains(d.Message, "the version you roll back to ran there") {
		t.Errorf("rollback: %s", d.Message)
	}
	if now, err := c.st.GetDeployment(c.ctx, live.ID); err != nil || now.State != domain.DeployActive {
		t.Fatalf("what ran is %v now (%v)", now.State, err)
	}
}

// TestEmptyVolumesLetThrough: where there is no data to lose, or it is not there any more, nothing is refused.
func TestEmptyVolumesLetThrough(t *testing.T) {
	t.Parallel()
	c, vol := places(t, nil)
	c.set(config.ScopeInstance, "", "v", "agent:image") // a first deployment has nothing to compare with
	c.goes()
	c.set(config.ScopeInstance, "", "v", "agent:dir") // the volume never held anything
	live := c.goes()
	c.write("server", deploy.VolumeKey(c.env.ID, vol), "rows", "precious")

	// A new environment, a preview for one, starts on its own volumes.
	was := c.env
	c.set(config.ScopeInstance, "", "v", "agent:image")
	c.env = &domain.Environment{ProjectID: c.proj.ID, Name: "preview"}
	must(t, c.st.CreateEnvironment(c.ctx, c.env, c.doc))
	c.goes()
	c.env = was

	// The driver that has the data is gone: refused, as nobody can tell, and the service's own choice is the way through.
	must(t, c.of("server").host.Stop(c.ctx, "dir"))
	c.refused(live, "could not ask whether its data is still there", "Get agent:container and agent:dir to answer again")
	c.doc.Resources[c.resID].Bindings = map[string]string{"volumeDriver": "agent:image"}
	c.goes()
}

// TestRestoredIntoNamedVolumes: a restore's volume has had no deployment yet. On
// a backend with volumes of its own the driver only knows its name.
func TestRestoredIntoNamedVolumes(t *testing.T) {
	t.Parallel()
	c, _ := places(t, nil)
	c.set(config.ScopeInstance, "", "c", "agent:docker")
	live := c.goes()
	vol := c.service(nil, true)
	c.set(config.ScopeInstance, "", "c", "agent:container")
	_, err := c.driver("server").Create(c.ctx, connect.NewRequest(&volumev1.CreateRequest{Spec: &volumev1.VolumeSpec{VolumeId: deploy.VolumeKey(c.env.ID, vol)}}))
	must(t, err)
	c.refused(live, "the named volumes of agent:docker")
	c.service(nil, true) // one that nobody filled
	c.goes()
}

// TestVolumeBackAtAnEarlierService: whoever had the volume last counts, not when this service had it.
func TestVolumeBackAtAnEarlierService(t *testing.T) {
	t.Parallel()
	c, _ := places(t, nil)
	a, b := c.resID, domain.NewID("res")
	first := c.goes()
	other := *c.doc.Resources[a]
	other.Name, other.Hostname, other.Bindings = "other", "other", map[string]string{"backend": "agent:docker"}
	other.Spec = json.RawMessage(`{"source":{"image":"web:1"},"config":{"healthcheckPath":"/health","replicas":1}}`)
	c.doc.Resources[b] = &other
	c.resID = b
	c.goes()
	c.resID = a
	c.refused(first, "the named volumes of agent:docker")
}

// TestRefusedSparesTheOneInFlight: a deployment that is refused does not cancel the one before it, which may have stopped what ran.
func TestRefusedSparesTheOneInFlight(t *testing.T) {
	t.Parallel()
	var block atomic.Bool
	held, release := make(chan string, 8), make(chan struct{})
	c, vol := places(t, func(ctx context.Context, step, id string) error {
		if step == "deploying" && block.Load() {
			held <- id
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
	live := c.goes()
	c.write("server", deploy.VolumeKey(c.env.ID, vol), "rows", "precious")
	block.Store(true)
	next := c.deploy("next")
	if id := <-held; id != next.ID {
		t.Fatalf("%s is held, not %s", id, next.ID)
	}
	c.set(config.ScopeInstance, "", "v", "agent:image")
	c.refused(live, "would start empty")
	block.Store(false)
	close(release)
	c.waitState(next.ID, domain.DeployActive, 15*time.Second)
}

// TestVolumePlaceAfterMove: a volume that moved to another machine did not change its driver.
func TestVolumePlaceAfterMove(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "fra")
	vol, key := c.onServer(nil)
	c.boot(nil)
	c.goes()
	c.write("server", key, "rows", "precious")
	if m := c.moved(c.move(vol, "fra", "").ID); m.State != deploy.MoveDone {
		t.Fatalf("%+v", m)
	}
	if d := c.goes(); c.on(d.ID) != "fra" || c.read("fra", key, "rows") != "precious" {
		t.Fatalf("on %s: %s", c.on(d.ID), c.read("fra", key, "rows"))
	}
}

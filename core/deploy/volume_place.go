package deploy

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/logmark"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

// A volume has its data with one volume driver, or in the container backend's
// own named volumes. A changed setting can point a service at another one, where
// the same volume is new and empty. A deployment that would start on that is
// refused before anything is stopped or made, unless the service itself says so.

// VolumePlace is where the data of a service's volumes is.
type VolumePlace struct {
	ID  string // the instance that has it: the volume driver, or the backend itself
	How string // "directories", "disk images", "volume claims", "named volumes"
}

// PlaceOf says where a backend with this volume driver keeps volumes. kinds are
// what it mounts (Capabilities.volume_kinds, or its component's "volume.<kind>").
func PlaceOf(backend, driver string, kinds []string) VolumePlace {
	switch {
	case slices.Contains(kinds, "dir"):
		return VolumePlace{Anywhere(driver), "directories"}
	case slices.Contains(kinds, "named"):
		return VolumePlace{Anywhere(backend), namedVolumes}
	case slices.Contains(kinds, "claim"):
		return VolumePlace{Anywhere(driver), volumeClaims}
	}
	return VolumePlace{Anywhere(driver), "disk images"}
}

const (
	namedVolumes = "named volumes" // of the backend itself
	volumeClaims = "volume claims"
)

func (p VolumePlace) String() string { return "the " + p.How + " of " + p.ID }

// Same: a volume has the same data in both. Which machine it is on does not count.
func (p VolumePlace) Same(o VolumePlace) bool { return p.ID == o.ID }

// Anywhere is an instance's id without its machine: a volume that moved to a node did not change its driver.
func Anywhere(id string) string {
	if _, name, ok := ParseAgentID(id); ok {
		return AgentID("", name)
	}
	return id
}

// Chosen says where a deployment's binding came from (From*), for messages.
type Chosen struct {
	From   string      `json:"from"`
	Ref    *config.Ref `json:"ref,omitempty"`    // FromSetting: the level it is set at
	Locked string      `json:"locked,omitempty"` // FromSetting: the variable or file that sets it
}

// chosen is where the backend and the volume driver of r came from.
func (e *Engine) chosen(ctx context.Context, chain config.Chain, doc *domain.Document, r *domain.Resource) (map[string]Chosen, error) {
	out := map[string]Chosen{}
	for _, kind := range []string{KindContainer, KindVolume} {
		_, from, err := e.pick(ctx, chain, doc, r, kind)
		if err != nil {
			return nil, err
		}
		c := Chosen{From: from}
		if from == FromSetting {
			s := e.cfg.Resolve(setInstance[kind].Key, chain)
			if c.Ref = s.Ref; s.Ref == nil {
				c.Locked = s.Locked
			}
		}
		out[kind] = c
	}
	return out, nil
}

var kindNames = map[string]string{KindContainer: "container backend", KindVolume: "volume driver"}

// why says what made id this deployment's instance of kind.
func (c Chosen) why(kind, id string) string {
	switch c.From {
	case FromResource:
		return fmt.Sprintf("the service's own %s is %s", kindNames[kind], id)
	case FromEnvironment:
		return fmt.Sprintf("the environment's bindings.%s is %s", aspects[kind], id)
	case FromSetting:
		at := "the whole server"
		if c.Locked != "" {
			at += " in " + c.Locked
		} else if c.Ref != nil && c.Ref.Scope != config.ScopeInstance {
			at = "this " + string(c.Ref.Scope)
		}
		return fmt.Sprintf("the setting deploy.instance.%s is %s for %s", kind, id, at)
	case FromDefault:
		return fmt.Sprintf("%s is the default %s", id, kindNames[kind])
	case FromOnly:
		return fmt.Sprintf("%s is the only %s that is turned on", id, kindNames[kind])
	}
	return fmt.Sprintf("its %s is %s", kindNames[kind], id)
}

// level orders where a choice can come from: the higher one wins.
func (c Chosen) level() int {
	if c.From == FromEnvironment {
		return 9
	}
	if c.Ref != nil {
		return 1 + slices.Index([]config.Scope{config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment}, c.Ref.Scope)
	}
	return 0
}

// back is how to make kind was again, at the level that changed it.
func (c Chosen) back(kind, was string) string {
	switch {
	case c.From == FromEnvironment:
		return fmt.Sprintf("set the environment's bindings.%s to %q in the project file", aspects[kind], was)
	case c.Locked != "":
		return fmt.Sprintf("set deploy.instance.%s to %s in %s and restart Kild", kind, was, c.Locked)
	}
	cmd := fmt.Sprintf("kild config set deploy.instance.%s %s", kind, was)
	if c.Ref != nil && c.Ref.Scope != config.ScopeInstance {
		cmd += fmt.Sprintf(" --scope %s --id %s", c.Ref.Scope, c.Ref.ID)
	}
	return cmd
}

// lastUse is the deployment that had a volume last.
type lastUse struct {
	backend, driver string
	own             map[string]string // its bindings of its own then
	chosen          map[string]Chosen
	mounted         bool // false: none ever had it, so this is where the service itself ran last (a restore makes its volume there)
}

func useOf(d *domain.Deployment) (use lastUse, s Snapshot, ok bool) {
	s = ReadSnapshot(d)
	use = lastUse{backend: Anywhere(s.Bindings[KindContainer]), driver: Anywhere(s.Bindings[KindVolume]), chosen: s.Chosen}
	if s.Resource != nil {
		use.own = s.Resource.Bindings
	}
	return use, s, use.backend != ""
}

// eachLive goes through the deployments of an environment (of one resource, if
// given) that may have served, newest first, until f says stop.
func (e *Engine) eachLive(ctx context.Context, envID, resource string, f func(*domain.Deployment) (stop bool, err error)) error {
	for page := (store.Page{Limit: 50}); ; {
		list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resource, States: liveStates}, page)
		if err != nil {
			return err
		}
		for _, d := range list.Items {
			if stop, err := f(d); stop || err != nil {
				return err
			}
		}
		if page.After = list.Next; page.After == "" {
			return nil
		}
	}
}

// lastUses finds who had each volume last, of the deployments that went live.
// Any service of the environment counts, as a volume can change its service.
func (e *Engine) lastUses(ctx context.Context, envID, resID, skip string, vols []string) (map[string]lastUse, error) {
	out := map[string]lastUse{}
	since := time.Now() // no deployment is older than the volume it has
	for _, v := range vols {
		if at, ok := domain.IDTime(v); !ok {
			since = time.Time{}
		} else if at.Before(since) {
			since = at
		}
	}
	err := e.eachLive(ctx, envID, "", func(d *domain.Deployment) (bool, error) {
		if d.CreatedAt.Before(since) {
			return true, nil
		}
		use, s, ok := useOf(d)
		var news []string
		for _, m := range s.Volumes {
			if _, known := out[m.VolumeID]; !known && slices.Contains(vols, m.VolumeID) {
				news = append(news, m.VolumeID)
			}
		}
		if !ok || len(news) == 0 || d.ID == skip {
			return false, nil
		}
		live, err := e.wentLive(ctx, d)
		if err != nil || !live {
			return false, err
		}
		use.mounted = true
		for _, v := range news {
			out[v] = use
		}
		return len(out) == len(vols), nil
	})
	if err != nil || len(out) == len(vols) {
		return out, err
	}
	err = e.eachLive(ctx, envID, resID, func(d *domain.Deployment) (bool, error) {
		use, _, ok := useOf(d)
		if !ok || d.ID == skip {
			return false, nil
		}
		live, err := e.wentLive(ctx, d)
		if err != nil || !live {
			return false, err
		}
		for _, v := range vols {
			if _, known := out[v]; !known {
				out[v] = use
			}
		}
		return true, nil
	})
	return out, err
}

// LastUse is the backend and the volume driver that have the data of a
// resource's volumes: "" when nothing with them went live yet.
func (e *Engine) LastUse(ctx context.Context, envID, resID string, vols []domain.VolumeAttachment) (backend, driver string, err error) {
	if len(vols) == 0 {
		return "", "", nil
	}
	ids := make([]string, len(vols))
	for i, v := range vols {
		ids[i] = v.Volume
	}
	uses, err := e.lastUses(ctx, envID, resID, "", ids)
	u := uses[ids[0]]
	return u.backend, u.driver, err
}

// liveStates are the states of a deployment that serves, or may have.
var liveStates = []domain.DeploymentState{domain.DeployActive, domain.DeploySleeping, domain.DeployPaused, domain.DeployDraining, domain.DeployRemoved, domain.DeployCrashed}

// wentLive: d served once. One that crashed while it started, or was paused before it did, never had the data.
func (e *Engine) wentLive(ctx context.Context, d *domain.Deployment) (bool, error) {
	if d.State == domain.DeployActive || d.State == domain.DeploySleeping {
		return true, nil
	}
	ts, err := e.st.ListDeploymentTransitions(ctx, d.ID)
	return slices.ContainsFunc(ts, func(t *domain.DeploymentTransition) bool { return t.To == domain.DeployActive }), err
}

// emptyVolumes says why d must not start: it would find a volume empty whose data is somewhere else. "": it may.
func (e *Engine) emptyVolumes(ctx context.Context, d *domain.Deployment, snap *Snapshot) (string, error) {
	if len(snap.Volumes) == 0 || snap.Error != "" || snap.Bindings[KindContainer] == "" || isolate(snap) {
		return "", nil // it fails for another reason, or has none
	}
	vols := make([]string, len(snap.Volumes))
	for i, m := range snap.Volumes {
		vols[i] = m.VolumeID
	}
	uses, err := e.lastUses(ctx, d.EnvironmentID, d.ResourceID, d.ID, vols)
	if err != nil {
		return "", err
	}
	backend, driver := Anywhere(snap.Bindings[KindContainer]), Anywhere(snap.Bindings[KindVolume])
	own := map[string]string{}
	if snap.Resource != nil {
		own = snap.Resource.Bindings
	}
	rollback := snap.Trigger == TriggerRollback
	for _, m := range snap.Volumes {
		was, ok := uses[m.VolumeID]
		if !ok || was.backend == backend && was.driver == driver {
			continue
		}
		kinds, err := e.volumeKinds(ctx, snap, backend)
		if err != nil {
			return fmt.Sprintf("%s was not deployed, and what runs now goes on. It had its volume %s with %s and %s, and would have it with %s and %s now. But %s did not say how it keeps volumes (%s), so the volume could start empty. "+
				"Look at it in Settings → Components, then deploy again.", resName(snap), m.Name, was.backend, was.driver, backend, driver, backend, strings.TrimSuffix(connectMsg(err), ".")), nil
		}
		to := PlaceOf(backend, driver, kinds)
		var from VolumePlace
		wasKinds, unknown := e.volumeKinds(ctx, snap, was.backend)
		if unknown == nil {
			if from = PlaceOf(was.backend, was.driver, wasKinds); from.Same(to) {
				continue
			}
		}
		// The service's own choice, where the empty volumes are said first. With its
		// old driver the new backend may have the same data: then the driver is what
		// has to be chosen.
		changed := KindContainer
		if was.backend == backend || unknown == nil && PlaceOf(backend, was.driver, kinds) == from ||
			unknown != nil && was.driver != driver && to.How != namedVolumes {
			changed = KindVolume
		}
		if !rollback && own[aspects[changed]] != "" {
			continue
		}
		key := volumeKey(d.EnvironmentID, m.VolumeID)
		has, silent := false, unknown
		if unknown == nil && from.How == namedVolumes {
			// A backend's own volumes cannot be asked. It has those it ran with, and those a restore filled, which made them with the driver too.
			if has = was.mounted; !has {
				has, _, silent = e.holds(ctx, snap, was.driver, key)
			}
		} else if _, data, asked := e.holds(ctx, snap, was.driver, key); asked != nil {
			silent = asked
		} else if data { // it is with the driver, whatever the backend is or was
			has, silent = true, nil
			if from = (VolumePlace{was.driver, firstOf(from.How, "files")}); from.Same(to) {
				continue
			}
		}
		if !has && silent == nil {
			continue // no data there
		}
		if rollback {
			left := to.How == namedVolumes // nothing ever deletes those
			if !left {
				if _, left, err = e.holds(ctx, snap, driver, key); err != nil {
					left = false
				}
			}
			if left {
				e.logs(d.ResourceID, d.ID, "system", logmark.Step(fmt.Sprintf("This version kept volume %s in %s, and starts on what is left there. What was written since stays in %s", m.Name, to, whereWas(from, was))))
				continue
			}
		}
		return emptyMessage(snap, d.EnvironmentID, m, was, changed, backend, driver, from, to, silent), nil
	}
	return "", nil
}

// StartsEmpty says why a deployment of a resource as doc has it would be
// refused like that, for who has to stop it first. "": it would not be.
func (e *Engine) StartsEmpty(ctx context.Context, env *domain.Environment, doc *domain.Document, resID string) (why string, err error) {
	r := domain.HARunning(doc).Resources[resID]
	if r == nil || len(r.Volumes) == 0 {
		return "", nil
	}
	chain := e.chain(env.ProjectID, env.ID)
	snap := &Snapshot{Resource: r, ProjectID: env.ProjectID}
	for _, a := range r.Volumes {
		m := Mount{VolumeID: a.Volume, Name: a.Volume}
		if v := doc.Resources[a.Volume]; v != nil {
			m.Name = v.Name
		}
		snap.Volumes = append(snap.Volumes, m)
	}
	if snap.Bindings, err = e.bindings(ctx, chain, doc, r); err != nil {
		return "", err
	}
	if snap.Chosen, err = e.chosen(ctx, chain, doc, r); err != nil {
		return "", err
	}
	return e.emptyVolumes(ctx, &domain.Deployment{EnvironmentID: env.ID, ResourceID: resID}, snap)
}

func whereWas(from VolumePlace, was lastUse) string {
	if from.ID == "" {
		return was.backend + " or " + was.driver
	}
	return from.String()
}

// volumeKinds asks a backend how it mounts volumes.
func (e *Engine) volumeKinds(ctx context.Context, snap *Snapshot, backend string) (kinds []string, err error) {
	c, err := e.comps.Container(backend)
	if err != nil {
		return nil, err
	}
	err = retryUnavailable(ctx, e.retry(snap), func() error {
		res, err := c.GetCapabilities(ctx, connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
		if err == nil {
			kinds = res.Msg.GetCapabilities().GetVolumeKinds()
		}
		return err
	})
	return kinds, err
}

// holds asks a volume driver whether it made a volume, and whether that has data.
func (e *Engine) holds(ctx context.Context, snap *Snapshot, driver, key string) (made, data bool, err error) {
	v, err := e.comps.Volume(driver)
	if err != nil {
		return false, false, err
	}
	err = retryUnavailable(ctx, e.retry(snap), func() error {
		res, err := v.Usage(ctx, connect.NewRequest(&volumev1.UsageRequest{VolumeId: key}))
		if connect.CodeOf(err) == connect.CodeNotFound {
			return nil
		}
		if err == nil {
			// 1 file: only its own folder. 0: the driver does not count them, and a new disk image takes some space already, so any may be data.
			made, data = true, res.Msg.Files > 1 || res.Msg.Files == 0 && res.Msg.UsedBytes > 0
		}
		return err
	})
	return made, data, err
}

// emptyMessage says what changed, where the data is, and the ways on.
func emptyMessage(snap *Snapshot, envID string, m Mount, was lastUse, changed, backend, driver string, from, to VolumePlace, silent error) string {
	name := resName(snap)
	var b strings.Builder
	fmt.Fprintf(&b, "%s was not deployed, and what runs now goes on: its volume %s would start empty. ", name, m.Name)
	if silent != nil {
		fmt.Fprintf(&b, "It was with %s and %s before, and Kild could not ask whether its data is still there (%s). This deployment would keep it in %s", was.backend, was.driver, strings.TrimSuffix(connectMsg(silent), "."), to)
	} else {
		fmt.Fprintf(&b, "Its data is in %s, and this deployment would use %s", from, to)
	}
	if snap.Trigger == TriggerRollback {
		fmt.Fprintf(&b, ", where nothing is left of it: the version you roll back to ran there. To run the older code on today's data, deploy its commit or image as a new deployment. If you need older data, restore a backup (kild backup list %s).", cmdArg(name))
		return b.String()
	}
	var why, back []string
	for _, c := range []struct{ kind, was, now string }{{KindContainer, was.backend, backend}, {KindVolume, was.driver, driver}} {
		ch, a := snap.Chosen[c.kind], aspects[c.kind]
		if c.was == c.now {
			continue
		}
		if was.own[a] != "" && ch.From != FromResource { // it named its own before
			why = append(why, fmt.Sprintf("the service no longer names its own %s, and %s", kindNames[c.kind], ch.why(c.kind, c.now)))
			continue
		}
		why = append(why, ch.why(c.kind, c.now))
		if ch.From != FromResource {
			if then, ok := was.chosen[c.kind]; ok && then.level() > ch.level() {
				ch = then // what is gone was set there
			} else if !ok && ch.level() <= 1 && ch.Locked == "" { // it may have been set nearer: this works for either, and changes nobody else
				ch = Chosen{From: FromSetting, Ref: &config.Ref{Scope: config.ScopeEnvironment, ID: envID}}
			}
			back = append(back, ch.back(c.kind, c.was))
		}
	}
	fmt.Fprintf(&b, ", because %s. ", strings.Join(why, " and "))
	var ways []string
	if len(back) > 0 {
		ways = append(ways, "Go back: "+strings.Join(back, " and ")+", then deploy again.")
	}
	pin, move := fmt.Sprintf("choose %s under Container backend in its Settings, Deploy", was.backend), fmt.Sprintf("choose %s there", backend)
	if changed == KindVolume {
		move = fmt.Sprintf("choose %s under Volume driver in its Settings, Deploy", driver)
		if was.backend == backend && snap.Resource != nil && snap.Resource.Bindings[aspects[KindContainer]] != "" { // naming it again changes nothing, so its driver does not follow
			pin = fmt.Sprintf("choose %s under Volume driver in its Settings, Deploy", was.driver)
		}
	}
	stay := "Leave only this service where it is: " + pin + ", then deploy."
	if silent != nil {
		stay = fmt.Sprintf("Get %s and %s to answer again: look at them in Settings → Components, then deploy.", was.backend, was.driver)
	}
	ways = append(ways, stay,
		fmt.Sprintf("Move it: make a backup (kild backup now %s), %s, deploy, and restore the backup.", cmdArg(name), move))
	b.WriteString("Choose one:")
	for i, w := range ways {
		fmt.Fprintf(&b, " (%d) %s", i+1, w)
	}
	return b.String()
}

package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/dustin/go-humanize"

	"github.com/oxums/kild/core/activity"
	"github.com/oxums/kild/core/audit"
	"github.com/oxums/kild/core/authz"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/placement"
	"github.com/oxums/kild/core/store"
)

// Switch (D438): a service goes to the server on which its public port can open, and once it
// runs there the port opens there too. Until then people get to it the way they do now.
//
// That takes two revisions. The first says where the service runs; a service whose volumes have
// data gets a move instead, which takes them along. The second says where the port opens. They
// cannot be one: routers follow the newest settings at once, and nothing would be behind the
// port yet. What fails before the second puts the first back; after it there is nothing left to
// do. A record says which switch is on its way, so a Kild that was restarted goes on with it.

var setSwitchEvery = config.NewDuration("net.ports.via.switch_interval", time.Second, config.GroupOf("Networking"), config.UnitOf("ms"), config.Range(100, 60_000), config.IsAdvanced(),
	config.Desc("Look after a switch every", "While a service moves to the server its public port opens on (Switch), how often Kild looks whether it runs there, so that the port can follow."))

const (
	kindPortSwitch = "port.switch" // one record per service, its last one
	switchLive     = "port.switch.live"

	switchMoving = "moving"
	switchDone   = "done"
	switchFailed = "failed"
)

// PortSwitch is a service on its way to the server that its public port opens on.
type PortSwitch struct {
	ID            string     `json:"id"`
	EnvironmentID string     `json:"environmentId"`
	ResourceID    string     `json:"resourceId"`
	Kind          string     `json:"kind" enum:"tcp,udp"`
	Port          int        `json:"port" doc:"The public port."`
	To            string     `json:"to" doc:"The server's id, server for the one Kild itself runs on."`
	ToName        string     `json:"toName"`
	State         string     `json:"state" enum:"moving,done,failed" doc:"failed: the service and the port are where they were, unless message says otherwise."`
	Message       string     `json:"message" doc:"What happens now, or how it ended."`
	DeploymentID  string     `json:"deploymentId,omitempty" doc:"The deployment that starts it there. Cancel it to call the switch off."`
	MoveID        string     `json:"moveId,omitempty" doc:"The move of its volumes. Cancel it to call the switch off."`
	VolumeID      string     `json:"volumeId,omitempty" doc:"The volume to name when cancelling the move."`
	StartedAt     time.Time  `json:"startedAt"`
	FinishedAt    *time.Time `json:"finishedAt,omitempty"`
}

// switchRecord is a PortSwitch with what taking it back needs.
type switchRecord struct {
	PortSwitch
	By        string `json:"by"`
	Name      string `json:"name"`               // the service's
	Via       string `json:"via"`                // where the port opened
	Placement any    `json:"placement"`          // where it ran, as its settings had it
	Replicas  any    `json:"replicas,omitempty"` // as its settings had them
	Set       any    `json:"set,omitempty"`      // the placement it has meanwhile
	Count     any    `json:"count,omitempty"`    // the replicas it has meanwhile, when its regions counted them
	Volume    string `json:"volume,omitempty"`   // the name of the volume that moves
	There     bool   `json:"there,omitempty"`    // it ran there already: only the port is left to do
	Held      bool   `json:"held,omitempty"`     // its new version is paused and never ran
}

type portSwitches struct {
	mu   sync.Mutex
	live map[string]*PortSwitch // by resource, for what people see; the records count
}

// of is the switch a service is on its way with; nil: none.
func (x *portSwitches) of(resID string) *PortSwitch {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.live[resID]
}

func (x *portSwitches) set(p PortSwitch) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if p.State == switchMoving {
		x.live[p.ResourceID] = &p
	} else {
		delete(x.live, p.ResourceID)
	}
}

func readSwitch(rec *store.Record) (*switchRecord, error) {
	var sw switchRecord
	return &sw, json.Unmarshal(rec.Data, &sw)
}

func putSwitch(ctx context.Context, tx store.Tx, sw *switchRecord) error {
	scope := switchLive
	if sw.State != switchMoving {
		scope = "environment"
	}
	if err := tx.PutRecord(ctx, &store.Record{Kind: kindPortSwitch, ID: sw.ResourceID, Scope: scope, ScopeID: sw.EnvironmentID, Data: mustJSON(sw)}); err != nil {
		return err
	}
	return tx.Emit(store.NewEvent(ctx, domain.TopicEnv(sw.EnvironmentID), "port.switch.updated", sw.ResourceID, sw.PortSwitch))
}

// listed takes what the database has: a switch of a deleted environment is in memory only.
func (x *portSwitches) listed(live []*switchRecord, at time.Time) {
	for _, sw := range live {
		x.set(sw.PortSwitch)
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	for id, p := range x.live {
		if p.StartedAt.Before(at) && !slices.ContainsFunc(live, func(sw *switchRecord) bool { return sw.ResourceID == id }) {
			delete(x.live, id)
		}
	}
}

func (x *portSwitches) any() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return len(x.live) > 0
}

// followSwitches goes on with the switches on their way, those of an earlier run of Kild too, until ctx ends.
func (s *Server) followSwitches(ctx context.Context) {
	for first := true; ; {
		if first || s.switches.any() {
			at := time.Now()
			list, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: kindPortSwitch, Scope: switchLive}, store.Page{Limit: 1000})
			if err == nil {
				first = false
				var live []*switchRecord
				for _, rec := range list.Items {
					if sw, err := readSwitch(rec); err == nil {
						live = append(live, sw)
					}
				}
				s.switches.listed(live, at)
				for _, sw := range live {
					if err := s.stepSwitch(ctx, sw); err != nil && ctx.Err() == nil {
						s.log.Warn("a service on its way to the server its port opens on: looking again", "resource", sw.ResourceID, "err", err)
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(setSwitchEvery.Get(s.cfg, config.Instance)):
		}
	}
}

// pinnedTo reports whether a deployment runs on a machine because its settings name it: all
// of it there, or some of its replicas belong to that node.
func pinnedTo(d *domain.Deployment, node string) bool {
	if d == nil {
		return false
	}
	snap := deploy.ReadSnapshot(d)
	p := placement.PlacesOf(snap.Resource)
	if p.Chosen() {
		return p.Each || p.Nodes[node] > 0
	}
	return len(p.Among) == 1 && p.Among[0] == node
}

// chosenNodes reports whether replicas of a deployment belong to nodes, so it may run on others too.
func chosenNodes(d *domain.Deployment) bool {
	return placement.PlacesOf(deploy.ReadSnapshot(d).Resource).Chosen()
}

// deploymentsNow are a service's newest deployment and the one that serves, nil for none.
func deploymentsNow(ctx context.Context, ops store.Ops, envID, resID string) (latest, serving *domain.Deployment, err error) {
	of := store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID}
	list, err := ops.ListDeployments(ctx, of, store.Page{Limit: 1}) // first: what serves by the next query was at most on its way here
	if err != nil {
		return nil, nil, err
	}
	of.States = []domain.DeploymentState{domain.DeployActive, domain.DeploySleeping}
	now, err := ops.ListDeployments(ctx, of, store.Page{Limit: 1})
	if err != nil {
		return nil, nil, err
	}
	if len(list.Items) > 0 {
		latest = list.Items[0]
	}
	if len(now.Items) > 0 {
		serving = now.Items[0]
	}
	return latest, serving, nil
}

// stepSwitch looks how far a service is, and ends its switch when it got there or never will.
func (s *Server) stepSwitch(ctx context.Context, sw *switchRecord) error {
	if sw.There {
		return s.endSwitch(ctx, sw, "")
	}
	if sw.VolumeID != "" {
		m, err := s.deploy.MoveNow(ctx, sw.MoveID)
		switch {
		case errors.Is(err, store.ErrNotFound):
			return s.endSwitch(ctx, sw, "Nothing is known any more of the move of its volume")
		case err != nil:
			return err
		case m.Live():
			return nil
		case m.State != deploy.MoveDone:
			return s.endSwitch(ctx, sw, "The move of its volume was undone: "+firstNonEmpty(m.Error, m.Message))
		}
		return s.endSwitch(ctx, sw, "")
	}
	d, now, err := deploymentsNow(ctx, s.st, sw.EnvironmentID, sw.ResourceID)
	if err != nil {
		return err
	}
	if !s.fleet.Book.Loaded() { // Kild has just started
		return nil
	}
	var on []string // empty as well while it waits for that machine
	there := false
	if pinnedTo(now, sw.To) {
		on = s.deploy.RunsOn(ctx, sw.ResourceID, now)
		there = len(on) == 1 && on[0] == sw.To || slices.Contains(on, sw.To) && chosenNodes(now)
	}
	switch paused := pinnedTo(d, sw.To) && d.State == domain.DeployPaused; { // by somebody, as soon as it ran there
	case paused:
		sw.Held = deploy.NeverRan(d)
		return s.endSwitch(ctx, sw, "")
	case there:
		if waits, err := s.deploy.PortsWait(ctx, now.ID); err != nil || waits { // until somebody approves its release, or calls it off
			return err
		}
		return s.endSwitch(ctx, sw, "")
	case len(on) > 0: // its settings say so, and something keeps it elsewhere
		return s.endSwitch(ctx, sw, "It did not start on "+sw.ToName+", but on "+s.nodes.Name(on[0]))
	case sw.To != placement.Server && !s.nodes.Has(sw.To):
		if pinnedTo(d, sw.To) && !d.State.Terminal() && !pinnedTo(now, sw.To) { // it would wait for that machine for ever
			if _, err := s.deploy.Abort(ctx, d, "Kild"); errors.Is(err, store.ErrConflict) {
				return nil // it went a step further just now: the next look
			} else if err != nil {
				return err
			}
		}
		return s.endSwitch(ctx, sw, sw.ToName+" was removed from this Kild")
	case d == nil || !pinnedTo(d, sw.To):
		return s.endSwitch(ctx, sw, "Where it runs was changed meanwhile")
	case d.State == domain.DeployCancelled:
		return s.endSwitch(ctx, sw, "Its deployment was cancelled: "+firstNonEmpty(d.Message, "nobody said why"))
	case d.State.Terminal():
		if r, err := s.deploy.GetRollout(ctx, d.ID); err == nil && r.State == deploy.RolloutAborted { // it started, and nobody was sent to it
			return s.endSwitch(ctx, sw, "Its release was called off: "+firstNonEmpty(r.Reason, r.Message))
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return s.endSwitch(ctx, sw, "It did not start on "+sw.ToName+": "+firstNonEmpty(d.Message, string(d.State)))
	}
	return nil // it is on its way
}

// endSwitch ends a switch: why "" opens the port on the server the service runs on by now,
// and anything else puts back where it runs. Settings that somebody changed meanwhile stay.
func (s *Server) endSwitch(ctx context.Context, sw *switchRecord, why string) error {
	ctx = store.WithActor(ctx, sw.By)
	var rev *domain.Revision
	stays := ""
	if why == "" {
		if _, err := s.portServer(sw.To); err != nil {
			var pb *Problem
			if !errors.As(err, &pb) {
				return err
			}
			stays = pb.Detail
		}
	}
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		rev = nil
		rec, err := tx.GetRecord(ctx, kindPortSwitch, sw.ResourceID)
		if err != nil {
			return err
		}
		now, err := readSwitch(rec)
		if err != nil {
			return err
		}
		if now.ID != sw.ID || now.State != switchMoving {
			*sw = *now
			return nil
		}
		e, err := tx.GetEnvironment(ctx, sw.EnvironmentID)
		if errors.Is(err, store.ErrNotFound) { // it was deleted with everything in it
			sw.State = switchFailed
			return tx.DeleteRecord(ctx, kindPortSwitch, sw.ResourceID)
		} else if err != nil {
			return err
		}
		head, err := tx.GetRevision(ctx, e.ID, 0)
		if err != nil {
			return err
		}
		doc, port := head.Document.Clone(), fmt.Sprintf("%s port %d", strings.ToUpper(sw.Kind), sw.Port)
		r := doc.Resources[sw.ResourceID]
		var next *domain.Resource
		sw.State = switchFailed
		switch {
		case r == nil:
			sw.Message = sw.Name + " was deleted meanwhile."
		case why != "":
			sw.Message = sw.Name + " stays where it was, and " + port + " opens where it did. " + strings.TrimRight(why, ". ") + "."
			if cfg := specOf(r).Config; sw.Set != nil && reflect.DeepEqual(cfg["placement"], sw.Set) {
				next = withConfig(r, "placement", sw.Placement)
				if sw.Count != nil && reflect.DeepEqual(cfg["replicas"], sw.Count) {
					next = withConfig(next, "replicas", sw.Replicas)
				}
			}
		case stays != "":
			sw.Message = sw.Name + " runs on " + sw.ToName + " now, and " + port + " opens where it did. " + stays
		default:
			sw.State = switchDone
			runs := " runs on " + sw.ToName + " now"
			if sw.Held {
				runs = " is paused, and starts on " + sw.ToName + " when you resume it"
			}
			if via, open := viasOf(r)[portKey{sw.Kind, sw.Port}]; !open || via != sw.Via {
				sw.Message = sw.Name + runs + ". " + port + " was changed meanwhile, so it stays as it is."
				break
			}
			sw.Message = sw.Name + runs + ", and " + port + " opens there."
			next = opensOn(r, portKey{sw.Kind, sw.Port}, sw.To)
		}
		at := time.Now().UTC()
		sw.FinishedAt = &at
		if next != nil && !reflect.DeepEqual(jsonValue(next), jsonValue(r)) {
			doc.Resources[sw.ResourceID] = next
			if rev, err = s.appendSwitch(ctx, tx, sw, e, head, doc); err != nil {
				return err
			}
			if why != "" { // the version that failed, or did not get there, may have taken the place of the one before
				d, now, err := deploymentsNow(ctx, tx, e.ID, sw.ResourceID)
				if err != nil {
					return err
				}
				if pinnedTo(now, sw.To) || now == nil && d != nil && (d.State == domain.DeployFailed || d.State == domain.DeployCrashed) {
					if _, err := s.deployChanges(ctx, tx, e, head.Document, rev, "Back where it ran"); err != nil {
						return err
					}
				}
			}
		}
		return putSwitch(ctx, tx, sw)
	})
	if err != nil {
		return err
	}
	s.switches.set(sw.PortSwitch)
	if rev != nil {
		s.index.put(sw.EnvironmentID, rev.Document)
		s.deploy.ResyncRoutes()
	}
	return nil
}

// opensOn is r with one of its public ports open on a server (a copy).
func opensOn(r *domain.Resource, k portKey, to string) *domain.Resource {
	list, _ := specOf(r).Config["domains"].([]any)
	for _, raw := range list {
		if m, _ := raw.(map[string]any); isPort(m) && m["kind"] == k.proto && int(cfgNum(m, "publicPort")) == k.port {
			if m["via"] = to; to == placement.Server {
				delete(m, "via")
			}
		}
	}
	return withConfig(r, "domains", list)
}

// appendSwitch writes a step of a switch as a revision of its own.
func (s *Server) appendSwitch(ctx context.Context, tx store.Tx, sw *switchRecord, e *domain.Environment, head *domain.Revision, doc *domain.Document) (*domain.Revision, error) {
	short := sw.Message
	if r := []rune(short); len(r) > 200 {
		short = string(r[:199]) + "…"
	}
	rev, err := tx.AppendRevision(ctx, e.ID, head.Number, doc, short)
	if err != nil {
		return nil, err
	}
	if err := s.emitRevision(ctx, tx, nil, e, head.Document, rev); err != nil {
		return nil, err
	}
	drafts, err := tx.ListChangesets(ctx, e.ID, domain.ChangesetDraft)
	if err != nil {
		return nil, err
	}
	for _, cs := range drafts { // what they have staged themselves goes on from here, as in stageInstant: a port they send back is a change then
		var clash *domain.ConflictError
		if cs.AuthorID != sw.By {
			continue
		} else if _, err := tx.RebaseChangeset(ctx, cs.ID); err != nil && !errors.As(err, &clash) {
			return nil, err
		}
	}
	return rev, tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: activity.ChangesApplied, EnvironmentID: e.ID, ResourceID: sw.ResourceID, Revision: rev.Number, Text: short, Message: sw.Message}))
}

// startSwitch writes down that a service goes to another server, and starts it there.
func (s *Server) startSwitch(ctx context.Context, e *domain.Environment, sw *switchRecord, plan *deploy.MovePlan) error {
	if plan != nil { // the move first: without the record its volume is there all the same, and Switch has only the port left to do
		m, err := s.deploy.MoveVolume(ctx, deploy.MoveRequest{EnvironmentID: e.ID, VolumeID: plan.VolumeID, To: sw.To, By: sw.By})
		if err != nil {
			return err
		}
		sw.VolumeID, sw.MoveID, sw.Message = plan.VolumeID, m.ID, sw.Name+" moves to "+sw.ToName+" with its data"
		for _, v := range plan.Volumes {
			if v.ID == plan.VolumeID {
				sw.Volume = v.Name
			}
		}
		s.auditQuiet(ctx, audit.Entry{Action: "volume.move", ProjectID: e.ProjectID, TargetKind: "volume", TargetID: plan.VolumeID, TargetName: sw.Volume,
			Meta: map[string]string{"from": plan.FromName, "to": sw.ToName, "data": deploy.DataCopy, "environmentId": e.ID}})
		return s.noteSwitch(context.WithoutCancel(ctx), sw)
	}
	var rev *domain.Revision
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		if err := switchFree(ctx, tx, sw); err != nil { // asked again, now that nothing comes in between
			return err
		}
		head, err := tx.GetRevision(ctx, e.ID, 0)
		if err != nil {
			return err
		}
		doc := head.Document.Clone()
		r := doc.Resources[sw.ResourceID]
		if r == nil {
			return fmt.Errorf("resource %s: %w", sw.ResourceID, store.ErrNotFound)
		}
		cfg, was := specOf(r).Config, placement.PlacesOf(r)
		sw.Placement, sw.Replicas = cfg["placement"], cfg["replicas"]
		set := map[string]any{"nodes": []any{sw.To}}
		if was.Spread != "" {
			set["spread"] = was.Spread
		}
		if was.Chosen() { // those where the port opened go there, or one more: the others stay where they belong
			via := cmp.Or(sw.Via, placement.Server)
			was.Nodes[sw.To] += max(1, was.Nodes[via])
			delete(was.Nodes, via)
			set = placementWith(cfg["placement"], was)
			if needed, _ := set["needed"].(map[string]any); needed != nil { // the port needs it all the time
				delete(needed, via)
				if delete(needed, sw.To); len(needed) == 0 {
					delete(set, "needed")
				}
			}
		}
		next := withConfig(r, "placement", set)
		if len(was.Regions) > 0 || was.Chosen() {
			sw.Count = float64(was.Total())
			next = withConfig(next, "replicas", sw.Count)
		}
		sw.Set, doc.Resources[sw.ResourceID] = set, next
		sw.Message = fmt.Sprintf("%s starts on %s", sw.Name, sw.ToName)
		if rev, err = s.appendSwitch(ctx, tx, sw, e, head, doc); err != nil {
			return err
		}
		if reflect.DeepEqual(cfg["placement"], any(set)) { // it was set there already and waits for its machine: start it anew
			d, err := s.createDeployment(ctx, tx, e, rev.Number, rev.Document, sw.ResourceID, sw.Message)
			if err != nil {
				return err
			}
			sw.DeploymentID = d.ID
			return putSwitch(ctx, tx, sw)
		}
		started, err := s.deployChanges(ctx, tx, e, head.Document, rev, sw.Message)
		if err != nil {
			return err
		}
		for _, d := range started {
			if d.ResourceID == sw.ResourceID {
				sw.DeploymentID = d.ID
			}
		}
		return putSwitch(ctx, tx, sw)
	})
	if err != nil {
		return err
	}
	s.index.put(e.ID, rev.Document)
	s.switches.set(sw.PortSwitch)
	return nil
}

// noteSwitch writes a switch down whose settings do not change yet.
func (s *Server) noteSwitch(ctx context.Context, sw *switchRecord) error {
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		if err := switchFree(ctx, tx, sw); err != nil {
			return err
		}
		return putSwitch(ctx, tx, sw)
	})
	if err == nil {
		s.switches.set(sw.PortSwitch)
	}
	return err
}

// switchFree refuses a second switch of a service while one is on its way.
func switchFree(ctx context.Context, ops store.Ops, sw *switchRecord) error {
	rec, err := ops.GetRecord(ctx, kindPortSwitch, sw.ResourceID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	p, err := readSwitch(rec)
	if err != nil || p.State != switchMoving {
		return err
	}
	how := "cancel its deployment (kild service " + deploy.CmdArg(sw.Name) + " deployments abort)"
	if p.VolumeID != "" {
		how = "cancel the move of its volume (kild volumes move " + deploy.CmdArg(p.Volume) + " --cancel)"
	}
	return problem(http.StatusConflict, "switch_running", sw.Name+" is on its way already",
		fmt.Sprintf("%s is on its way to %s for %s port %d. Wait until it is there, or %s to call that off. Then try again.", sw.Name, p.ToName, strings.ToUpper(p.Kind), p.Port, how))
}

func (s *Server) registerPortSwitch() {
	type portSwitchIn struct {
		ID      string `path:"id"`
		Kind    string `path:"kind" enum:"tcp,udp"`
		Port    int    `path:"port" minimum:"1" maximum:"65535" doc:"The public port."`
		Confirm bool   `query:"confirm" doc:"Required, unless nothing changes: the service may start anew, which cuts off everybody who is connected, and the address people use changes."`
		Body    struct {
			To string `json:"to" minLength:"1" maxLength:"200" doc:"A server by name or id, server for the one Kild itself runs on. list-port-servers says on which the port can open, and why the service cannot run on some."`
		}
	}
	type portSwitchOut struct{ Body PortSwitch }
	huma.Register(s.api, huma.Operation{OperationID: "switch-port-server", Method: http.MethodPost, Path: "/v1/resources/{id}/ports/{kind}/{port}/switch", Tags: []string{"Networking"}, DefaultStatus: http.StatusAccepted,
		Summary: "Run a service on the server its public port opens on",
		Description: "Starts the service on that server, with a move of its volumes when they have data, and opens the port there once it runs. Until then people get to it where they do now, and when it fails or is cancelled everything stays as it was. " +
			"Needs the rights to change and to deploy the service. Live: port.switch.updated on the environment's topic. To leave the service where it is and only open the port on another server, set via at the port instead."},
		func(ctx context.Context, in *portSwitchIn) (*portSwitchOut, error) {
			sw, err := s.switchPort(ctx, in.ID, portKey{in.Kind, in.Port}, in.Body.To, in.Confirm)
			if err != nil {
				return nil, s.fail(err)
			}
			return &portSwitchOut{sw.PortSwitch}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "get-port-switch", Method: http.MethodGet, Path: "/v1/resources/{id}/ports/switch", Tags: []string{"Networking"},
		Summary: "The last switch of a service to another server", Description: "The one on its way, or how the last one ended (switch-port-server). 404 when there was none."},
		func(ctx context.Context, in *idPath) (*portSwitchOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, _, _, err := s.resource(ctx, p, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			rec, err := s.st.GetRecord(ctx, kindPortSwitch, in.ID)
			if errors.Is(err, store.ErrNotFound) {
				err = problem(http.StatusNotFound, "no_switch", "It was never switched", "This service did not go to another server for one of its public ports yet. Start one: kild ports switch <service> <port> <server>.")
			}
			if err != nil {
				return nil, s.fail(err)
			}
			sw, err := readSwitch(rec)
			if err != nil {
				return nil, s.fail(err)
			}
			return &portSwitchOut{sw.PortSwitch}, nil
		})
}

func (s *Server) switchPort(ctx context.Context, resID string, k portKey, ref string, confirm bool) (*switchRecord, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, err
	}
	if !authz.CanApply(p) { // as in apply-changeset
		return nil, fmt.Errorf("%w: this credential may only stage changes (token scope \"stage\"), and a switch changes the service at once. Switch it yourself in the dashboard, or use a token with the edit and deploy scopes", authz.ErrForbidden)
	}
	e, _, _, r, err := s.resource(ctx, p, authz.Edit, resID)
	if err == nil {
		_, _, err = s.Authz.Env(ctx, p, authz.Deploy, e.ID)
	}
	if err == nil {
		err = s.approvalGate(ctx, p, e)
	}
	if err != nil {
		return nil, err
	}
	port := fmt.Sprintf("%s port %d", strings.ToUpper(k.proto), k.port)
	via, open := viasOf(r)[k]
	if !open {
		return nil, problem(http.StatusNotFound, "no_port", "No such public port", fmt.Sprintf("%s has no public %s in the settings that apply now. List them: kild ports. Apply your changes first if you just added it.", r.Name, port))
	}
	to, err := s.portServer(ref)
	if err != nil {
		return nil, err
	}
	to = cmp.Or(to, placement.Server)
	sw := &switchRecord{PortSwitch: PortSwitch{ID: domain.NewID("psw"), EnvironmentID: e.ID, ResourceID: resID, Kind: k.proto, Port: k.port, To: to, ToName: s.nodes.Name(to), State: switchMoving, StartedAt: time.Now().UTC()},
		By: p.UserID(), Name: r.Name, Via: via}
	if err := switchFree(ctx, s.st, sw); err != nil {
		return nil, err
	}
	where, running, err := s.deploy.Elsewhere(ctx, e.ID, resID)
	if err != nil {
		return nil, err
	}
	places := placement.PlacesOf(r)
	there := running && slices.Contains(where.On, to) && (len(where.On) == 1 || places.Chosen()) && !r.InHA() // only the port is left to do; a group changes its members itself
	switch why := cmp.Or(where.No, where.Why[to]); {
	case there:
	case !running:
		return nil, problem(http.StatusConflict, "not_running", r.Name+" does not run", r.Name+" does not run now, so there is nothing to switch. Deploy it first, or set both in its settings: where it runs, and the server its port opens on.")
	case why == "" && places.Each:
		return nil, problem(http.StatusConflict, "cannot_run_there", r.Name+" does not run on "+sw.ToName+" now",
			fmt.Sprintf("%s has one replica on each node, and the one on %s is not there now. Its page says why, under Replicas. Once it runs, switch again.", r.Name, sw.ToName))
	case why != "":
		return nil, problem(http.StatusConflict, "cannot_run_there", r.Name+" cannot run on "+sw.ToName,
			fmt.Sprintf("%s cannot run on %s. %s. Pick another server, or leave it where it is and only open the port on %s (Proxy, or via at the port).", r.Name, sw.ToName, strings.TrimRight(why, ". "), sw.ToName))
	}
	admin := s.isAdmin(ctx, p)
	look, err := inTurn(ctx, s.probes, p.UserID(), func() []PortServer {
		return s.portServers(context.WithoutCancel(ctx), e, r, []string{to}, k, to, false, admin) // as if it ran there already
	})
	if err != nil {
		return nil, err
	} else if len(look) == 0 { // removed just now
		return nil, fmt.Errorf("server %s: %w", ref, store.ErrNotFound)
	}
	switch c := look[0]; {
	case c.State == portTaken:
		return nil, problem(http.StatusConflict, "port_taken", port+" is taken on "+sw.ToName, fmt.Sprintf("%s. %s. Then switch again, or pick another server.", strings.TrimRight(c.Reason, ". "), c.Fix))
	case !confirm && (!there || cmp.Or(via, placement.Server) != to):
		return nil, problem(http.StatusPreconditionRequired, "confirmation_required", "Confirmation required", s.switchAsks(r, sw, there, where.Plan, c)+" Repeat the request with ?confirm=true.")
	case there:
		sw.There = true
		if err := s.noteSwitch(ctx, sw); err != nil {
			return nil, err
		}
		return sw, s.endSwitch(ctx, sw, "")
	}
	return sw, s.startSwitch(ctx, e, sw, where.Plan)
}

// switchAsks is what a switch means for the people who use the service. there: it runs there already. c: the server it goes to.
func (s *Server) switchAsks(r *domain.Resource, sw *switchRecord, there bool, plan *deploy.MovePlan, c PortServer) string {
	out := fmt.Sprintf("%s starts on %s. People who are connected are cut off once.", r.Name, sw.ToName)
	if there {
		out = fmt.Sprintf("%s runs on %s already, so only its port goes there.", r.Name, sw.ToName)
	} else if plan != nil {
		out = fmt.Sprintf("%s moves to %s with its data (%s), and is stopped for about %d s at the end of the copy.", r.Name, sw.ToName, humanize.IBytes(plan.Bytes), plan.DownSeconds)
	}
	if c.Address == "" {
		out += " Afterwards its port opens there."
	} else {
		out += " Afterwards people connect to " + c.Address + "."
	}
	switch c.State {
	case portReached:
		return out
	case portNotReached:
		out += " But they do not get there yet. " + strings.TrimRight(c.Reason, ". ") + "."
	default:
		out += " Nobody could try whether they get there. " + strings.TrimRight(c.Reason, ". ") + "."
	}
	if c.Fix != "" {
		out += " " + strings.TrimRight(c.Fix, ". ")
		if c.Command != "" {
			out += ": " + c.Command
		}
		out += "."
	}
	return out
}

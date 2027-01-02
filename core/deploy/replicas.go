package deploy

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/gpu"
	"github.com/oxums/kild/core/logmark"
	"github.com/oxums/kild/core/placement"
	"github.com/oxums/kild/core/store"
	"github.com/oxums/kild/core/vars"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
)

// The replicas of a service (docs/39, D511): their numbers, which ones there
// are, what they are called, what they are told of themselves, and how each of
// them is. Where the settings want them is core/placement's PlacesOf. How those
// that belong to nodes are updated is in place_nodes.go.
//
// A replica's number is its index plus one. It stays with its place for good, so
// the indexes have gaps: whoever wants them asks replicaSet, and never counts.

func (s settings) places() placement.Places { return s.Placement.Places(s.Replicas) }

// replicas is how many there are, 1 with one on each node (replicaSet knows).
func (s settings) replicas() int { return max(1, s.places().Total()) }

// several reports a service with more than one replica, or that may have: one on each node.
func (s settings) several() bool { p := s.places(); return p.Each || p.Total() > 1 }

// rooted reports whether some replica of snap belongs to a node. A cluster places
// its own, and an old version kept for its workflow runs is one replica in any of its places.
func (e *Engine) rooted(snap *Snapshot) bool {
	return e.fleet != nil && !snap.Foreign && !snap.kept && snap.Resource != nil && placement.PlacesOf(snap.Resource).Chosen()
}

// ---- numbers ----

// recordReplicas keeps whose number is whose, by environment and service.
const recordReplicas = "service.replicas"

type replicaNumber struct {
	Number int    `json:"number"`
	Place  string `json:"place"`          // as in placement.Spec.Replicas
	Slot   int    `json:"slot"`           // the first, second... one there
	Name   string `json:"name,omitempty"` // the node's: a machine that joins again under it gets the number back
}

type replicaNumbers struct {
	Replicas []replicaNumber `json:"replicas"`
}

func readNumbers(r *store.Record) (n replicaNumbers) {
	if r != nil {
		_ = json.Unmarshal(r.Data, &n) // ours
	}
	return n
}

// everyNode are the nodes that have one with each, in the order they joined. more: those that are over the limit.
func (e *Engine) everyNode(chain config.Chain) (ids []string, more int) {
	for _, n := range e.fleet.List() {
		if !n.OnlyBuilds && (n.ID != placement.Server || placement.SetUseServer.Get(e.cfg, config.Instance)) {
			ids = append(ids, n.ID)
		}
	}
	slices.SortFunc(ids, placement.ServerFirst)
	most := min(len(ids), placement.SetMax.Get(e.cfg, chain))
	return ids[:most], len(ids) - most
}

// seats are the places a service's replicas have now.
func (e *Engine) seats(p placement.Places, chain config.Chain) (out []placement.Seat, more int) {
	if !p.Each || e.fleet == nil {
		return p.Seats(), 0
	}
	ids, more := e.everyNode(chain)
	for _, id := range ids {
		out = append(out, placement.Seat{Place: id})
	}
	return out, more
}

// ReplicasOf is how many replicas a service's settings ask for, with one on each node too. At least 1.
func (e *Engine) ReplicasOf(projectID, envID string, r *domain.Resource) int {
	seats, _ := e.seats(placement.PlacesOf(r), e.chain(projectID, envID))
	return max(1, len(seats))
}

// give gives every seat its number: the one it had, else the lowest that nobody
// has. A node's stays its own, also while the service has none there; one of any
// node or of a region is free again once there are fewer. names are the nodes there are.
func (n replicaNumbers) give(seats []placement.Seat, names map[string]string) (next replicaNumbers, want []placement.Want) {
	for _, r := range n.Replicas {
		if placement.HomeOf(r.Place) != "" || slices.Contains(seats, placement.Seat{Place: r.Place, Slot: r.Slot}) {
			next.Replicas = append(next.Replicas, r)
		}
	}
	for _, s := range seats {
		i := slices.IndexFunc(next.Replicas, func(r replicaNumber) bool { return r.Place == s.Place && r.Slot == s.Slot })
		if name := names[s.Place]; i < 0 && name != "" {
			i = slices.IndexFunc(next.Replicas, func(r replicaNumber) bool { return r.Name == name && r.Slot == s.Slot && names[r.Place] == "" })
		}
		if i < 0 {
			free := 1
			for slices.ContainsFunc(next.Replicas, func(r replicaNumber) bool { return r.Number == free }) {
				free++
			}
			i, next.Replicas = len(next.Replicas), append(next.Replicas, replicaNumber{Number: free, Slot: s.Slot})
		}
		r := &next.Replicas[i]
		r.Place, r.Name = s.Place, firstOf(names[s.Place], r.Name)
		want = append(want, placement.Want{Replica: r.Number - 1, Place: s.Place})
	}
	slices.SortFunc(next.Replicas, func(a, b replicaNumber) int { return cmp.Compare(a.Number, b.Number) })
	slices.SortFunc(want, func(a, b placement.Want) int { return cmp.Compare(a.Replica, b.Replica) })
	return next, want
}

// numbered gives every replica of d its number and its place. What only ever ran
// on any node is counted through and needs no record.
func (e *Engine) numbered(ctx context.Context, d *domain.Deployment, snap *Snapshot) (want []placement.Want, err error) {
	p := placement.PlacesOf(snap.Resource)
	if snap.kept { // one of them
		place := placement.AnyNode
		if s := p.Seats(); len(s) > 0 && placement.HomeOf(s[0].Place) == "" {
			place = s[0].Place
		}
		return []placement.Want{{Replica: 0, Place: place}}, nil
	}
	seats, more := e.seats(p, e.chain(snap.ProjectID, d.EnvironmentID))
	if more > 0 {
		e.logs(d.ResourceID, d.ID, "system", fmt.Sprintf("Warning: %d nodes get no replica, since a service has at most %d (placement.replicas.max)", more, len(seats)))
	}
	names := map[string]string{}
	for _, n := range e.fleet.List() {
		names[n.ID] = firstOf(n.Name, n.ID)
	}
	id := inEnv(d.EnvironmentID, d.ResourceID)
	err = e.st.Tx(ctx, func(tx store.Tx) error {
		r, err := tx.GetRecord(ctx, recordReplicas, id)
		if err != nil && !isNotFound(err) {
			return err
		}
		was := readNumbers(r)
		var next replicaNumbers
		next, want = was.give(seats, names)
		if slices.Equal(was.Replicas, next.Replicas) || len(was.Replicas) == 0 && !p.Chosen() && len(p.Regions) == 0 {
			return nil
		}
		raw, err := json.Marshal(next)
		if err != nil {
			return err
		}
		return tx.PutRecord(ctx, &store.Record{Kind: recordReplicas, ID: id, Scope: "environment", ScopeID: d.EnvironmentID, Data: raw})
	})
	return want, err
}

// ---- which ones there are ----

// placeRow is where a row's number belongs, "" when an older Kild wrote it.
func placeRow(r store.Placement) string { return placement.ReadDetail(r).Place }

// home is the node a row's number belongs to, "" for a replica that Kild picks a node for.
func home(r store.Placement) string { return placement.HomeOf(placeRow(r)) }

// rowsOf are the rows of d's replicas, numbers in order. None: it is not placed.
func (e *Engine) rowsOf(depID string) []store.Placement {
	if e.fleet == nil {
		return nil
	}
	return slices.DeleteFunc(e.fleet.Book.Of(depID), func(r store.Placement) bool { return r.Replica < 0 })
}

// runs reports a replica that has a node and is meant to run there.
func runs(r store.Placement) bool {
	return r.Node != "" && (r.State == placement.StatePlaced || r.State == placement.StateLive)
}

// replicaSet are the indexes of the replicas a deployment runs, in order. Of a
// service with chosen nodes only those that are meant to run now: none that waits
// for its node, has handed over to a newer version or is on standby.
func (e *Engine) replicaSet(depID string, cfg settings) []int {
	if e.fleet != nil && cfg.places().Chosen() {
		if !e.fleet.Book.Loaded() {
			return nil
		}
		if rows := e.rowsOf(depID); len(rows) > 0 {
			return indexes(slices.DeleteFunc(rows, func(r store.Placement) bool { return !runs(r) }))
		}
	}
	return e.firstN(depID, e.replicasOf(depID, cfg))
}

// firstN are the lowest n indexes of a deployment's replicas, counted from 0 where no rows say which.
func (e *Engine) firstN(depID string, n int) []int {
	set := indexes(e.rowsOf(depID))
	set = set[:min(len(set), max(0, n))]
	for i := 0; len(set) < n; i++ {
		if !slices.Contains(set, i) {
			set = append(set, i)
		}
	}
	slices.Sort(set)
	return set
}

// servingSet is replicaSet for who sends traffic there: of a version that goes
// from node to node, only the replicas that have taken over.
func (e *Engine) servingSet(d *domain.Deployment, cfg settings) []int {
	if d.State != domain.DeployDeploying {
		return e.replicaSet(d.ID, cfg)
	}
	return indexes(e.liveOf(d.ID))
}

// startSet is replicaSet of a deployment that starts: a kept one has one replica.
func (e *Engine) startSet(d *domain.Deployment, snap *Snapshot) []int {
	if snap.kept {
		return []int{0}
	}
	return e.replicaSet(d.ID, specOf(snap.Resource).Config)
}

// firstOf is the lowest index of a deployment's replicas: for a service with one, that one.
func (e *Engine) firstOf(depID string) int {
	if rows := e.rowsOf(depID); len(rows) > 0 {
		return rows[0].Replica
	}
	return 0
}

// wanted are the replicas of a deployment that is placed already, each with its
// place. One that an older Kild placed is counted through, as that did.
func (e *Engine) wanted(depID string, cfg settings) (out []placement.Want) {
	seats := cfg.places().Seats()
	for _, r := range e.rowsOf(depID) {
		if place := placeRow(r); place != "" {
			out = append(out, placement.Want{Replica: r.Replica, Place: place})
		} else if r.Replica < len(seats) {
			out = append(out, placement.Want{Replica: r.Replica, Place: seats[r.Replica].Place})
		}
	}
	if len(out) == 0 {
		for i, s := range seats {
			out = append(out, placement.Want{Replica: i, Place: s.Place})
		}
	}
	return out
}

func indexes(rows []store.Placement) []int {
	out := make([]int, len(rows))
	for i, r := range rows {
		out[i] = r.Replica
	}
	return out
}

func upTo(n int) []int {
	out := make([]int, max(0, n))
	for i := range out {
		out[i] = i
	}
	return out
}

// liveOf are the replicas of a version on its way that have taken over.
func (e *Engine) liveOf(depID string) []store.Placement {
	return slices.DeleteFunc(e.rowsOf(depID), func(r store.Placement) bool { return r.State != placement.StateLive })
}

// yieldedOf are the replicas of a version that were stopped for the one that replaces it.
func (e *Engine) yieldedOf(depID string) []store.Placement {
	return slices.DeleteFunc(e.rowsOf(depID), func(r store.Placement) bool { return r.State != placement.StateYielded })
}

// ---- places ----

// placeChosen is place for a service with chosen nodes: what belongs to one gets
// that or nothing, the others any that fits. held: not one of them can start now.
// Otherwise those that cannot wait by themselves, and come when a node can take
// them (catchUp, replaceLost).
func (e *Engine) placeChosen(ctx context.Context, d *domain.Deployment, snap *Snapshot) (held string, err error) {
	if !e.fleet.Book.Loaded() {
		return "", errNotLoaded
	}
	want, err := e.numbered(ctx, d, snap)
	if err != nil {
		return "", err
	}
	if len(want) == 0 {
		return "No node may run it: this Kild has none that runs services. Add one on the Nodes page, or let services run on the server (placement.use_server).", nil
	}
	defer e.lockCards(snap)()
	req, nodes, held, err := e.placement(ctx, d, snap, snap.Volumes)
	if held != "" || err != nil {
		return held, err
	}
	old, err := e.before(ctx, d)
	if err != nil {
		return "", err
	}
	req.Want, req.There = want, map[string]bool{}
	ran := map[string]bool{} // nodes where a replica of the version before it runs now
	if old != nil {
		for _, r := range e.fleet.Book.Of(old.ID) {
			if r.Node != "" {
				req.There[r.Node], ran[r.Node] = true, ran[r.Node] || runs(r)
			}
		}
	}
	if len(req.seen.gone) > 0 {
		if err := e.stillRun(ctx, d, snap, req.seen.gone); err != nil {
			return "", err
		}
	}
	rows := map[int]store.Placement{}
	mine := e.rowsOf(d.ID)
	health := e.fleet.Health(machinesOf(mine))
	for _, r := range mine {
		rows[r.Replica] = r
		if h := health[r.Node]; r.Node != "" && !h.Gone && !h.Removed && req.seen.gone[r.Workload] == "" {
			req.Kept[r.Replica], req.There[r.Node] = r.Node, true
		}
	}
	p := placement.PlacesOf(snap.Resource)
	some := false
	for _, c := range e.decide(d, snap, req.Request, nodes) {
		r := rows[c.Replica]
		needed := p.NeedsCall(c.Place)
		if req.Kept[c.Replica] != "" {
			if r.State == placement.StateStandby && !needed {
				if err := e.fleet.Book.Mark(ctx, r.Workload, placement.StatePlaced); err != nil {
					return "", err
				}
				r.State = placement.StatePlaced
			}
			some = some || runs(r)
			continue
		}
		switch {
		case needed && c.Node == "", p.Each && c.Never: // nobody waits for it
			c.State = placement.StateLeftOut
		case needed && !ran[c.Node]:
			c.State = placement.StateStandby
		}
		if err := e.assign(ctx, d, snap, snap.Volumes, workloadID(d.ID, c.Replica), c, r.Node); err != nil {
			return "", err
		}
		if c.Node != "" && c.State == "" {
			some = true
		} else if c.Node == "" {
			held = firstOf(held, c.Why.Reason)
		}
	}
	switch {
	case some:
		held = ""
	case held == "":
		held = "All of its replicas only start when they are needed. Let at least one run all the time (Settings, Replicas)."
	}
	return held, e.noteEmulated(ctx, d, snap, nodes, held)
}

// before is the one version that serves now and that d replaces. nil: nothing serves, or two do (a release).
func (e *Engine) before(ctx context.Context, d *domain.Deployment) (*domain.Deployment, error) {
	list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID, States: []domain.DeploymentState{domain.DeployActive}}, store.Page{Limit: 3})
	if err != nil {
		return nil, err
	}
	others := slices.DeleteFunc(list.Items, func(o *domain.Deployment) bool { return o.ID == d.ID })
	if len(others) != 1 {
		return nil, nil
	}
	return others[0], nil
}

// ---- names and values ----

// namesOf are a replica's names on the private network: those aliasesFor says,
// that of its node (berlin-1.api), and api-2, which a service that is really
// called so keeps: the "?" says that it counts only when nobody has the name without (net/*).
func (e *Engine) namesOf(d *domain.Deployment, snap *Snapshot, replica int, inRotation bool) []string {
	out := aliasesFor(snap, replica, inRotation)
	if len(out) == 0 || e.fleet == nil {
		return out
	}
	r, placed := e.fleet.Book.At(workloadID(d.ID, replica))
	if !placed {
		r.Node = placement.Server
	}
	if name := e.nodeTitle(r.Node); r.Node != "" && name != "all" && !allDigits(name) {
		out = append(out, name+"."+snap.Hostname)
	}
	if own := ownName(snap, replica); !e.taken(d, snap, own) {
		out = append(out, own+"?")
	}
	return out
}

func ownName(snap *Snapshot, replica int) string {
	return snap.Hostname + "-" + strconv.Itoa(replica+1)
}

func allDigits(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }

// taken reports whether another service of the environment is really called name, whether it runs or not.
func (e *Engine) taken(d *domain.Deployment, snap *Snapshot, name string) bool {
	e.pl.mu.Lock()
	defer e.pl.mu.Unlock()
	if e.pl.hosts == nil { // nobody looked yet
		return slices.Contains(snap.Named, name)
	}
	of, ok := e.pl.hosts[inEnv(d.EnvironmentID, name)]
	return ok && of != d.ResourceID
}

// noteHosts keeps what the services of every environment are called (routeTables).
func (e *Engine) noteHosts(hosts map[string]string) {
	e.pl.mu.Lock()
	defer e.pl.mu.Unlock()
	e.pl.hosts = hosts
}

// replicaEnv is an environment as one workload gets it: what differs from replica
// to replica filled in. Values per node (docs/39 part 8) go here too.
func (e *Engine) replicaEnv(d *domain.Deployment, snap *Snapshot, wid string, replica int, env map[string]string) map[string]string {
	return fillEnv(env, e.ofReplica(d, snap, wid, replica))
}

// replicaFiles is replicaEnv for files.
func (e *Engine) replicaFiles(d *domain.Deployment, snap *Snapshot, wid string, replica int, files []*containerv1.FileMount) []*containerv1.FileMount {
	of := e.ofReplica(d, snap, wid, replica)
	out := make([]*containerv1.FileMount, len(files))
	for i, f := range files {
		if out[i] = f; strings.Contains(string(f.Content), "\x01") {
			out[i] = &containerv1.FileMount{Path: f.Path, Content: []byte(vars.Fill(string(f.Content), of)), Mode: f.Mode}
		}
	}
	return out
}

// ofReplica answers for the marks in a snapshot's values (core/vars).
func (e *Engine) ofReplica(d *domain.Deployment, snap *Snapshot, wid string, replica int) func(kind string) string {
	return func(kind string) string {
		switch kind {
		case vars.MarkNode:
			if e.fleet == nil {
				return placement.Server
			}
			return e.nodeTitle(nodeName(e.fleet.Node(wid)))
		case vars.MarkDomain:
			if wid != workloadID(d.ID, replica) || snap.kept || snap.Hostname == "" {
				return "" // a run of its own, or an old version that has no names
			}
			own := ownName(snap, replica)
			if e.taken(d, snap, own) {
				own = strconv.Itoa(replica+1) + "." + snap.Hostname
			}
			return own + ".internal"
		}
		return ""
	}
}

// fillEnv fills the marks in an environment. A variable that is nothing without its mark is left out.
func fillEnv(env map[string]string, of func(kind string) string) map[string]string {
	out := make(map[string]string, len(env))
	for k, v := range env {
		if f := vars.Fill(v, of); f != "" || v == "" {
			out[k] = f
		}
	}
	return out
}

// ---- how they are ----

// ReplicaState is how one replica is.
type ReplicaState string

// States of a replica.
const (
	ReplicaReady       ReplicaState = "ready"
	ReplicaStarting    ReplicaState = "starting"
	ReplicaUnhealthy   ReplicaState = "unhealthy"
	ReplicaFailed      ReplicaState = "failed"      // it ended, and is tried again unless its restart policy says otherwise
	ReplicaUnreachable ReplicaState = "unreachable" // its node does not answer, so nobody knows
	ReplicaWaiting     ReplicaState = "waiting"     // no node, or not its node, can take it now
	ReplicaLeftOut     ReplicaState = "left_out"    // its node can never run it (one on each node). Nobody misses it
	ReplicaStandby     ReplicaState = "standby"     // ready to be started when it is needed, and stopped until then
	ReplicaSleeping    ReplicaState = "sleeping"
	ReplicaPaused      ReplicaState = "paused"
)

// Replica is one replica of a service.
type Replica struct {
	Number         int    // as people see it, from 1
	Index          int    // Number-1, as in workload ids and the API's replica
	Place          string // where its number belongs, as in placement.Spec.Replicas: "any", "region:eu" or a node
	Node, NodeName string // "server" or an id: where it runs or belongs, also while it waits. "": no node has it
	Region         string
	Fixed          bool   // it belongs to the node
	Deployment     string // the version it runs, not the same for all during an update
	Workload       string
	Address        string // on the private network. "": nobody can reach it now
	State          ReplicaState
	Reason         string
}

// Counts reports whether a replica is one of the m in "n of m".
func (r Replica) Counts() bool { return r.State != ReplicaLeftOut && r.State != ReplicaStandby }

// replicaSeen is how the supervisor saw a replica last.
type replicaSeen struct {
	state  ReplicaState
	reason string
}

func (e *Engine) noteReplica(wid string, state ReplicaState, reason string) {
	e.pl.mu.Lock()
	defer e.pl.mu.Unlock()
	if e.pl.seen == nil {
		e.pl.seen = map[string]replicaSeen{}
	}
	e.pl.seen[wid] = replicaSeen{state, reason}
}

// forgetSeen drops what was seen of deployments that do not run any more.
func (e *Engine) forgetSeen(active func(depID string) bool) {
	e.pl.mu.Lock()
	defer e.pl.mu.Unlock()
	gone := func(wid string) bool { return !active(wid[:max(0, strings.LastIndexByte(wid, '-'))]) }
	maps.DeleteFunc(e.pl.seen, func(wid string, _ replicaSeen) bool { return gone(wid) })
	maps.DeleteFunc(e.pl.tries, func(wid string, _ replicaTries) bool { return gone(wid) })
}

// ReplicasIn are the replicas of every service of an environment that runs, sleeps
// or is paused, by service, numbers in order. One query for the services and one
// for the numbers of those that sleep; the rest is in memory.
func (e *Engine) ReplicasIn(ctx context.Context, envID string) (map[string][]Replica, error) {
	var deps []*domain.Deployment
	for page := (store.Page{Limit: 500}); ; {
		list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID,
			States: []domain.DeploymentState{domain.DeployActive, domain.DeployDeploying, domain.DeploySleeping, domain.DeployPaused}}, page)
		if err != nil {
			return nil, err
		}
		if deps = append(deps, list.Items...); list.Next == "" {
			break
		}
		page.After = list.Next
	}
	slices.SortFunc(deps, func(a, b *domain.Deployment) int { return cmp.Compare(a.ID, b.ID) }) // a newer version's replicas come over the older's
	addrs := map[string]map[string]string{}                                                     // network instance → workload → address
	var numbers map[string]replicaNumbers
	names := map[string]string{} // of the nodes there are
	if e.fleet != nil {
		for _, n := range e.fleet.List() {
			names[n.ID] = firstOf(n.Name, n.ID)
		}
	}
	health := map[string]placement.Health{}
	by := map[string]map[int]Replica{}
	for _, d := range deps {
		snap := ReadSnapshot(d)
		if snap.Resource == nil || isolate(&snap) || isVM(&snap) || specOf(snap.Resource).Config.CronSchedule != "" || unrouted(d) {
			continue
		}
		have := by[d.ResourceID]
		if have == nil {
			have = map[int]Replica{}
		}
		asleep := d.State == domain.DeploySleeping || d.State == domain.DeployPaused
		if d.State == domain.DeployDeploying && len(have) > 0 && len(e.liveOf(d.ID)) == 0 {
			continue // nothing of it has taken over
		}
		by[d.ResourceID] = have
		if nid := snap.Bindings[KindNetwork]; nid != "" && addrs[nid] == nil && !asleep {
			got, err := e.attachments(ctx, nid)
			if err != nil {
				got = map[string]string{} // how they are is known all the same
			}
			addrs[nid] = got
		}
		rows := map[int]store.Placement{}
		for _, r := range e.rowsOf(d.ID) {
			rows[r.Replica] = r
		}
		cfg, several := specOf(snap.Resource).Config, e.fleet.Several() || e.rooted(&snap)
		want := e.wanted(d.ID, cfg)
		switch {
		case len(rows) > 0:
		case asleep && several: // it has its numbers and no places
			if numbers == nil {
				var err error
				if numbers, err = e.numbersIn(ctx, envID); err != nil {
					return nil, err
				}
			}
			seats, _ := e.seats(cfg.places(), e.chain(snap.ProjectID, envID))
			_, want = numbers[d.ResourceID].give(seats, names)
		default:
			want = want[:min(len(want), len(e.startSet(d, &snap)))] // a canary's share
		}
		if unseen := slices.DeleteFunc(machinesOf(slices.Collect(maps.Values(rows))), func(n string) bool { _, ok := health[n]; return ok }); len(unseen) > 0 {
			maps.Copy(health, e.fleet.Health(unseen))
		}
		for _, w := range want {
			i, r := w.Replica, rows[w.Replica]
			wid, fixed := workloadID(d.ID, i), placement.HomeOf(w.Place)
			c := Replica{Number: i + 1, Index: i, Place: w.Place, Node: firstOf(r.Node, fixed), Region: placement.ReadDetail(r).Region, Fixed: fixed != "", Deployment: d.ID, Workload: wid,
				Address: addrs[snap.Bindings[KindNetwork]][wid]}
			if !several {
				c.Node = placement.Server
			}
			if c.State, c.Reason = e.stateOf(d, r, wid, health[r.Node]); c.State == "" {
				continue // a newer version has its place
			}
			if old, ok := have[i]; ok && d.State == domain.DeployDeploying && r.State != placement.StateLive && old.State != ReplicaWaiting {
				continue // the old version still has this one
			}
			if e.fleet != nil && c.Node != "" {
				c.NodeName = e.nodeTitle(c.Node)
			}
			have[i] = c
		}
	}
	out := make(map[string][]Replica, len(by))
	for res, m := range by {
		for _, i := range slices.Sorted(maps.Keys(m)) {
			out[res] = append(out[res], m[i])
		}
	}
	return out, nil
}

// numbersIn are the numbers of an environment's services, by service.
func (e *Engine) numbersIn(ctx context.Context, envID string) (map[string]replicaNumbers, error) {
	out := map[string]replicaNumbers{}
	for page := (store.Page{Limit: 500}); ; {
		list, err := e.st.ListRecords(ctx, store.RecordFilter{Kind: recordReplicas, Scope: "environment", ScopeIDs: []string{envID}}, page)
		if err != nil {
			return nil, err
		}
		for _, r := range list.Items {
			out[strings.TrimPrefix(r.ID, envID+"/")] = readNumbers(r)
		}
		if list.Next == "" {
			return out, nil
		}
		page.After = list.Next
	}
}

// stateOf is how a replica is, by its row and what was seen of it last. "": a newer version runs in its place.
func (e *Engine) stateOf(d *domain.Deployment, r store.Placement, wid string, h placement.Health) (ReplicaState, string) {
	why := placement.ReadDetail(r).Reason
	switch {
	case d.State == domain.DeploySleeping:
		return ReplicaSleeping, ""
	case d.State == domain.DeployPaused:
		return ReplicaPaused, ""
	case r.State == placement.StateYielded:
		return "", ""
	case r.State == placement.StateLeftOut:
		return ReplicaLeftOut, why
	case r.State == placement.StateStandby:
		return ReplicaStandby, ""
	case r.State == placement.StateWaiting:
		return ReplicaWaiting, why
	}
	if h.Gone || h.Removed {
		return ReplicaUnreachable, firstOf(h.Name, "Its node") + " " + goneSince(h)
	}
	e.pl.mu.Lock()
	s, ok := e.pl.seen[wid]
	e.pl.mu.Unlock()
	switch {
	case ok && s.state != ReplicaReady:
		return s.state, s.reason
	case e.lb.isOut(wid), d.State == domain.DeployDeploying && r.State != placement.StateLive:
		return ReplicaStarting, ""
	}
	return ReplicaReady, ""
}

// ---- standby (D519) ----

// StartReplica starts the replica of a number that is on standby. It returns once it
// was told to start: like any other it gets its names and its traffic when
// it is ready. One that runs already is left as it is, so a second call changes
// nothing, and after a crash in between the supervisor starts it.
func (e *Engine) StartReplica(ctx context.Context, envID, resID string, number int) error {
	d, snap, r, unlock, err := e.holdReplica(ctx, envID, resID, number)
	if err != nil {
		return err
	}
	defer unlock()
	switch {
	case runs(r):
		return nil
	case r.State != placement.StateStandby:
		return fmt.Errorf("%w: replica %d cannot start now: %s", store.ErrConflict, number, firstOf(placement.ReadDetail(r).Reason, "it has no node"))
	}
	c, err := e.comps.Container(snap.Bindings[KindContainer])
	if err != nil {
		return err
	}
	unlockCards := e.lockCards(snap)
	defer unlockCards()
	card, no, err := gpu.Request{}, e.startsWithout(snap), error(nil)
	if no == "" && e.gpuOf(snap).Count > 0 {
		card, no, err = e.cardOn(ctx, d, snap, r.Node)
	}
	if err != nil {
		return err
	}
	if no != "" {
		return fmt.Errorf("%w: replica %d cannot start now: %s", store.ErrConflict, number, lowerFirst(no))
	}
	e.lb.hold(r.Workload) // before its row says that it runs
	why := placement.Why{Reason: "It is needed now.", Looked: []placement.Look{}}
	if err := e.assign(ctx, d, snap, nil, r.Workload, placement.Choice{Replica: r.Replica, Node: r.Node, Region: placement.ReadDetail(r).Region, Why: why, GPU: card}, ""); err != nil {
		return err
	}
	unlockCards()
	e.logs(d.ResourceID, d.ID, "system", logmark.Step(fmt.Sprintf("Replica %d starts on %s: it is needed now", number, e.nodeTitle(r.Node))))
	err = e.applyReplica(ctx, c, d, snap, r.Replica)
	if refused(err) {
		return nil // the supervisor says why, and tries again
	}
	return err
}

// RestReplica puts the replica of a number back on standby: nothing new reaches it,
// then it stops. Its row says so first, so after a crash in between the
// supervisor stops what is left of it. One that rests already is left alone.
func (e *Engine) RestReplica(ctx context.Context, envID, resID string, number int) error {
	d, snap, r, unlock, err := e.holdReplica(ctx, envID, resID, number)
	if err != nil {
		return err
	}
	defer unlock()
	switch {
	case r.State == placement.StateStandby:
		return nil
	case !runs(r):
		return fmt.Errorf("%w: replica %d does not run now: %s", store.ErrConflict, number, firstOf(placement.ReadDetail(r).Reason, "it has no node"))
	case len(e.replicaSet(d.ID, specOf(snap.Resource).Config)) < 2:
		return fmt.Errorf("%w: replica %d is the only one that runs, so it goes on. Start another one first", store.ErrConflict, number)
	}
	e.logs(d.ResourceID, d.ID, "system", logmark.Step(fmt.Sprintf("Replica %d on %s is not needed any more: it stops, and stays ready to start", number, e.nodeTitle(r.Node))))
	return e.takeOff(ctx, d, snap, []store.Placement{r}, placement.StateStandby)
}

// holdReplica finds a replica of the version that serves and holds on to it. An update
// decides about every replica itself: until it is through, nobody else does.
func (e *Engine) holdReplica(ctx context.Context, envID, resID string, number int) (*domain.Deployment, *Snapshot, store.Placement, func(), error) {
	var none store.Placement
	fail := func(err error) (*domain.Deployment, *Snapshot, store.Placement, func(), error) {
		return nil, nil, none, nil, err
	}
	d, err := e.serving(ctx, envID, resID, domain.DeployActive)
	if err != nil {
		return fail(err)
	}
	up, err := e.updateOf(ctx, envID, resID)
	if err != nil {
		return fail(err)
	}
	if up != nil || len(e.yieldedOf(d.ID)) > 0 {
		return fail(fmt.Errorf("%w: an update goes from node to node. Try again once it is through", store.ErrConflict))
	}
	unlock, err := e.lockRunning(ctx, d.ID)
	if err != nil {
		return fail(err)
	}
	if unlock == nil {
		return fail(fmt.Errorf("%w: the service does not run any more", store.ErrConflict))
	}
	r, ok := e.placeOf(workloadID(d.ID, number-1))
	if !ok || home(r) == "" {
		unlock()
		return fail(fmt.Errorf("%w: the service has no replica %d that belongs to a node", store.ErrNotFound, number))
	}
	snap := ReadSnapshot(d)
	return d, &snap, r, unlock, nil
}

// fetchStandby has the nodes of replicas on standby get the image, so that they
// start quickly when they are needed. Best effort: a start gets what is missing.
// shortcut: on the server's own machine nothing is fetched ahead, since the
// container contract has no call for it. Add one when people put one there on standby.
func (e *Engine) fetchStandby(d *domain.Deployment, snap *Snapshot) {
	ref := firstOf(d.ImageDigest, snap.Image)
	for _, r := range e.rowsOf(d.ID) {
		node := nodeID(r.Node)
		if r.State != placement.StateStandby || node == "" || ref == "" {
			continue
		}
		e.wg.Go(func() {
			ctx := e.ctx
			if ctx == nil {
				return
			}
			ctx, cancel := context.WithTimeout(ctx, e.prepareTimeout(snap))
			defer cancel()
			var login *containerv1.ImageAuth
			if e.logins != nil {
				login = e.logins.ForImage(ctx, snap.ProjectID, d.EnvironmentID, ref)
			}
			err := e.fleet.Pull(ctx, node, ref, archOf(snap), login)
			if err != nil && ctx.Err() == nil && !errors.Is(err, context.Canceled) {
				e.logs(d.ResourceID, d.ID, "system", fmt.Sprintf("Warning: %s could not get the image ahead of time, so replica %d starts more slowly when it is needed: %s", e.nodeTitle(r.Node), r.Replica+1, connectMsg(err)))
			}
		})
	}
}

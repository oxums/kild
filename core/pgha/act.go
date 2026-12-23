package pgha

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
)

// Request is what a person asks for.
type Request struct {
	EnvironmentID, ResourceID, By string
	Confirm                       string // the database's name
	Replicas                      int    // convert: 0 is pgha.replicas, or as many as there are
	Synchronous                   *bool  // convert: nil is pgha.synchronous, or as it is
	To                            string // switchover, promote: a member's id or name; "": the best one
	Off                           bool   // promote: "I switched the old primary's machine off"
	// OnTx runs in the transaction that starts it (the audit entry).
	OnTx func(tx store.Tx) error
}

// Plan is what a conversion would do, before anything is changed.
type Plan struct {
	Level     string        `json:"level" enum:"automatic,manual,process" doc:"automatic: it fails over by itself. manual: a person presses Promote. process: it survives a crashed process, not a dead machine."`
	Members   []PlannedPart `json:"members" nullable:"false" doc:"Which machine gets a copy; the first has the data already."`
	Voters    []PlannedPart `json:"voters" nullable:"false"`
	Findings  []Finding     `json:"findings" nullable:"false" doc:"What the check found. One that blocks has to be dealt with first."`
	Image     string        `json:"image"`
	SizeBytes int64         `json:"sizeBytes" doc:"The data each replica copies. 0: unknown."`
	Restarts  bool          `json:"restarts" doc:"The database restarts once. Writes stop for about ten seconds then."`
}

// PlannedPart is a machine in a plan.
type PlannedPart struct {
	Node     string `json:"node"`
	NodeName string `json:"nodeName"`
	Region   string `json:"region,omitempty"`
}

func planned(all []placement.Node, ids []string) []PlannedPart {
	out := make([]PlannedPart, len(ids))
	for i, id := range ids {
		out[i] = PlannedPart{Node: id, NodeName: nodeLabel(all, id)}
		if at := slices.IndexFunc(all, func(n placement.Node) bool { return n.ID == id }); at >= 0 {
			out[i].Region = all[at].Region
		}
	}
	return out
}

func conflict(code, what, why, fix string) error {
	return refuse(code, what, why, fix, store.ErrConflict)
}

func (m *Manager) resource(ctx context.Context, st store.Ops, envID, resID string) (*domain.Revision, *domain.Resource, error) {
	head, err := st.GetRevision(ctx, envID, 0)
	if err != nil {
		return nil, nil, err
	}
	r := head.Document.Resources[resID]
	if r == nil {
		return nil, nil, fmt.Errorf("resource %s: %w", resID, store.ErrNotFound)
	}
	if r.InHA() && !r.InHA(domain.HADatabase) {
		db := cmp.Or(domain.EffectiveHostnames(head.Document)[r.HA.Of], r.HA.Of)
		return nil, nil, conflict("part_of_group", r.Name+" is a part of a group", "Its group belongs to the database "+db+", and is changed as a whole.", "Use the database: kild db ha "+db+".")
	}
	return head, r, nil
}

// plan is how the next shape is made.
type plan struct {
	base     *Shape // what it takes over; nil: a new group
	have     []Part // members that go on, the seed first
	replicas int
	asItIs   bool
	sync     bool
	image    string
}

// shape makes the next shape of a group. It writes nothing.
func (m *Manager) shape(ctx context.Context, tx store.Ops, doc *domain.Document, g *Group, p plan) (*Shape, error) {
	gen := max(g.Gen, g.Top)
	if g.Next != nil {
		gen = max(gen, g.Next.Gen)
	}
	s := &Shape{Gen: gen + 1, Sync: p.sync, Image: p.image}
	if p.base != nil {
		b := p.base
		s.Image, s.Major, s.User, s.DataDir, s.Params, s.Slots = cmp.Or(p.image, b.Image), b.Major, b.User, b.DataDir, b.Params, b.Slots
		if p.asItIs {
			s.Sync = b.Sync
		}
	}
	db := doc.Resources[g.ResourceID]
	c := m.chainOf(ctx, g)
	t := tuning(m.Config, c)
	s.Fixed = t.fixed()
	n := need{Voter: int64(t.VoterMemory), Reserve: int64(placement.SetReserve.Get(m.Config, c))}
	n.Wants = memoryLimit(db)
	n.Memory = min(n.Wants, 256<<20) // what an idle Postgres needs; the limit only decides who is asked last
	all := m.Host.Nodes()
	nodes := make([]string, len(p.have))
	for i, x := range p.have {
		nodes[i] = x.Node
	}
	if at := slices.IndexFunc(all, func(x placement.Node) bool { return x.ID == nodes[0] }); at >= 0 {
		n.Arch = all[at].Arch // the files of one architecture are not another's
	}
	l, err := arrange(all, nodes, p.replicas, p.asItIs, n)
	if err != nil {
		return nil, err
	}
	parts(doc, g, s, l, p.have)
	for i, site := range sites(all, l.Members) {
		s.Members[i].Site = site
	}
	s.Seed = s.Members[0].ID
	ca, key, err := newAuthority(g.Name, time.Now())
	if err != nil {
		return nil, err
	}
	s.Secret, err = m.seal(ctx, tx, g, &keys{Password: rand.Text(), CA: ca, CAKey: key})
	return s, err
}

func (m *Manager) enabled(ctx context.Context, projectID, envID string) error {
	if SetEnabled.Get(m.Config, m.chain(ctx, projectID, envID)) {
		return nil
	}
	return refuse("ha_off", "High availability is turned off", "The setting pgha.enabled is off on this server.", "Turn it on: kild config set pgha.enabled true.", nil)
}

// draft is a group that does not exist yet, as a conversion would make it.
func (m *Manager) draft(ctx context.Context, q Request, f *Facts) (*Group, plan, error) {
	env, err := m.Store.GetEnvironment(ctx, q.EnvironmentID)
	if err != nil {
		return nil, plan{}, err
	}
	head, err := m.Store.GetRevision(ctx, q.EnvironmentID, 0)
	if err != nil {
		return nil, plan{}, err
	}
	if n := len(head.Document.Resources[q.ResourceID].Volumes); n > 1 {
		return nil, plan{}, refuse("several_volumes", fmt.Sprintf("%s has %d volumes", f.Name, n), "Members copy the data directory from the primary, and nothing else: what is on another volume would exist once.", "Move that into the data volume or into another service, take the other volumes off, deploy, then try again.", nil)
	}
	g := &Group{ProjectID: env.ProjectID, EnvironmentID: q.EnvironmentID, ResourceID: q.ResourceID, Host: domain.EffectiveHostnames(head.Document)[q.ResourceID], Proxy: newID(), Reader: newID()}
	g.Name = shortName(g.Host)
	c := m.chain(ctx, env.ProjectID, q.EnvironmentID)
	p := plan{replicas: q.Replicas, sync: setSync.Get(m.Config, c), image: imageFor(setImage.Get(m.Config, c), f.major())}
	if p.replicas <= 0 {
		p.replicas = setReplicas.Get(m.Config, c)
		if n := len(usable(m.Host.Nodes(), []string{f.Node})); n > 1 { // the suggestion, not a wish: never more than there is room for
			p.replicas = min(p.replicas, n-1)
		}
	}
	if q.Synchronous != nil {
		p.sync = *q.Synchronous
	}
	p.have = []Part{{ID: q.ResourceID, Name: g.Name + "-1", Volume: f.VolumeID, Node: f.Node}}
	return g, p, nil
}

// Plan looks and changes nothing. It also starts the group's image once, next
// to the database, if that is there or arrives in time (pgha.plan_timeout).
func (m *Manager) Plan(ctx context.Context, q Request) (*Plan, error) {
	head, _, err := m.resource(ctx, m.Store, q.EnvironmentID, q.ResourceID)
	if err != nil {
		return nil, err
	}
	all := m.Host.Nodes()
	if g, err := m.get(ctx, m.Store, q.ResourceID); err != nil {
		return nil, err
	} else if g != nil && g.Ready {
		s, _, err := m.arranged(ctx, m.Store, head.Document, g, q)
		if err != nil {
			return nil, err
		}
		return &Plan{Level: s.Level, Members: planned(all, nodesOf(s.Members)), Voters: planned(all, nodesOf(s.Voters)), Findings: []Finding{}, Image: s.Image, Restarts: rebuilds(&g.Shape, s)}, nil
	}
	f, err := m.World.Facts(ctx, q.EnvironmentID, q.ResourceID)
	if err != nil {
		return nil, err
	}
	g, p, err := m.draft(ctx, q, f)
	if err != nil {
		return nil, err
	}
	out := &Plan{Image: p.image, SizeBytes: f.Used, Restarts: true}
	s, err := m.shape(ctx, m.Store, head.Document, g, p)
	var no refusal
	switch {
	case errors.As(err, &no):
		out.Level = levelOf(len(usable(all, []string{f.Node})))
		out.Members, out.Voters = planned(all, []string{f.Node}), []PlannedPart{}
		out.Findings = append(out.Findings, Finding{no.Code, no.What, no.Why, no.Fix, true})
	case err != nil:
		return nil, err
	default:
		out.Level, out.Members, out.Voters = s.Level, planned(all, nodesOf(s.Members)), planned(all, nodesOf(s.Voters))
	}
	ictx, cancel := context.WithTimeout(ctx, setLook.Get(m.Config, m.chain(ctx, g.ProjectID, q.EnvironmentID)))
	defer cancel()
	img, err := m.World.Image(ictx, q.EnvironmentID, q.ResourceID, p.image, f)
	switch {
	case errors.As(err, &no):
		out.Findings = append(out.Findings, Finding{no.Code, no.What, no.Why, no.Fix, true})
	case err != nil: // it is still on its way: the conversion looks into it before it stops anything
		out.Findings = append(out.Findings, Finding{Code: "image_unchecked", What: "The group's image is not here yet", Why: "It is still being downloaded: " + p.image + ".", Fix: "Look again in a minute. The conversion checks it before it stops anything."})
	}
	out.Findings = append(out.Findings, judge(f, img, p.image, p.replicas)...)
	if want := int64(setRetained.Get(m.Config, m.chain(ctx, g.ProjectID, q.EnvironmentID))); f.Free > 0 && want > f.Free/2 {
		out.Findings = append(out.Findings, Finding{Code: "retained_large", What: "The log kept for a replica could fill the disk", Why: fmt.Sprintf("pgha.max_retained is %s, and %s is free next to the data. While a replica is away the primary keeps up to that much, and Postgres stops when its disk is full.", backup.HumanBytes(want), backup.HumanBytes(f.Free)),
			Fix: "Set it to less than half of what is free, or have Kild choose: kild config set pgha.max_retained 0."})
	}
	return out, nil
}

func nodesOf(ps []Part) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.Node
	}
	return out
}

// Convert makes a database a group. On a group it arranges it again for the
// machines there are now, with the image of the settings.
func (m *Manager) Convert(ctx context.Context, q Request) error {
	head, r, err := m.resource(ctx, m.Store, q.EnvironmentID, q.ResourceID)
	if err != nil {
		return err
	}
	old, err := m.get(ctx, m.Store, q.ResourceID)
	if err != nil {
		return err
	}
	if old != nil && old.Ready {
		return m.rearrange(ctx, q, head, r, old)
	}
	env, err := m.Store.GetEnvironment(ctx, q.EnvironmentID)
	if err != nil {
		return err
	}
	if err := m.enabled(ctx, env.ProjectID, env.ID); err != nil {
		return err
	}
	f, err := m.World.Facts(ctx, q.EnvironmentID, q.ResourceID)
	if err != nil {
		return err
	}
	g, p, err := m.draft(ctx, q, f)
	if err != nil {
		return err
	}
	if err := firstBlock(judge(f, nil, p.image, p.replicas)); err != nil {
		return err
	}
	if g.Next, err = m.shape(ctx, m.Store, head.Document, g, p); err != nil {
		return err
	}
	if err := confirmed(q, r.Name, r.Name+" is backed up, then restarts once as the primary of a group. Writes stop for about ten seconds."); err != nil {
		return err
	}
	g.Op = newOp(OpConvert, q.By)
	g.Op.From, g.Op.To = q.ResourceID, q.ResourceID
	return m.begun(ctx, q, func(tx store.Tx, cur *Group) (*Group, error) {
		if cur != nil && cur.Op != nil {
			return nil, busy(cur)
		}
		if cur != nil {
			g.Gen, g.Trash = cur.Gen, cur.Trash
			g.Next.Gen = max(g.Next.Gen, cur.Gen+1)
		}
		if err := m.free(ctx, tx, q.EnvironmentID, q.ResourceID); err != nil {
			return nil, err
		}
		return g, nil
	})
}

// begun writes a group with a new operation and has it driven.
func (m *Manager) begun(ctx context.Context, q Request, make func(tx store.Tx, cur *Group) (*Group, error)) error {
	err := m.Store.Tx(ctx, func(tx store.Tx) error {
		cur, err := m.get(ctx, tx, q.ResourceID)
		if err != nil {
			return err
		}
		g, err := make(tx, cur)
		if err != nil {
			return err
		}
		if q.OnTx != nil {
			if err := q.OnTx(tx); err != nil {
				return err
			}
		}
		return put(ctx, tx, g)
	})
	if err == nil {
		m.poke()
	}
	return err
}

func confirmed(q Request, name, what string) error {
	if strings.TrimSpace(q.Confirm) == name {
		return nil
	}
	return refuse("confirm_mismatch", "Type the database's name to confirm", what, fmt.Sprintf("Send confirm: %q (CLI: --yes after reading the prompt).", name), nil)
}

func busy(g *Group) error {
	return conflict("ha_busy", g.Name+" is being changed already", "It is at \""+g.Op.Step+"\" of \""+g.Op.Kind+"\", since "+g.Op.StartedAt.Format("15:04 MST")+".", "Wait until that is over (kild db ha "+g.Host+"), then try again.")
}

// free fails while something else works with the database.
func (m *Manager) free(ctx context.Context, tx store.Tx, envID, resID string) error {
	bs, err := tx.ListBackups(ctx, store.BackupFilter{EnvironmentID: envID, ResourceID: resID, States: []store.BackupState{store.BackupQueued, store.BackupRunning}}, store.Page{Limit: 1})
	if err != nil {
		return err
	}
	if len(bs.Items) > 0 {
		return conflict("backup_running", "A backup of this database runs", "The database restarts now, which would break it off.", "Wait for backup "+bs.Items[0].ID+" (kild backup list), then try again.")
	}
	rs, err := tx.ListRestores(ctx, store.RestoreFilter{EnvironmentID: envID, States: []string{store.RestorePreparing, store.RestoreRestoring, store.RestoreVerifying, store.RestoreReady}}, store.Page{Limit: 500})
	if err != nil {
		return err
	}
	for _, r := range rs.Items {
		if r.TargetResourceID == resID {
			return conflict("restore_open", "A restore or an upgrade of this database is open", r.ID+" is "+r.State+", and works with the database as it is now.", "Finish or abort it first (kild backup restores), then try again.")
		}
	}
	ds, err := tx.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID, Unfinished: true}, store.Page{Limit: 100})
	if err != nil {
		return err
	}
	for _, d := range ds.Items {
		if d.State != domain.DeployActive && d.State != domain.DeployDraining {
			return conflict("deploying", "The database is being deployed", "Deployment "+d.ID+" is "+string(d.State)+".", "Let it finish, then try again.")
		}
	}
	return nil
}

// arranged is the shape a group would have now. seed is the primary.
func (m *Manager) arranged(ctx context.Context, tx store.Ops, doc *domain.Document, g *Group, q Request) (*Shape, string, error) {
	primary := g.Primary
	if s := m.look(ctx, g); s != nil {
		primary = s.primary
	}
	if g.member(primary) == nil {
		return nil, "", conflict("no_primary", "The group has no primary now", "A new arrangement starts from the primary's data, and nobody is one at the moment.", "Wait until the group has chosen one, or promote a member: kild db ha "+g.Host+" --promote.")
	}
	all := m.Host.Nodes()
	have := []Part{*g.member(primary)}
	for _, p := range g.Members {
		if p.ID != primary && slices.ContainsFunc(all, func(n placement.Node) bool { return n.ID == p.Node && (n.Out == "" || n.Gone) }) { // one on a machine that was removed or takes nothing new gets another
			have = append(have, p)
		}
	}
	n := q.Replicas
	if n <= 0 {
		n = len(g.Members) - 1
	}
	c := m.chainOf(ctx, g)
	p := plan{base: &g.Shape, have: have, replicas: n, sync: g.Sync, image: imageFor(setImage.Get(m.Config, c), g.Major)}
	if q.Synchronous != nil {
		p.sync = *q.Synchronous
	}
	s, err := m.shape(ctx, tx, doc, g, p)
	return s, primary, err
}

// rebuilds says that going from one shape to another needs new voters and a restart.
func rebuilds(a, b *Shape) bool {
	ids := func(ps []Part) (out []string) {
		for _, p := range ps {
			out = append(out, p.Node)
		}
		slices.Sort(out)
		return out
	}
	return a.Level != b.Level || a.Image != b.Image || a.Fixed != b.Fixed || !slices.Equal(ids(a.Members), ids(b.Members)) || !slices.Equal(ids(a.Voters), ids(b.Voters))
}

func (m *Manager) rearrange(ctx context.Context, q Request, head *domain.Revision, r *domain.Resource, g *Group) error {
	if g.Op != nil {
		return busy(g)
	}
	s, primary, err := m.arranged(ctx, m.Store, head.Document, g, q)
	if err != nil {
		return err
	}
	if !rebuilds(&g.Shape, s) {
		if s.Sync == g.Sync {
			return conflict("nothing_to_change", g.Name+" is arranged like that already", "Its members, voters, images and settings are what they would be.", "Add a machine (kild nodes add), or change the number of replicas or a setting (kild config list pgha) first.")
		}
		what := "Every write waits until a replica has it too. A failover loses nothing that was acknowledged."
		if !s.Sync {
			what = "Writes no longer wait for a replica. A failover can lose what the replica did not have yet."
		}
		if err := confirmed(q, r.Name, what); err != nil {
			return err
		}
		return m.begun(ctx, q, func(_ store.Tx, cur *Group) (*Group, error) { // the watch loop tells the members
			if cur == nil || cur.Op != nil || cur.Gen != g.Gen {
				return nil, fmt.Errorf("%w: the group changed meanwhile; look again", store.ErrConflict)
			}
			cur.Sync = s.Sync
			return cur, nil
		})
	}
	if err := confirmed(q, r.Name, "Every member of "+r.Name+" restarts once with new voters. Writes stop for about ten seconds."); err != nil {
		return err
	}
	return m.seat(ctx, q, g, OpArrange, primary, s)
}

// seat starts an operation that ends in shape s.
func (m *Manager) seat(ctx context.Context, q Request, g *Group, kind, from string, s *Shape) error {
	return m.begun(ctx, q, func(tx store.Tx, cur *Group) (*Group, error) {
		if cur == nil || !cur.Ready {
			return nil, errGone
		}
		if cur.Op != nil {
			return nil, busy(cur)
		}
		if cur.Gen != g.Gen {
			return nil, fmt.Errorf("%w: the group changed meanwhile; look again", store.ErrConflict)
		}
		if kind != OpPromote { // that one can't wait for anything
			if err := m.free(ctx, tx, q.EnvironmentID, q.ResourceID); err != nil {
				return nil, err
			}
		}
		cur.Next, cur.Op = s, newOp(kind, q.By)
		cur.Op.From, cur.Op.To, cur.Op.Off = from, s.Seed, q.Off
		return cur, nil
	})
}

// ready reads a group for an operation.
func (m *Manager) ready(ctx context.Context, q Request) (*Group, *domain.Revision, *domain.Resource, error) {
	head, r, err := m.resource(ctx, m.Store, q.EnvironmentID, q.ResourceID)
	if err != nil {
		return nil, nil, nil, err
	}
	g, err := m.get(ctx, m.Store, q.ResourceID)
	if err != nil {
		return nil, nil, nil, err
	}
	if g == nil || !g.Ready {
		return nil, nil, nil, conflict("not_a_group", r.Name+" is a single Postgres", "There is no other member that could take over.", "Make it highly available first: kild db ha "+domain.EffectiveHostnames(head.Document)[q.ResourceID]+" --convert.")
	}
	if g.Op != nil {
		return nil, nil, nil, busy(g)
	}
	return g, head, r, nil
}

// target finds the member a person means, or the one that is best.
func (g *Group) target(s *sight, to, primary string) (*Part, *memberSight, error) {
	if to != "" {
		p := g.member(to)
		if p == nil {
			p = g.named(to)
		}
		if p == nil {
			var names []string
			for _, x := range g.Members {
				names = append(names, x.Name)
			}
			return nil, nil, refuse("no_such_member", to+" is not a member of "+g.Name, "Its members are "+strings.Join(names, ", ")+".", "Name one of them, or leave it out for the best one.", nil)
		}
		if p.ID == primary {
			return nil, nil, conflict("is_primary", p.Name+" is the primary already", "There is nothing to switch.", "Choose another member, or leave it out.")
		}
		return p, s.members[p.ID], nil
	}
	var best *Part
	var bs *memberSight
	for i := range g.Members {
		p, x := &g.Members[i], s.members[g.Members[i].ID]
		if p.ID == primary || x == nil || x.state == "stopped" {
			continue
		}
		if best == nil || x.better(bs) {
			best, bs = p, x
		}
	}
	if best == nil {
		return nil, nil, conflict("no_candidate", "No other member of "+g.Name+" answers", "A member has to run and have the data before it can take over.", "Look at the members (kild db ha "+g.Host+") and their logs. With one that runs, try again.")
	}
	return best, bs, nil
}

// better says that x lacks less than y. Their lag comes from the voters: while
// none answers, how far each has the log by its own word has to do.
func (x *memberSight) better(y *memberSight) bool {
	a, b := x.cluster == "sync_standby", y.cluster == "sync_standby"
	if a != b {
		return a
	}
	if x.timeline != y.timeline && x.timeline > 0 && y.timeline > 0 {
		return x.timeline > y.timeline
	}
	if x.log != y.log {
		return x.log > y.log
	}
	if x.lag == nil || y.lag == nil {
		return x.lag != nil && y.lag == nil
	}
	return *x.lag < *y.lag
}

// Switchover makes another member the primary, planned, without losing anything.
func (m *Manager) Switchover(ctx context.Context, q Request) error {
	g, head, r, err := m.ready(ctx, q)
	if err != nil {
		return err
	}
	s := m.look(ctx, g)
	if s == nil || s.primary == "" {
		return conflict("no_primary", "The group has no primary now", "A switchover hands over from one to the other, and nobody is the primary at the moment.", "Wait until the group has chosen one, or promote a member: kild db ha "+g.Host+" --promote.")
	}
	to, seen, err := g.target(s, q.To, s.primary)
	if err != nil {
		return err
	}
	if seen == nil || !seen.follows() {
		return conflict("not_caught_up", to.Name+" does not follow the primary", "It would have to copy or catch up first, and the switchover would wait for that.", "Wait until it is streaming (kild db ha "+g.Host+"), or choose another member.")
	}
	if err := confirmed(q, r.Name, fmt.Sprintf("%s becomes the primary. Open connections end, and writes stop for a few seconds.", to.Name)); err != nil {
		return err
	}
	if g.Level != Manual {
		return m.moving(ctx, q, g, OpSwitch, s.primary, to.ID, false)
	}
	// With two machines the only voter stands with the primary, so it has to
	// move too, or the group would still depend on the machine that was left.
	return m.reseat(ctx, q, g, head, OpSwitch, s.primary, *to)
}

func (m *Manager) moving(ctx context.Context, q Request, g *Group, kind, from, to string, force bool) error {
	return m.begun(ctx, q, func(_ store.Tx, cur *Group) (*Group, error) {
		if cur == nil || cur.Gen != g.Gen {
			return nil, errGone
		}
		if cur.Op != nil {
			return nil, busy(cur)
		}
		cur.Op = newOp(kind, q.By)
		cur.Op.Steps, cur.Op.Step, cur.Op.From, cur.Op.To, cur.Op.Force = []string{stepMove}, stepMove, from, to, force
		return cur, nil
	})
}

func (m *Manager) reseat(ctx context.Context, q Request, g *Group, head *domain.Revision, kind, from string, to Part) error {
	have := []Part{to}
	for _, p := range g.Members {
		if p.ID != to.ID {
			have = append(have, p)
		}
	}
	s, err := m.shape(ctx, m.Store, head.Document, g, plan{base: &g.Shape, have: have, replicas: len(have) - 1, asItIs: true})
	if err != nil {
		return err
	}
	return m.seat(ctx, q, g, kind, from, s)
}

// Promote makes a member the primary without the old one. It is for when that
// one is gone, so it refuses as long as it answers, and says what may be lost.
func (m *Manager) Promote(ctx context.Context, q Request) error {
	g, head, r, err := m.ready(ctx, q)
	if err != nil {
		return err
	}
	s := m.look(ctx, g)
	if s == nil {
		return ctx.Err()
	}
	from := cmp.Or(g.Primary, g.Seed)
	if p := g.member(cmp.Or(s.primary, s.hidden)); p != nil {
		return m.answers(g, s, p)
	}
	voters := 0
	for _, ok := range s.voters {
		if ok {
			voters++
		}
	}
	quorum := voters >= g.needed()
	if q.To == "" && s.members[from] != nil { // it runs and has everything; only the voters it needs are gone
		q.To = from
	}
	waits := func(p Part) bool { // the last change stopped it, and its seed never led, or went away before it was started (heal)
		return (g.Primary == "" || g.Unmet[p.ID] != nil) && !m.gone(p.Node)
	}
	if q.To == "" && len(s.members) == 0 {
		if at := slices.IndexFunc(g.Members, func(p Part) bool { return p.ID != from && waits(p) }); at >= 0 {
			q.To = g.Members[at].ID
		}
	}
	to, seen, err := g.target(s, q.To, "")
	if err != nil {
		return err
	}
	stopped := seen == nil && waits(*to)
	if stopped {
		seen = &memberSight{}
	}
	if seen == nil {
		return conflict("member_silent", to.Name+" does not answer", "Only a member that runs can become the primary.", "Bring its machine back, or choose another member.")
	}
	old := g.member(from)
	if old == nil {
		return errGone
	}
	if p := g.further(s, to.ID, from); p != nil {
		return isFurther(g, p, to)
	}
	if x := s.members[from]; x != nil && to.ID != from && x.state == "running" && x.timeline >= seen.timeline && !quorum {
		return conflict("primary_waits", old.Name+" runs, and has everything", "It was the primary and only stopped taking writes because too few voters answer. "+to.Name+" may lack the end of what it took.", "Promote "+old.Name+" itself, nothing is lost then: kild db ha "+g.Host+" --promote --to "+old.Name+".")
	}
	if p := m.island(g); p != nil && !q.Off {
		return m.stillOn(g, p)
	}
	if m.gone(old.Node) && !quorum && !q.Off { // a machine that went silent this minute is asked about when it is to stop (halt)
		return m.stillOn(g, old)
	}
	loses := "What the old primary took and " + to.Name + " did not get is lost."
	switch {
	case to.ID == from:
		loses = "It was the primary, so nothing is lost."
	case g.Primary != "" && g.Unmet[to.ID] != nil:
		loses = to.Name + " has not run since the group last changed its primary. Everything written since then is lost."
	case seen.lag != nil:
		loses = fmt.Sprintf("When it was last measured, %s lacked %s of the log. That, and what was written since, is lost.", to.Name, backup.HumanBytes(*seen.lag))
	}
	if p, x, err := g.target(s, "", ""); err == nil && seen.log > 0 && x.log > seen.log {
		loses += fmt.Sprintf(" %s has %s more of the log: with that one, less is lost.", p.Name, backup.HumanBytes(x.log-seen.log))
	}
	if off, _ := m.away(g); q.Off && len(off) > 0 {
		loses += " You said that " + names(off) + map[bool]string{true: " is", false: " are"}[len(off) == 1] + " off."
	}
	if err := confirmed(q, r.Name, to.Name+" becomes the primary. "+loses); err != nil {
		return err
	}
	if g.Level != Manual && quorum && to.ID != from && !stopped { // the group can decide, it only did not want to: every replica lags too far
		return m.moving(ctx, q, g, OpPromote, from, to.ID, true)
	}
	return m.reseat(ctx, q, g, head, OpPromote, from, *to)
}

// answers refuses to promote anybody next to a primary that runs.
func (m *Manager) answers(g *Group, s *sight, p *Part) error {
	if s.primary == "" {
		return conflict("primary_answers", p.Name+" is the primary and runs", "Only Kild can't reach it: another member still gets what it writes. Promoting that one next to it could make two, and what one of them takes would be lost.",
			"Repair the connection between this server and "+nodeLabel(m.Host.Nodes(), p.Node)+" (kild nodes list). If that machine has just died, the group notices within a minute: try again then.")
	}
	return conflict("primary_answers", p.Name+" is the primary and answers", "Promoting another one next to it could make two, and what one of them takes would be lost.", "Use Switch over: kild db ha "+g.Host+" --switchover. It loses nothing.")
}

// Revert makes a group a single Postgres again, with the primary's data.
func (m *Manager) Revert(ctx context.Context, q Request) error {
	g, _, r, err := m.ready(ctx, q)
	if err != nil {
		return err
	}
	if g.RevertUntil != nil && time.Now().After(*g.RevertUntil) && setWindow.Get(m.Config, m.chainOf(ctx, g)) != 0 {
		return conflict("revert_over", "The time to go back is over", "It ended on "+g.RevertUntil.Format("2 January 2006")+" (pgha.revert.window).", "To go back all the same: kild config set pgha.revert.window 0, then try again. The data stays what the primary has.")
	}
	s := m.look(ctx, g)
	if s == nil || s.primary == "" {
		return conflict("no_primary", "The group has no primary now", "The single Postgres starts from the primary's data, and nobody is one at the moment.", "Wait until the group has chosen one, or promote a member: kild db ha "+g.Host+" --promote.")
	}
	p := g.member(s.primary)
	if err := confirmed(q, r.Name, fmt.Sprintf("%s stops for about ten seconds and starts alone with the data of %s. The other members, the voters and their volumes are deleted.", r.Name, p.Name)); err != nil {
		return err
	}
	return m.begun(ctx, q, func(tx store.Tx, cur *Group) (*Group, error) {
		if cur == nil || cur.Gen != g.Gen {
			return nil, errGone
		}
		if cur.Op != nil {
			return nil, busy(cur)
		}
		if err := m.free(ctx, tx, q.EnvironmentID, q.ResourceID); err != nil {
			return nil, err
		}
		cur.Op = newOp(OpRevert, q.By)
		cur.Op.From, cur.Op.To = p.ID, q.ResourceID
		return cur, nil
	})
}

// SwapGroup puts restored data in place of a group's, in the transaction of
// the swap (backup.Options.SwapGroup). Every member starts from it; the volumes
// there are stay until that worked.
func (m *Manager) SwapGroup(ctx context.Context, tx store.Tx, w backup.GroupSwap) error {
	g, err := m.get(ctx, tx, w.ResourceID)
	if err != nil {
		return err
	}
	if g == nil || !g.Ready {
		return errGone
	}
	if g.Op != nil {
		return busy(g)
	}
	head, err := tx.GetRevision(ctx, w.EnvironmentID, 0)
	if err != nil {
		return err
	}
	if p := g.member(cmp.Or(g.Primary, w.ResourceID)); m.gone(p.Node) { // it may go on taking writes there
		return m.stillOn(g, p)
	}
	if p := m.island(g); p != nil {
		return m.unseen(g, p)
	}
	db := *g.member(w.ResourceID)
	if m.gone(db.Node) {
		return conflict("no_machine", "The machine of "+db.Name+" does not answer", "The restored volume is swapped in there.", "Bring it back (kild nodes list), or remove it and arrange the group again.")
	}
	db.Volume = w.VolumeID
	have := []Part{db}
	for _, p := range g.Members {
		if p.ID != db.ID {
			p.Volume = newID() // its copy of the older data stays on the old one
			have = append(have, p)
		}
	}
	s, err := m.shape(ctx, tx, head.Document, g, plan{base: &g.Shape, have: have, replicas: len(have) - 1, asItIs: true})
	if err != nil {
		return err
	}
	g.Next, g.Op = s, newOp(OpRestore, w.By)
	g.Op.From, g.Op.To, g.Op.Volume, g.Op.Restore = cmp.Or(g.Primary, w.ResourceID), w.ResourceID, w.Volume, w.RestoreID
	m.poke()
	return put(ctx, tx, g)
}

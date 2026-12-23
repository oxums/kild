package pgha

import (
	"cmp"
	"context"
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

// Health of a group.
const (
	HealthOK      = "ok"
	HealthPartial = "degraded"    // something is missing, and a failover still works
	HealthAlone   = "unprotected" // it works, and nothing could take over
	HealthMoving  = "moving"      // it is choosing a primary, or being changed
	HealthDown    = "down"        // nobody takes writes
	HealthUnknown = "unknown"     // Kild has not heard from it yet
)

// State is what the page, the CLI and the API show.
type State struct {
	Enabled bool   `json:"enabled" doc:"pgha.enabled: new groups can be made."`
	Group   bool   `json:"group" doc:"It is a group, or is becoming one or a single Postgres right now."`
	Offer   *Offer `json:"offer" doc:"What this installation can make of a single Postgres; null for a group."`

	Level        string        `json:"level,omitempty" enum:"automatic,manual,process," doc:"automatic: it fails over by itself. manual: a person presses Promote. process: it survives a crashed process, not a dead machine."`
	Health       string        `json:"health,omitempty" enum:"ok,degraded,unprotected,moving,down,unknown,"`
	Headline     string        `json:"headline,omitempty" doc:"The health in a few words."`
	Detail       string        `json:"detail,omitempty" doc:"What that means, and what to do about it."`
	Primary      string        `json:"primary,omitempty" doc:"The member that takes writes now; empty: none does."`
	WriteAddress string        `json:"writeAddress,omitempty" doc:"Always goes to the primary."`
	ReadAddress  string        `json:"readAddress,omitempty" doc:"Goes to the replicas, or to the primary while there is none."`
	Synchronous  bool          `json:"synchronous"`
	MaxLag       int           `json:"maxLagBytes" doc:"Without synchronous commits, a replica that lacks more than this does not take over by itself."`
	Members      []MemberView  `json:"members" nullable:"false"`
	Voters       []VoterView   `json:"voters" nullable:"false"`
	Needed       int           `json:"needed" doc:"How many voters have to agree."`
	Watchdog     bool          `json:"watchdog" doc:"A device restarts a machine whose primary froze. Containers have none today."`
	Failsafe     bool          `json:"failsafe" doc:"No voter answers, and the primary goes on because it reaches every member."`
	Failover     *FailoverView `json:"failover" doc:"The last one."`
	Op           *OpView       `json:"op" doc:"What runs now."`
	Last         *OpView       `json:"last" doc:"What ran last, with its error if it did not work."`
	Revert       *RevertView   `json:"revert"`
	Improve      string        `json:"improve,omitempty" doc:"Why arranging the group again would make it better; empty: it would not."`
	Certificates *CertView     `json:"certificates"`
	At           time.Time     `json:"at" doc:"When the members were asked last."`
}

// Offer is what a conversion would give.
type Offer struct {
	Level    string `json:"level" enum:"automatic,manual,process"`
	Machines int    `json:"machines" doc:"How many can take a member or a voter now."`
	Replicas int    `json:"replicas" doc:"Suggested (pgha.replicas)."`
	Most     int    `json:"most" doc:"The most replicas there is a machine for."`
	Sync     bool   `json:"synchronous" doc:"Suggested (pgha.synchronous)."`
	Why      string `json:"why" doc:"What it means, in a sentence."`
}

// MemberView is one copy of the data.
type MemberView struct {
	ID       string `json:"id" doc:"Its resource: logs, metrics and deployments are there."`
	Name     string `json:"name"`
	Node     string `json:"node"`
	NodeName string `json:"nodeName"`
	NodeGone bool   `json:"nodeGone" doc:"Nobody can reach its machine."`
	Region   string `json:"region,omitempty"`
	Role     string `json:"role" enum:"primary,replica"`
	Sync     bool   `json:"sync" doc:"A commit waits for this one."`
	State    string `json:"state" doc:"running, streaming, starting, creating replica, silent…"`
	LagBytes *int64 `json:"lagBytes" doc:"How much of the log it lacked when that was measured last; null: unknown."`
	Timeline int    `json:"timeline,omitempty"`
	Volume   string `json:"volume"`
	Waits    bool   `json:"waits" doc:"It starts anew with a change as soon as all the others are well."`
}

// VoterView is one voter.
type VoterView struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Node     string `json:"node"`
	NodeName string `json:"nodeName"`
	OK       bool   `json:"ok"`
}

// FailoverView is a change of the primary that nobody asked for.
type FailoverView struct {
	At   time.Time `json:"at"`
	From string    `json:"from" doc:"A member's name."`
	To   string    `json:"to"`
}

// OpView is an operation.
type OpView struct {
	Kind      string             `json:"kind" enum:"convert,arrange,switchover,promote,restore,revert,delete"`
	Title     string             `json:"title"`
	To        string             `json:"to,omitempty" doc:"The member that becomes the primary."`
	Steps     []StepView         `json:"steps" nullable:"false"`
	StartedAt time.Time          `json:"startedAt"`
	DoneAt    *time.Time         `json:"doneAt"`
	Undoing   bool               `json:"undoing" doc:"A step did not work, and it goes back to what was."`
	Trouble   string             `json:"trouble,omitempty" doc:"Why the step is tried again."`
	Error     *store.BackupError `json:"error"`
}

// StepView is one step of an operation.
type StepView struct {
	Name    string `json:"name"`
	Title   string `json:"title"`
	State   string `json:"state" enum:"pending,running,done,failed"`
	Message string `json:"message,omitempty"`
}

// RevertView is the way back to a single Postgres.
type RevertView struct {
	Allowed bool       `json:"allowed"`
	Until   *time.Time `json:"until" doc:"null: always (pgha.revert.window is 0)."`
	Volumes []string   `json:"volumes" nullable:"false" doc:"The volumes that are deleted then."`
}

// CertView is how long the group's certificates are good.
type CertView struct {
	Until   time.Time `json:"until"`
	Warning string    `json:"warning,omitempty"`
}

var stepTitles = map[string]string{stepBackup: "Back up", stepCheck: "Check", stepVoters: "Start voters", stepStop: "Stop cleanly", stepStart: "Start the primary", stepCopy: "Copy to the replicas", stepMove: "Switch over", stepClean: "Tidy up", stepSingle: "Start alone", stepGone: "Delete what is left"}

var opTitles = map[string]string{OpConvert: "Making it highly available", OpArrange: "Arranging the group again", OpDelete: "Deleting the group", OpSwitch: "Switching over", OpPromote: "Promoting", OpRestore: "Starting from the restored data", OpRevert: "Going back to a single Postgres"}

func (g *Group) opView(op *Op) *OpView {
	if op == nil {
		return nil
	}
	v := &OpView{Kind: op.Kind, Title: opTitles[op.Kind], StartedAt: op.StartedAt, Undoing: op.Undo && op.DoneAt.IsZero(), Trouble: op.Trouble, Error: op.Error, Steps: []StepView{}}
	if !op.DoneAt.IsZero() {
		at := op.DoneAt
		v.DoneAt = &at
	}
	for _, s := range []*Shape{&g.Shape, g.Next} {
		if s != nil && s.member(op.To) != nil {
			v.To = s.member(op.To).Name
		}
	}
	at := slices.Index(op.Steps, op.Step)
	if op.Undo {
		at = slices.Index(op.Steps, op.Failed)
	}
	for i, n := range op.Steps {
		x := StepView{Name: n, Title: stepTitles[n], State: "pending"}
		switch {
		case i < at, op.Failed == "" && v.DoneAt != nil:
			x.State = "done"
		case i == at && op.Failed == n:
			x.State = "failed"
		case i == at:
			x.State, x.Message = "running", op.Message
		}
		v.Steps = append(v.Steps, x)
	}
	return v
}

// Get is a database's state.
func (m *Manager) Get(ctx context.Context, envID, resID string) (*State, error) {
	_, r, err := m.resource(ctx, m.Store, envID, resID)
	var no refusal
	if errors.As(err, &no) && no.Code == "part_of_group" { // a member shows its group
		var head *domain.Revision
		if head, err = m.Store.GetRevision(ctx, envID, 0); err != nil {
			return nil, err
		}
		resID = head.Document.Resources[resID].HA.Of
		r = head.Document.Resources[resID]
	}
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, fmt.Errorf("resource %s: %w", resID, store.ErrNotFound)
	}
	g, err := m.get(ctx, m.Store, resID)
	if err != nil {
		return nil, err
	}
	if g == nil {
		env, err := m.Store.GetEnvironment(ctx, envID)
		if err != nil {
			return nil, err
		}
		g = &Group{ProjectID: env.ProjectID, EnvironmentID: envID, ResourceID: resID}
	}
	return m.view(ctx, g), nil
}

func (m *Manager) view(ctx context.Context, g *Group) *State {
	c := m.chainOf(ctx, g)
	t := tuning(m.Config, c)
	all := m.Host.Nodes()
	st := &State{Enabled: SetEnabled.Get(m.Config, c), MaxLag: t.MaxLag, Group: g.Ready || g.Op != nil, Members: []MemberView{}, Voters: []VoterView{}, Op: g.opView(g.Op), Last: g.opView(g.Last), At: time.Now().UTC()}
	if !g.Ready {
		n := len(usable(all, nil))
		st.Offer = &Offer{Level: levelOf(n), Machines: n, Replicas: min(setReplicas.Get(m.Config, c), max(1, n-1)), Most: max(1, n-1), Sync: setSync.Get(m.Config, c), Why: offerText(n)}
		if g.Op != nil {
			st.Health, st.Headline, st.Detail = HealthMoving, opTitles[g.Op.Kind], "The database serves as before until it restarts once."
		}
		return st
	}
	s := m.sight(g.ResourceID)
	if s != nil && s.gen != g.Gen {
		s = nil
	}
	h := judgeGroup(g, s, t, time.Now())
	st.Level, st.Health, st.Headline, st.Detail = g.Level, h.Health, h.Headline, h.Detail
	st.WriteAddress, st.ReadAddress, st.Synchronous, st.Needed = host(g.Host)+":5432", host(g.ReadHost)+":5432", g.Sync, g.needed()
	if s != nil {
		st.Primary, st.Failsafe, st.At = s.primary, s.failsafe, s.at
	}
	for _, p := range g.Members {
		v := MemberView{ID: p.ID, Name: p.Name, Node: p.Node, NodeName: nodeLabel(all, p.Node), NodeGone: m.gone(p.Node), Region: p.Site, Role: "replica", State: "silent", Volume: p.Volume}
		if s != nil && s.members[p.ID] != nil {
			x := s.members[p.ID]
			v.State, v.LagBytes, v.Timeline, v.Sync = x.state, x.lag, x.timeline, x.cluster == "sync_standby" || x.cluster == "quorum_standby"
		}
		if p.ID == st.Primary {
			v.Role = "primary"
		}
		if m.kept(ctx, g, p) {
			v.State = "stays out"
		} else if u := g.Unmet[p.ID]; u != nil && u.Apart {
			v.State = "waits"
		} else if s != nil && s.members[p.ID] != nil && s.members[p.ID].help != "" {
			v.State = "stuck"
		}
		v.Waits = slices.Contains(g.Pending, p.ID)
		st.Members = append(st.Members, v)
	}
	for _, p := range g.Voters {
		st.Voters = append(st.Voters, VoterView{ID: p.ID, Name: p.Name, Node: p.Node, NodeName: nodeLabel(all, p.Node), OK: s != nil && s.voters[p.ID]})
	}
	if f := g.Failover; f != nil {
		st.Failover = &FailoverView{At: f.At, From: cmpName(g, f.From), To: cmpName(g, f.To)}
	}
	st.Revert = &RevertView{Until: g.RevertUntil, Volumes: []string{}}
	if setWindow.Get(m.Config, c) == 0 {
		st.Revert.Until = nil
	}
	st.Revert.Allowed = g.Op == nil && (st.Revert.Until == nil || time.Now().Before(*st.Revert.Until))
	keep := cmp.Or(st.Primary, g.Primary)
	for _, p := range slices.Concat(g.Members, g.Voters) {
		if p.ID != keep {
			st.Revert.Volumes = append(st.Revert.Volumes, p.Name)
		}
	}
	st.Certificates = &CertView{Until: g.CertsUntil}
	if time.Until(g.CertsUntil) < certWarning {
		st.Certificates.Warning = "They could not be renewed yet. After that day the members do not trust each other any more, and nothing takes over."
	}
	st.Improve = improve(g, all, imageFor(setImage.Get(m.Config, c), g.Major))
	return st
}

func offerText(n int) string {
	switch levelOf(n) {
	case Automatic:
		return fmt.Sprintf("%d machines: it fails over by itself.", n)
	case Manual:
		return "2 machines: when one dies, you press Promote. With a third, which may hold nothing but a vote, it fails over by itself."
	}
	return "1 machine: it survives a crashed process, not a dead machine. Add machines first: kild nodes add."
}

// improve says why a new arrangement would be better, in the words of the button's hint.
func improve(g *Group, all []placement.Node, image string) string {
	there := func(id string) bool {
		return slices.ContainsFunc(all, func(n placement.Node) bool { return n.ID == id })
	}
	rank := map[string]int{Process: 0, Manual: 1, Automatic: 2}
	for _, p := range slices.Concat(g.Members, g.Voters) {
		if !there(p.Node) {
			return p.Name + " was on a machine that was removed. Arranging the group again gives it another one."
		}
		if slices.ContainsFunc(all, func(n placement.Node) bool { return n.ID == p.Node && n.Out != "" && !n.Gone }) {
			if p.ID == cmp.Or(g.Primary, g.Seed) {
				return "The primary is on " + nodeLabel(all, p.Node) + ", which takes no new work. Switch over first; arranging the group again gives " + p.Name + " another machine then."
			}
			return p.Name + " is on " + nodeLabel(all, p.Node) + ", which takes no new work. Arranging the group again gives it another machine."
		}
	}
	if best := levelOf(len(usable(all, nil))); rank[best] > rank[g.Level] {
		if best == Automatic {
			return "There are three machines now: arranged again, it fails over by itself."
		}
		return "There is a second machine now: arranged again, it survives the loss of one."
	}
	if g.Image != image {
		return "pgha.image names another image: " + image + "."
	}
	return ""
}

// apart says why a member stays out.
func (g *Group) apart(p Part) string {
	return p.Name + " led on its own while the group had another primary, so it has rows the group does not have, and lacks the group's. It stays out, since pgha.fresh_copy is off."
}

// unseen says why a member can't be started yet.
func (g *Group) unseen(p Part) string {
	return p.Name + " waits, because Kild could not look at its data: " + strings.TrimSuffix(g.Unmet[p.ID].Trouble, ".") + ". Kild tries again every minute. Look at its machine (kild nodes list), and whether that can pull " + g.Image + "."
}

// health is the honest label of a group.
type health struct{ Health, Headline, Detail string }

// judgeGroup says how a group is. Pure.
func judgeGroup(g *Group, s *sight, t Tuning, now time.Time) health {
	if op := g.Op; op != nil {
		h := health{HealthMoving, opTitles[op.Kind], ""}
		if op.Undo {
			h.Headline, h.Detail = "Going back to what was", "A step did not work."
		}
		return h
	}
	if s == nil {
		return health{HealthUnknown, "Nothing heard yet", "Kild asks the members now."}
	}
	voters := 0
	for _, v := range g.Voters {
		if s.voters[v.ID] {
			voters++
		}
	}
	follow, behind, waiting, help := 0, []string{}, []string{}, ""
	var best *Part
	var least int64
	for i, p := range g.Members {
		x := s.members[p.ID]
		if p.ID == s.primary {
			continue
		}
		switch {
		case x == nil || !x.follows() && s.primary != "":
			waiting = append(waiting, p.Name)
			if u := g.Unmet[p.ID]; u != nil && u.Apart && !t.Fresh {
				help += " " + g.apart(p) + " To delete its data and copy the primary's: kild config set pgha.fresh_copy true."
			} else if u != nil && u.Trouble != "" {
				help += " " + g.unseen(p)
			} else if u != nil && u.Apart {
				help += " " + p.Name + " led on its own while the group had another primary. It copies the primary's data as soon as no other member copies."
			} else if x != nil && x.help != "" {
				help += " " + x.help
			}
			continue
		case !g.Sync && x.lag != nil && *x.lag > int64(t.MaxLag):
			behind = append(behind, fmt.Sprintf("%s lacks %s", p.Name, backup.HumanBytes(*x.lag)))
		default:
			follow++
		}
		if x.lag != nil && (best == nil || *x.lag < least) {
			best, least = &g.Members[i], *x.lag
		}
	}
	quorum := voters >= g.needed()
	if s.primary == "" {
		was := cmpName(g, cmp.Or(g.Primary, g.Seed))
		h := health{Health: HealthDown, Headline: "No primary: writes fail"}
		switch {
		case s.hidden != "" && now.Sub(s.since) >= t.TTL: // until then it may just have died
			by := cmpName(g, s.hidden)
			return health{HealthUnknown, "Kild can't reach the primary", by + " runs, and another member gets what it writes, so the database works for whoever reaches it. Repair the connection between this server and that machine: kild nodes list."}
		case g.Level == Manual:
			h.Detail = was + " does not answer. If it stays away, promote the other member."
		case !quorum:
			h.Detail = fmt.Sprintf("%d of %d voters answer, %d are needed. Bring their machines back, or promote a member.", voters, len(g.Voters), g.needed())
		case follow == 0 && len(behind) > 0:
			h.Detail = strings.Join(behind, ", ") + ", so nothing takes over by itself. Bring " + was + " back, or promote a member and lose that. The limit is pgha.max_lag_on_failover: " + backup.HumanBytes(int64(t.MaxLag)) + "."
		case s.since.IsZero() || now.Sub(s.since) < 2*t.TTL:
			return health{HealthMoving, "Failing over", "The members choose a new primary. That takes up to " + t.TTL.String() + " after the old one went silent."}
		default:
			h.Detail = "No member has taken over. Look at their logs, or promote one."
		}
		return h
	}
	replicas := len(g.Members) - 1
	switch {
	case s.failsafe:
		return health{HealthAlone, "Works, but nothing can take over", "No voter answers. The primary goes on because it reaches every member, and stops taking writes when it loses one."}
	case !quorum:
		return health{HealthAlone, "Works, but nothing can take over", fmt.Sprintf("%d of %d voters answer, and %d are needed. Bring their machines back, or arrange the group again.", voters, len(g.Voters), g.needed())}
	case replicas > 0 && follow == 0 && len(behind) == 0:
		return health{HealthAlone, "Works, but nothing can take over", "No replica has the data: " + strings.Join(waiting, ", ") + "." + help}
	case follow == 0 && len(behind) > 0:
		return health{HealthAlone, "Works, but nothing can take over", strings.Join(behind, ", ") + ". A replica that is further behind than pgha.max_lag_on_failover (" + backup.HumanBytes(int64(t.MaxLag)) + ") does not take over by itself." + help}
	case len(waiting)+len(behind) > 0:
		return health{HealthPartial, "Works, with less protection", "Not ready to take over: " + strings.Join(append(waiting, behind...), ", ") + "." + help}
	case voters < len(g.Voters):
		return health{HealthPartial, "Works, with less protection", fmt.Sprintf("%d of %d voters answer. One more may be lost only if %d still agree.", voters, len(g.Voters), g.needed())}
	}
	h := health{HealthOK, "Healthy", "Fails over by itself."}
	switch g.Level {
	case Manual:
		h.Detail = "When the primary's machine dies, you press Promote."
		if p := g.member(s.primary); p != nil && p.Node == placement.Server {
			h.Detail = "The primary is on Kild's own machine: if that dies, nobody can press Promote. Switch over to cover both."
		}
	case Process:
		h.Detail = "Survives a crashed process, not a dead machine."
	}
	return h
}

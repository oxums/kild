package pgha

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// healAgain is how long a part that did not start is left alone.
const healAgain = 5 * time.Minute

// alignAgain is how often the members' limits are compared with the database's.
const alignAgain = 15 * time.Second

// watch looks at a group once: what happened, what people have to know, and
// what Kild can put right by itself. Failing over is not among that.
func (m *Manager) watch(ctx context.Context, g *Group) {
	s := m.look(ctx, g)
	if s == nil || ctx.Err() != nil {
		return
	}
	if s.primary == "" && g.Op == nil && m.again("there:"+g.ResourceID, time.Minute) {
		if _, err := m.Store.GetEnvironment(ctx, g.EnvironmentID); errors.Is(err, store.ErrNotFound) { // deleted, with everything in it
			_ = m.Store.Tx(ctx, func(tx store.Tx) error { return m.Forget(ctx, tx, g.ResourceID) })
			return
		}
	}
	if s.primary != "" && (g.Primary == "" || g.Sent == "") && g.Op == nil { // the first primary since a change that was given up
		if err := m.settled(ctx, g, s.primary); err != nil {
			m.Logger.Warn("the new primary is not set up yet", "resource", g.ResourceID, "err", err)
			m.publish(ctx, g.ResourceID)
			return
		}
	}
	m.note(ctx, g, s)
	if g, err := m.get(ctx, m.Store, g.ResourceID); err == nil && g != nil && g.Op == nil && g.Gen == s.gen {
		if m.again("sweep:"+g.ResourceID, sweepAgain) {
			if err := m.sweep(ctx, g); err != nil && ctx.Err() == nil {
				m.Logger.Warn("volumes of an older shape of the group are not deleted yet", "resource", g.ResourceID, "err", err)
			}
		}
		m.heal(ctx, g, s)
		m.unstick(ctx, g, s)
		m.alarm(ctx, g, m.sight(g.ResourceID))
		if s.primary != "" && m.again("refresh:"+g.ResourceID, 0) {
			if err := m.refresh(ctx, g, s); err != nil && ctx.Err() == nil {
				m.again("refresh:"+g.ResourceID, time.Minute)
				m.Logger.Warn("a group's certificates or settings are not up to date yet", "resource", g.ResourceID, "err", err)
			}
		}
	}
	m.publish(ctx, g.ResourceID)
}

// note writes down who the primary is. One that nobody asked for is a failover.
func (m *Manager) note(ctx context.Context, g *Group, s *sight) {
	if s.primary == "" || s.gen != g.Gen || s.primary == g.Primary && s.timeline <= g.Timeline {
		return
	}
	var told *Failover
	n, err := m.change(ctx, g.ResourceID, func(_ store.Tx, cur *Group) (bool, error) {
		told = nil
		if cur.Gen != s.gen || cur.member(s.primary) == nil || cur.Op != nil && cur.Op.Step == stepStart { // that step waits for it, and has more to do then
			return false, nil
		}
		if s.primary != cur.Primary {
			if cur.Primary != "" && (cur.Op == nil || cur.Op.Step != stepMove) {
				told = &Failover{At: time.Now().UTC(), From: cur.Primary, To: s.primary}
				cur.Failover = told
			}
			cur.Primary, cur.MovedAt = s.primary, time.Now().UTC()
		}
		cur.Timeline = max(cur.Timeline, s.timeline)
		cur.began(s.timeline) // the change that made this shape was given up before its seed led
		return true, nil
	})
	if err != nil || told == nil || m.Notify == nil {
		return
	}
	from, to := cmpName(n, told.From), cmpName(n, told.To)
	m.Notify(ctx, Notice{Event: "database.failover", Bad: true, Title: n.Host + " failed over to " + to, ProjectID: n.ProjectID, EnvironmentID: n.EnvironmentID, ResourceID: n.ResourceID,
		Body: fmt.Sprintf("%s is the primary now; it was %s. The address %s did not change, and open connections had to connect again. %s joins as a replica when it is back.", to, from, host(n.Host), from)})
}

func cmpName(g *Group, id string) string {
	if p := g.member(id); p != nil {
		return p.Name
	}
	return id
}

// again says whether something may be tried now, and not again for a while.
func (m *Manager) again(key string, wait time.Duration) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	ok := time.Now().After(m.tries[key])
	if ok && wait > 0 {
		m.tries[key] = time.Now().Add(wait)
	}
	return ok
}

// heal starts the parts that should run and do not: members whose machine was
// away during a change, a replica whose first start failed, and what still is
// as an older shape had it because the change ended before its turn. Until the
// seed of a shape has led, no other member starts: Patroni has any member with
// data set up an empty cluster, and the others may lack the last writes. One
// with data from before this shape also waits for somebody who leads (meet).
func (m *Manager) heal(ctx context.Context, g *Group, s *sight) {
	last, err := m.Store.LatestDeployments(ctx, g.EnvironmentID)
	if err != nil {
		return
	}
	for _, p := range slices.Concat(g.Members, g.Voters, []Part{{ID: g.Proxy}, {ID: g.Reader}}) {
		if g.Primary == "" && p.ID != g.Seed && g.member(p.ID) != nil {
			continue
		}
		if g.Unmet[p.ID] != nil && (s.primary == "" || m.kept(ctx, g, p)) {
			continue
		}
		d := last[p.ID]
		anew := d == nil || d.State == domain.DeployFailed || d.State == domain.DeployCrashed || d.State == domain.DeployCancelled || d.State == domain.DeployRemoved ||
			d.Revision < g.Revision && !slices.ContainsFunc(g.Voters, func(v Part) bool { return v.ID == p.ID }) // voters are never another shape's, and come before it
		if !anew && d.State != domain.DeployPaused || p.Node != "" && m.gone(p.Node) {
			continue
		}
		if !m.again(p.ID, healAgain) {
			continue
		}
		m.starting(p.ID, true)
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			defer m.starting(p.ID, false)
			dep := ""
			ok, err := m.meet(ctx, g, p)
			if !ok {
				if err != nil && ctx.Err() == nil {
					m.Logger.Warn("a member that was away does not start yet", "resource", p.ID, "group", g.ResourceID, "err", err)
				}
				m.mu.Lock()
				m.tries[p.ID] = time.Now().Add(time.Minute) // nothing was tried yet
				m.mu.Unlock()
				return
			}
			if anew {
				err = m.Host.Commit(ctx, Change{EnvironmentID: g.EnvironmentID, Message: "High availability of " + g.Name + ": start a part again", Deploy: []string{p.ID}, After: func(tx store.Tx, ids map[string]string) error {
					dep = ids[p.ID]
					_, err := m.idle(ctx, tx, g)
					return err
				}})
			} else {
				_, err = m.idle(ctx, m.Store, g)
			}
			if err == nil && d != nil && d.State == domain.DeployPaused { // then a new deployment is paused too. An operation that began since waits for this (halt)
				err = m.Host.Start(ctx, g.EnvironmentID, p.ID, dep)
			}
			if err != nil && ctx.Err() == nil {
				m.Logger.Warn("a part of a group did not start", "resource", p.ID, "group", g.ResourceID, "err", err)
			}
		}()
	}
}

// unstick helps a replica that runs, but follows nobody and has not got any
// further for pgha.stuck_after. Patroni compares the settings of the connection
// and waits, for good: when the log it needs is gone from the primary
// (pgha.max_retained), or its data took another way. A new copy ends that. The
// old data is deleted first, so the member has to show before that it can log
// in to the primary, and Patroni refuses without one. One copy has to do: when
// the member is stuck again without having followed, a person is asked. And one
// member copies at a time.
func (m *Manager) unstick(ctx context.Context, g *Group, s *sight) {
	c := m.chainOf(ctx, g)
	after := setStuck.Get(m.Config, c)
	copying := func(p Part) bool { // it was told to, or does it for another reason
		x := s.members[p.ID]
		return x != nil && x.help == "" && (x.state == "creating replica" || !m.again("copied:"+p.ID, 0))
	}
	busy := slices.ContainsFunc(g.Members, copying)
	for _, p := range g.Members {
		x := s.members[p.ID]
		if x == nil || s.at.Sub(x.moved) < after || !m.again("stuck:"+p.ID, after) { // never the primary: it follows by itself
			continue
		}
		env := map[string]string{"KILD_DATA": m.dataDir(ctx, g, p.ID)}
		out, err := x.inside, error(nil)
		if x.state != "running" { // it takes no connections, so how far it is can only be seen from inside
			if out, err = m.World.Inside(ctx, g.EnvironmentID, p.ID, scriptMark, env); err == nil && out != x.inside {
				m.found(g, p.ID, func(x *memberSight) { x.inside, x.moved, x.help = out, time.Now().UTC(), "" })
				continue
			}
		}
		help := ""
		if err != nil {
			help = p.Name + " does not follow the primary, and Kild can't look inside to see whether it gets on: " + strings.TrimSuffix(err.Error(), ".") + ". Look at its machine and its log: kild nodes list and kild logs " + p.Name + "."
		} else if !setFresh.Get(m.Config, c) {
			help = p.Name + " gets nothing from the primary and can't get on by itself. Only a new copy of the data helps, and pgha.fresh_copy is off. Turn it on: kild config set pgha.fresh_copy true."
		} else if (x.state == "running" || out != "") && !m.again("copied:"+p.ID, 0) { // without data the copy was cut off, and nothing is there to lose
			help = p.Name + " gets nothing from the primary, and a new copy of the data did not change that. Its log says why: kild logs " + p.Name + "."
		} else if busy { // what this one has may still be needed
			help = p.Name + " gets nothing from the primary. It copies the data again when another member is done with that."
		} else if err := m.recopy(ctx, g, p, env); err != nil {
			help = p.Name + " gets nothing from the primary, and Kild can't have it copy the data again: " + strings.TrimSuffix(err.Error(), ".") + ". What it has stays, and Kild tries again every " + after.String() + ". Usually the two machines don't reach each other: kild nodes list shows them, and kild logs " + p.Name + " says more."
		} else {
			busy = true
			m.again("copied:"+p.ID, setCopy.Get(m.Config, c)) // or until it follows (look)
			m.Logger.Warn("a replica got nothing from the primary any more and copies everything again", "group", g.ResourceID, "member", p.Name, "since", x.moved)
		}
		m.found(g, p.ID, func(x *memberSight) {
			if x.help = help; help == "" {
				x.moved = time.Now().UTC()
			}
		})
	}
}

// recopy has a replica delete its data and copy the primary's, if it can.
func (m *Manager) recopy(ctx context.Context, g *Group, p Part, env map[string]string) error {
	if _, err := m.World.Inside(ctx, g.EnvironmentID, p.ID, scriptReach, env); err != nil {
		return fmt.Errorf("it can't log in to the primary (%w)", err)
	}
	code, b, err := m.ask(ctx, g, &g.Shape, p, restPort, http.MethodPost, "/reinitialize", obj{"force": true, "from_leader": true})
	if err == nil && code != http.StatusOK {
		err = errors.New(short(string(b)))
	}
	return err
}

// found adds to what was seen of a member. Others read a sight, so it is another one then.
func (m *Manager) found(g *Group, id string, add func(x *memberSight)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	old := m.seen[g.ResourceID]
	if old == nil || old.gen != g.Gen || old.members[id] == nil {
		return
	}
	s, x := *old, *old.members[id]
	add(&x)
	s.members = maps.Clone(old.members)
	s.members[id] = &x
	m.seen[g.ResourceID] = &s
}

func (m *Manager) starting(id string, on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if on {
		m.heals[id] = true
	} else {
		delete(m.heals, id)
	}
}

func (m *Manager) starts(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.heals[id]
}

// idle reads a group again, and fails when an operation has begun since the watch loop looked.
func (m *Manager) idle(ctx context.Context, st store.Ops, g *Group) (*Group, error) {
	cur, err := m.get(ctx, st, g.ResourceID)
	if err == nil && (cur == nil || cur.Gen != g.Gen || cur.Op != nil) {
		err = fmt.Errorf("%w: the group is being changed", store.ErrConflict)
	}
	return cur, err
}

// alarm tells people about a group that is incomplete for too long, once, and when it is over.
func (m *Manager) alarm(ctx context.Context, g *Group, s *sight) {
	t := tuning(m.Config, m.chainOf(ctx, g))
	h := judgeGroup(g, s, t, time.Now())
	bad := h.Health
	if bad == HealthOK || bad == HealthMoving {
		bad = ""
	}
	wait := setDegraded.Get(m.Config, m.chainOf(ctx, g))
	if bad == HealthDown {
		wait = min(wait, 2*t.TTL)
	}
	tell := bad != "" && bad == g.Bad && !g.Told && time.Since(g.BadSince) >= wait
	over := bad == "" && g.Told
	if bad == g.Bad && !tell && !over {
		return
	}
	n, err := m.change(ctx, g.ResourceID, func(_ store.Tx, cur *Group) (bool, error) {
		if bad != cur.Bad {
			cur.BadSince = time.Now().UTC()
			if bad == "" || bad == HealthDown { // worse than what was told
				cur.Told = false
			}
		}
		cur.Bad, cur.Told = bad, cur.Told || tell
		return true, nil
	})
	if err != nil || m.Notify == nil || !tell && !over {
		return
	}
	note := Notice{Event: "database.ha.degraded", Bad: true, Title: n.Host + ": " + h.Headline, Body: h.Detail, ProjectID: n.ProjectID, EnvironmentID: n.EnvironmentID, ResourceID: n.ResourceID}
	if over {
		note.Bad, note.Title = false, n.Host+" is fully protected again"
	}
	m.Notify(ctx, note)
}

// Rotate gives the replication role another password: it is written down here,
// and refresh puts it in place and tries again until it is.
func (m *Manager) Rotate(ctx context.Context, tx store.Tx, resID string) error {
	g, err := m.get(ctx, tx, resID)
	if err != nil || g == nil || !g.Ready { // a new shape on its way has another password anyway; this is for when it does not work
		return err
	}
	k, err := m.open(ctx, tx, g, &g.Shape)
	if err != nil {
		return err
	}
	k.Next, g.Renew = rand.Text(), true
	if g.Secret, err = m.seal(ctx, tx, g, k); err != nil {
		return err
	}
	return put(ctx, tx, g)
}

// refresh keeps the certificates, the replication password and the shared
// configuration as they should be.
func (m *Manager) refresh(ctx context.Context, g *Group, s *sight) error {
	life := setCert.Get(m.Config, m.chainOf(ctx, g))
	if g.Renew || time.Now().After(renewAt(g.CertsUntil, life)) {
		if err := m.renew(ctx, g, s, life); err != nil {
			if left := time.Until(g.CertsUntil); left < certWarning && !g.CertsTold && m.Notify != nil {
				if _, cerr := m.change(ctx, g.ResourceID, func(_ store.Tx, cur *Group) (bool, error) { cur.CertsTold = true; return true, nil }); cerr == nil {
					m.Notify(ctx, Notice{Event: "database.ha.degraded", Bad: true, Title: "The certificates of " + g.Host + "'s group end on " + g.CertsUntil.Format("2 January"), ProjectID: g.ProjectID, EnvironmentID: g.EnvironmentID, ResourceID: g.ResourceID,
						Body: "Kild could not renew them: " + err.Error() + ". After that day the members do not trust each other any more and nothing takes over. Bring every machine of the group back, or arrange it again: kild db ha " + g.Host + " --convert."})
				}
			}
			return err
		}
		return nil
	}
	if m.again("align:"+g.ResourceID, alignAgain) {
		if err := m.align(ctx, g); err != nil {
			return err
		}
	}
	if len(g.Pending) > 0 {
		if err := m.roll(ctx, g, s); err != nil {
			return err
		}
	}
	if g.Sent != m.wanted(ctx, g) {
		return m.configure(ctx, g)
	}
	return nil
}

// renew makes new certificates with the group's own authority, and gives the
// role its next password if there is one.
func (m *Manager) renew(ctx context.Context, g *Group, s *sight, life time.Duration) error {
	k, err := m.open(ctx, m.Store, g, &g.Shape)
	if err != nil {
		return err
	}
	if k.Next != "" {
		q, err := roleSQL(k.Next)
		if err != nil {
			return err
		}
		if _, err := m.World.SQL(ctx, g.EnvironmentID, s.primary, q); err != nil {
			return fmt.Errorf("give the replication role its new password: %w", err)
		}
		k.Password, k.Next = k.Next, ""
	}
	var parts []string
	for _, p := range slices.Concat(g.Members, g.Voters) {
		parts = append(parts, p.ID)
	}
	return m.Host.Commit(ctx, Change{EnvironmentID: g.EnvironmentID, Message: "High availability of " + g.Name + ": new certificates", Reload: parts,
		Edit: func(tx store.Tx, doc *domain.Document) error {
			db := doc.Resources[g.ResourceID]
			if db == nil || len(db.Volumes) == 0 {
				return errGone
			}
			w, err := m.composerFor(ctx, tx, g, &g.Shape)
			if err != nil {
				return err
			}
			w.k, w.life = k, life
			for _, p := range g.Members {
				if r := doc.Resources[p.ID]; r != nil {
					if err := w.identity(r, p, dataDirOf(&g.Shape, g.ResourceID, p.ID, db.Volumes[0].MountPath)); err != nil {
						return err
					}
				}
			}
			for _, v := range g.Voters {
				if r := doc.Resources[v.ID]; r != nil {
					if err := w.identity(r, v, ""); err != nil {
						return err
					}
				}
			}
			return nil
		},
		After: func(tx store.Tx, done map[string]string) error {
			cur, err := m.idle(ctx, tx, g)
			if err != nil {
				return err
			}
			if cur.Secret, err = m.seal(ctx, tx, cur, k); err != nil {
				return err
			}
			cur.CertsUntil, cur.Renew, cur.CertsTold = time.Now().Add(life).UTC(), false, false
			for _, id := range parts {
				if done[id] == "" && !slices.Contains(cur.Pending, id) {
					cur.Pending = append(cur.Pending, id)
				}
			}
			return put(ctx, tx, cur)
		}})
}

// align gives the other members the limits and the volume size a person gave
// the database. They start anew with them one after the other.
func (m *Manager) align(ctx context.Context, g *Group) error {
	head, err := m.Store.GetRevision(ctx, g.EnvironmentID, 0)
	if err != nil {
		return err
	}
	if len(unlike(head.Document, g)) == 0 {
		return nil
	}
	var ids []string
	return m.Host.Commit(ctx, Change{EnvironmentID: g.EnvironmentID, Message: "High availability of " + g.Name + ": the same limits for every member",
		Edit: func(_ store.Tx, doc *domain.Document) error {
			db := doc.Resources[g.ResourceID]
			if ids = unlike(doc, g); db == nil || len(ids) == 0 {
				return errGone
			}
			var want struct {
				Config obj `json:"config"`
			}
			_ = json.Unmarshal(limits(db.Spec), &want)
			c := obj{}
			for _, k := range limitKeys {
				c[k] = want.Config[k]
			}
			for _, id := range ids {
				patch(doc.Resources[id], obj{"config": c})
				if v, own := doc.Resources[g.member(id).Volume], doc.Resources[db.Volumes[0].Volume]; v != nil && own != nil {
					v.Spec = slices.Clone(own.Spec) // not its size group: that is one of the server's own machine
				}
			}
			return nil
		},
		After: func(tx store.Tx, _ map[string]string) error {
			cur, err := m.idle(ctx, tx, g)
			if err != nil {
				return err
			}
			for _, id := range ids {
				if !slices.Contains(cur.Pending, id) {
					cur.Pending = append(cur.Pending, id)
				}
			}
			return put(ctx, tx, cur)
		}})
}

// unlike are the members whose limits or volume size differ from the database's own.
func unlike(doc *domain.Document, g *Group) (ids []string) {
	db := doc.Resources[g.ResourceID]
	if db == nil || len(db.Volumes) == 0 {
		return nil
	}
	own := doc.Resources[db.Volumes[0].Volume]
	for _, p := range g.Members {
		r, v := doc.Resources[p.ID], doc.Resources[p.Volume]
		if p.ID == g.ResourceID || r == nil {
			continue
		}
		if !same(limits(r.Spec), limits(db.Spec)) || own != nil && v != nil && !same(v.Spec, own.Spec) {
			ids = append(ids, p.ID)
		}
	}
	return ids
}

// roll starts one waiting part anew, only while all the others are well. The
// primary is the last, and hands over first when another one may take its place.
func (m *Manager) roll(ctx context.Context, g *Group, s *sight) error {
	if !s.full(g) {
		return nil
	}
	for _, v := range g.Voters {
		if !s.voters[v.ID] {
			return nil
		}
	}
	last, err := m.Store.LatestDeployments(ctx, g.EnvironmentID)
	if err != nil {
		return err
	}
	for _, p := range slices.Concat(g.Members, g.Voters) {
		if d := last[p.ID]; d == nil || d.State != domain.DeployActive { // its old container still answers while the new one is on its way
			return nil
		}
	}
	at := slices.IndexFunc(g.Pending, func(id string) bool { return id != s.primary })
	if at < 0 {
		if to, _, err := g.target(s, "", s.primary); err == nil && g.Level != Manual {
			if !m.again("hand:"+g.ResourceID, healAgain) { // the group refused, or it is happening
				return nil
			}
			return m.moving(ctx, Request{EnvironmentID: g.EnvironmentID, ResourceID: g.ResourceID}, g, OpSwitch, s.primary, to.ID, false)
		}
		at = 0
	}
	id := g.Pending[at]
	return m.Host.Commit(ctx, Change{EnvironmentID: g.EnvironmentID, Message: "High availability of " + g.Name + ": start " + cmpName(g, id) + " anew", Deploy: []string{id}, After: func(tx store.Tx, _ map[string]string) error {
		cur, err := m.idle(ctx, tx, g)
		if err != nil {
			return err
		}
		cur.Pending = slices.DeleteFunc(cur.Pending, func(x string) bool { return x == id })
		return put(ctx, tx, cur)
	}})
}

// publish sends the state to who looks at it, when it is another one than before.
func (m *Manager) publish(ctx context.Context, resID string) {
	if m.Publish == nil {
		return
	}
	g, err := m.get(ctx, m.Store, resID)
	if err != nil || g == nil {
		return
	}
	st := m.view(ctx, g)
	st.At = time.Time{}
	b, _ := json.Marshal(st)
	h := sum(b)
	m.mu.Lock()
	same := m.sent[resID] == h
	m.sent[resID] = h
	m.mu.Unlock()
	if !same {
		st.At = time.Now().UTC()
		m.Publish(g.EnvironmentID, resID, st)
	}
}

// Stale is why a deployment may not be brought back: it belongs to an older
// shape of a group, or to the time before it. "": it may.
func (m *Manager) Stale(ctx context.Context, d *domain.Deployment) error {
	head, err := m.Store.GetRevision(ctx, d.EnvironmentID, 0)
	if err != nil {
		return err
	}
	r := head.Document.Resources[d.ResourceID]
	was := deploy.ReadSnapshot(d).Resource
	if r == nil || !r.InHA() && (was == nil || !was.InHA()) {
		return nil
	}
	name := domain.EffectiveHostnames(head.Document)[haOf(r, was)]
	return conflict("part_of_group", "An older deployment can't come back here", "It ran with another arrangement of the high-availability group, and next to the one there is now it could make two primaries.",
		"To use other data, restore a backup and swap it in. To change the primary: kild db ha "+name+" --switchover.")
}

func haOf(rs ...*domain.Resource) string {
	for _, r := range rs {
		if r.InHA() {
			return r.HA.Of
		}
	}
	return ""
}

package deploy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/build"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/hostmem"
	"github.com/lu2000luk/kild/core/telemetry/cgroup"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

// press is what the loop knows about this machine's memory.
type press struct {
	read       func() (HostMemory, error) // tests; nil: ReadHostMemory
	late       chan reading               // a reading that takes long; only the loop looks
	stuck      func() uint64              // tests; nil: cgroup.Stuck of this machine
	walk       chan uint64                // how much free swap is useless, when asking for that takes long; only the loop looks
	useless    *uint64                    // the last answer; only the loop looks
	warned     bool
	limited    string        // the service that waits because of its own limit
	hinted     string        // the one whose log says so
	looking    chan struct{} // a look at the services runs until this is closed; only the loop looks
	looked     time.Time     // the last one began; only the loop looks
	owed       bool          // a step is due and waits for that; only the loop looks
	reclaiming atomic.Bool
	pausing    atomic.Bool
	work       sync.WaitGroup

	mu       sync.Mutex
	hs       []HostMemory // of the last minutes, oldest first
	v        hostmem.Verdict
	since    time.Time // the machine is not fine since then
	shortAt  time.Time // it was last short then, and why
	why      string
	enough   uint64 // what a sleep has to free to help
	pace     hostmem.Pace
	ladder   hostmem.Ladder
	list     []pressureCandidate // as the database had them at listed
	listed   time.Time
	seen     HostMemory // the reading with the last look that a backend answered
	part     bool       // another one did not
	box      string     // the sandbox that nobody used for longest, at the last look
	pause    func(context.Context) error
	traffic  map[string]traffic // by deployment
	spares   map[string]spare   // by resource
	refused  map[string]time.Time
	dry      map[string]time.Time // by deployment: it gave no memory back, and is not asked again until then
	reclaims map[string]bool      // container instance: it can take memory back
	uses     map[string]uses      // container instance: what its services used last
	steps    []MemoryStep         // oldest first
}

type reading struct {
	h   HostMemory
	err error
}

type traffic struct {
	bytes uint64
	quiet bool
}

// spare is a service that was put to sleep to make room.
//
// shortcut: forgotten when the server starts again, so the first one after that
// may be one of these. Keep it in the database if that turns out to matter.
type spare struct {
	slept time.Time
	keep  time.Duration
}

// MemoryStep is something Kild did to make room.
type MemoryStep struct {
	At            time.Time `json:"at"`
	Kind          string    `json:"kind" enum:"reclaim,sandbox,sleep,none" doc:"reclaim: took back memory that nobody used. sandbox: paused a sandbox nobody used. sleep: put a service to sleep. none: nothing would have helped, and people were told."`
	Text          string    `json:"text"`
	FreedBytes    uint64    `json:"freedBytes,omitempty"`
	ProjectID     string    `json:"projectId,omitempty"`
	EnvironmentID string    `json:"environmentId,omitempty"`
	ResourceID    string    `json:"resourceId,omitempty"`
}

const keptSteps = 20 // for the page

func (e *Engine) noteStep(s MemoryStep) {
	p := &e.press
	p.mu.Lock()
	defer p.mu.Unlock()
	s.At = time.Now()
	if n := len(p.hs); n > 0 {
		s.At = p.hs[n-1].At
	}
	if n := len(p.steps); n > 0 && s.Kind == "reclaim" && p.steps[n-1].Kind == s.Kind && !p.steps[n-1].At.Before(p.since) { // one of many small ones
		s.FreedBytes += p.steps[n-1].FreedBytes
		p.steps = p.steps[:n-1]
	}
	p.steps = append(p.steps, s)
	p.steps = slices.Delete(p.steps, 0, max(0, len(p.steps)-keptSteps))
}

// triedFirst says what was tried since the machine got short, without names: a
// project's people read it.
func (e *Engine) triedFirst() string {
	p := &e.press
	p.mu.Lock()
	defer p.mu.Unlock()
	var freed uint64
	var did []string
	paused := 0
	for _, s := range p.steps {
		switch {
		case s.At.Before(p.since):
		case s.Kind == "reclaim":
			freed += s.FreedBytes
		case s.Kind == "sandbox":
			paused++
		}
	}
	if freed > 0 {
		did = append(did, "took back "+hostmem.Size(freed)+" of unused memory")
	}
	if paused == 1 {
		did = append(did, "paused an unused sandbox")
	} else if paused > 1 {
		did = append(did, fmt.Sprintf("paused %d unused sandboxes", paused))
	}
	if len(did) == 0 {
		return ""
	}
	return "Kild first " + strings.Join(did, " and ") + ", which was not enough. "
}

// readHost reads the host's memory. On a machine that thrashes even that can
// take long: then the last reading counts again, and the late one when it comes.
func (e *Engine) readHost(ctx context.Context, limit time.Duration) (HostMemory, error) {
	p := &e.press
	if p.late == nil {
		read, ch := p.reader(), make(chan reading, 1)
		p.late = ch
		go func() { h, err := read(); ch <- reading{h, err} }()
	}
	t := time.NewTimer(limit)
	defer t.Stop()
	select {
	case r := <-p.late:
		p.late = nil
		if n := len(p.hs); n > 0 && r.h.At.Before(p.hs[n-1].At) {
			r.h.At = time.Now()
		}
		return r.h, r.err
	case <-t.C:
	case <-ctx.Done():
		return HostMemory{}, ctx.Err()
	}
	if len(p.hs) == 0 {
		return HostMemory{}, fmt.Errorf("the host's memory could not be read within %s", limit)
	}
	h := p.hs[len(p.hs)-1]
	h.At = time.Now()
	return h, nil
}

// useless finds out how much of h's free swap nobody may use. That is asked of
// every cgroup, so only where it matters, and as it was at the last time when it takes longer than limit.
func (e *Engine) useless(h *HostMemory, limit time.Duration) {
	p := &e.press
	if p.walk == nil {
		ask, ch, at := p.stuck, make(chan uint64, 1), *h
		if ask == nil {
			ask = func() uint64 { return cgroup.Stuck(cgroup.Root) }
		}
		var most uint64 // a Kild in a container does not see the cgroups of its services
		p.mu.Lock()
		for _, u := range p.uses {
			most += u.stuck
		}
		p.mu.Unlock()
		p.walk = ch
		go func() { ch <- at.Useless(max(ask(), most)) }()
	}
	t := time.NewTimer(limit)
	defer t.Stop()
	select {
	case n := <-p.walk:
		p.walk, p.useless = nil, &n
	case <-t.C:
	}
	if h.UselessBytes = h.SwapFreeBytes; p.useless != nil { // else nobody knows, and to count on it would be the worse mistake
		h.UselessBytes = *p.useless
	}
}

// checkMemory looks at the host's memory once and does what is due.
func (e *Engine) checkMemory(ctx context.Context) {
	p, every := &e.press, setPressureEvery.Get(e.cfg, config.Instance)
	var h HostMemory
	err := error(nil)
	on := setPressureOn.Get(e.cfg, config.Instance)
	if on {
		h, err = e.readHost(ctx, every)
	}
	if err != nil && !p.warned && ctx.Err() == nil {
		e.log.Info("memory pressure policy off", "why", err)
		p.warned = true
	}
	rules, step := e.pressureRules(), setPressureStep.Get(e.cfg, config.Instance)
	plan := e.ladderPlan(h.TotalBytes)
	if p.useless != nil {
		h.UselessBytes = *p.useless
	}
	p.mu.Lock()
	if !on || err != nil {
		p.hs, p.v, p.since, p.why = nil, hostmem.Verdict{}, time.Time{}, ""
		p.mu.Unlock()
		return
	}
	p.warned = false
	old := h.At.Add(-rules.Window(every) - every)
	p.hs = append(slices.DeleteFunc(p.hs, func(x HostMemory) bool { return x.At.Before(old) }), h)
	p.enough = plan.MinGain
	v := p.decide(rules)
	due := p.pace.Due(h.At, v, step) || p.owed
	if due && h.SwapFreeBytes > 0 && h.AnonBytes > 0 && (v.State != hostmem.Fine || v.Left > 0) {
		p.mu.Unlock()
		e.useless(&h, every/2)
		p.mu.Lock()
		p.hs[len(p.hs)-1] = h
		v = p.decide(rules)
	}
	// A machine that is used well is tight for days: then this looks at its services only when that can lead to something.
	stalls := rules.FullPercent > 0 && h.PressureFull >= rules.FullPercent
	need := due && (v.State == hostmem.Short || v.Left > 0 || v.State == hostmem.Tight && (stalls || h.UsableSwap() > 0 || p.limited != "") ||
		stalls && h.At.Sub(p.looked) >= step)
	if !due {
		p.settle(v, h.At)
	}
	p.mu.Unlock()
	if again := setPressureRefresh.Get(e.cfg, config.Instance); !need && again > 0 && h.At.Sub(p.looked) >= again {
		e.look(ctx, h, v, 0) // for when they do not answer any more
	}
	if !due {
		return
	}
	looked := false
	if need {
		wait := every / 2
		if v.Critical {
			wait = min(wait, time.Second) // what was known last is better than nobody asleep
		}
		looked = e.look(ctx, h, v, wait)
	}
	if p.owed = need && !looked && !v.Act; p.owed {
		p.mu.Lock()
		p.settle(v, h.At)
		p.mu.Unlock()
		return
	}

	p.mu.Lock()
	if need && p.listed.IsZero() { // lookAt says why. Without its services there is nothing to say about this machine
		p.owed = !looked
		p.settle(v, h.At)
		p.mu.Unlock()
		return
	}
	var cs []pressureCandidate
	if need {
		cs = slices.Clone(p.list)
		e.count(cs)
	}
	svcs := p.remember(cs, h.At, plan.Cooldown)
	at := hostmem.AtLimit(svcs, rules)
	switch {
	case at != nil && !p.part: // what a backend that does not answer has may be what waits
		p.limited = at.Name
	case need || !stalls: // else nobody looked, and somebody still waits
		p.limited = ""
	}
	limited := p.limited != ""
	v = p.decide(rules)
	p.settle(v, h.At)
	means := hostmem.Means{At: p.seen.At, Free: p.seen.Free(), Part: p.part, Sandboxes: p.pause != nil && !p.pausing.Load()}
	if setReclaimOn.Get(e.cfg, config.Instance) {
		means.SwapFree = h.UsableSwap()
	}
	do := p.ladder.Next(h.At, v, svcs, means, plan)
	box, pause := p.box, p.pause
	if do.Sandbox {
		p.pause = nil // the next look finds the next one
	}
	p.mu.Unlock()

	if at != nil {
		e.hintLimit(at.ID, cs, v.Room >= v.LineBytes)
	} else if !limited {
		p.hinted = ""
	}
	e.makeRoom(ctx, h.At, v, do, cs, box, pause)
}

// decide is what the readings say. The caller has p.mu.
func (p *press) decide(r hostmem.Rules) hostmem.Verdict {
	return hostmem.Decide(p.hs, p.limited, r)
}

// settle keeps what the readings said for everybody else. The caller has p.mu.
func (p *press) settle(v hostmem.Verdict, at time.Time) {
	switch {
	case v.State == hostmem.Fine:
		p.since = time.Time{}
	case p.since.IsZero():
		p.since = at
	}
	if p.v = v; v.State == hostmem.Short {
		p.shortAt, p.why = time.Now(), v.Reason
	} else {
		p.pause = nil // somebody may use it by the time it is short again
	}
}

func (e *Engine) ladderPlan(total uint64) hostmem.Plan {
	on := config.Instance
	return hostmem.Plan{MinGain: total / 100 * uint64(setPressureGain.Get(e.cfg, on)), Cooldown: setPressureCool.Get(e.cfg, on), Critical: setPressureCoolCritical.Get(e.cfg, on), Outside: setPressureOutside.Get(e.cfg, on), //nolint:gosec // bounded by the range
		Every: max(setPressureStep.Get(e.cfg, on), setPressureEvery.Get(e.cfg, on)),
		Step:  uint64(setReclaimStep.Get(e.cfg, on)), StallLimit: setReclaimStall.Get(e.cfg, on)} //nolint:gosec // bounded by the range
}

func services(cs []pressureCandidate) []hostmem.Service {
	out := make([]hostmem.Service, len(cs))
	for i := range cs {
		out[i] = cs[i].svc
	}
	return out
}

// look starts a look at the services here, unless one runs, and waits for it, for
// limit at most. The database or a backend can hang with the machine: the loop goes
// on reading then, and takes what was found when it is there.
func (e *Engine) look(ctx context.Context, h HostMemory, v hostmem.Verdict, limit time.Duration) bool {
	p := &e.press
	if p.looking != nil {
		select {
		case <-p.looking:
			if p.looking = nil; p.owed {
				return true // it came between two readings
			}
		default:
		}
	}
	if p.looking == nil {
		done := make(chan struct{})
		p.looking, p.looked = done, h.At
		p.work.Go(func() {
			defer close(done)
			e.lookAt(ctx, h, v)
		})
	}
	t := time.NewTimer(limit)
	defer t.Stop()
	select {
	case <-p.looking:
		p.looking = nil
		return true
	case <-t.C:
	case <-ctx.Done():
	}
	return false
}

// lookAt finds out which services run here and what they use, and then, unless
// there is no time for it, who of them gets requests and which sandbox nobody uses.
// The list itself is a minute old at most, or new when one of them may have to sleep.
func (e *Engine) lookAt(ctx context.Context, h HostMemory, v hostmem.Verdict) {
	ctx, cancel := context.WithTimeout(ctx, setPressureStats.Get(e.cfg, config.Instance))
	defer cancel()
	p := &e.press
	p.mu.Lock()
	list, old := p.list, v.State == hostmem.Short || time.Since(p.listed) > time.Minute
	p.mu.Unlock()
	if old {
		now, err := e.servicesHere(ctx)
		if err != nil {
			e.log.Warn("memory pressure: the services on this host could not be listed, so those of the last time count", "err", err)
		} else {
			list = now
			p.mu.Lock()
			p.list, p.listed = now, time.Now()
			p.mu.Unlock()
		}
	}
	if some, all := e.measure(ctx, list); some || all {
		p.mu.Lock()
		p.seen, p.part = h, !all
		p.mu.Unlock()
	}
	if v.Critical {
		return
	}
	e.watchTraffic(ctx, list)
	if v.State == hostmem.Short && IdleSandbox != nil {
		box, pause := IdleSandbox(ctx, setPressureSandbox.Get(e.cfg, config.Instance))
		p.mu.Lock()
		p.box, p.pause = box, pause
		p.mu.Unlock()
	}
}

// watchTraffic notes which services got no requests since the last look.
func (e *Engine) watchTraffic(ctx context.Context, cs []pressureCandidate) {
	nets := map[string]map[string]uint64{}
	now := map[string]traffic{}
	p := &e.press
	for i := range cs {
		c := &cs[i]
		nid := c.snap.Bindings[KindNetwork]
		if nid == "" {
			continue
		}
		if nets[nid] == nil {
			nets[nid] = e.trafficOf(ctx, nid)
		}
		t := traffic{}
		for r := range specOf(c.snap.Resource).Config.replicas() {
			t.bytes += nets[nid][workloadID(c.d.ID, r)]
		}
		was, seen := p.traffic[c.d.ID]
		t.quiet = seen && t.bytes >= was.bytes && t.bytes-was.bytes <= uint64(setSleepNoise.Get(e.cfg, e.chain(c.snap.ProjectID, c.d.EnvironmentID))) //nolint:gosec // bounded by the range
		now[c.d.ID] = t
	}
	p.mu.Lock()
	p.traffic = now
	p.mu.Unlock()
}

// remember adds what the services were like before. One that could not be put to
// sleep is not asked again for retry. The caller has p.mu.
func (p *press) remember(cs []pressureCandidate, now time.Time, retry time.Duration) []hostmem.Service {
	out := services(cs)
	for i := range out {
		s, d := &out[i], cs[i].d
		s.Quiet = p.traffic[d.ID].quiet
		if x, ok := p.spares[d.ResourceID]; ok && d.UpdatedAt.After(x.slept) {
			s.Woke, s.SpareUntil = d.UpdatedAt, d.UpdatedAt.Add(x.keep)
		}
		if at, ok := p.refused[d.ID]; ok && now.Sub(at) < retry {
			s.Class = -1
		}
	}
	return out
}

// makeRoom does what the ladder says. What takes long runs beside the loop,
// which goes on reading.
func (e *Engine) makeRoom(ctx context.Context, now time.Time, v hostmem.Verdict, do hostmem.Do, cs []pressureCandidate, box string, pause func(context.Context) error) {
	p := &e.press
	find := func(id string) *pressureCandidate {
		if i := slices.IndexFunc(cs, func(c pressureCandidate) bool { return c.d.ID == id }); i >= 0 {
			return &cs[i]
		}
		return nil
	}
	if len(do.Reclaim) > 0 && p.reclaiming.CompareAndSwap(false, true) {
		from := make([]*pressureCandidate, 0, len(do.Reclaim))
		for _, id := range do.Reclaim {
			from = append(from, find(id))
		}
		p.work.Go(func() {
			defer p.reclaiming.Store(false)
			e.takeBack(ctx, from, do.Harder)
		})
	}
	if do.Sandbox && p.pausing.CompareAndSwap(false, true) {
		p.work.Go(func() {
			defer p.pausing.Store(false)
			if err := pause(ctx); err != nil {
				e.log.Warn("memory pressure: an unused sandbox could not be paused", "sandbox", box, "err", err)
				return
			}
			e.log.Info("memory pressure: paused a sandbox nobody used", "sandbox", box, "why", v.Reason)
			e.noteStep(MemoryStep{Kind: "sandbox", Text: "Paused the sandbox " + box + ", which nobody used"})
		})
	}
	if do.Sleep != nil {
		c := find(do.Sleep.ID)
		p.work.Go(func() {
			start := time.Now()
			err := e.relieve(ctx, v.Reason, c)
			p.mu.Lock()
			defer p.mu.Unlock()
			now := now.Add(time.Since(start))
			if err != nil {
				if ctx.Err() == nil {
					e.log.Warn("memory pressure: a service could not be put to sleep, so another one is next", "service", c.svc.Name, "why", v.Reason, "err", err)
				}
				if p.refused == nil {
					p.refused = map[string]time.Time{}
				}
				p.refused[c.d.ID] = now
				p.ladder.Failed(c.d.ID)
				return
			}
			p.ladder.Slept(c.d.ID, now)
			p.list = slices.DeleteFunc(slices.Clone(p.list), func(x pressureCandidate) bool { return x.d.ID == c.d.ID })
			p.slept(c.d.ResourceID, now, setPressureSpare.Get(e.cfg, config.Instance), setPressureSpareMax.Get(e.cfg, config.Instance))
		})
	}
	if do.Tell {
		p.mu.Lock()
		slept := slices.ContainsFunc(p.steps, func(s MemoryStep) bool { return s.Kind == "sleep" && !s.At.Before(p.since) })
		p.mu.Unlock()
		p.work.Go(func() { e.tellShort(ctx, v, cs, slept, do.Outside) })
	}
}

// slept remembers who made room, for longer when it was not long ago. The caller has p.mu.
func (p *press) slept(resID string, now time.Time, keep, most time.Duration) {
	if was, ok := p.spares[resID]; ok && now.Sub(was.slept) < most {
		keep = min(was.keep*2, max(keep, most))
	}
	if p.spares == nil {
		p.spares = map[string]spare{}
	}
	for id, x := range p.spares {
		if now.Sub(x.slept) > 2*most {
			delete(p.spares, id)
		}
	}
	p.spares[resID] = spare{slept: now, keep: keep}
}

// givesBack asks a container backend once whether it can take memory back from a workload.
func (e *Engine) givesBack(ctx context.Context, id string, c containerv1connect.ContainerServiceClient) bool {
	p := &e.press
	p.mu.Lock()
	can, known := p.reclaims[id]
	p.mu.Unlock()
	if known {
		return can
	}
	res, err := c.GetCapabilities(ctx, connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
	if err != nil {
		return false
	}
	can = res.Msg.GetCapabilities().GetReclaim()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.reclaims == nil {
		p.reclaims = map[string]bool{}
	}
	p.reclaims[id] = can
	return can
}

// takeBack takes a step of memory from each of these services.
func (e *Engine) takeBack(ctx context.Context, from []*pressureCandidate, hard bool) {
	ctx, cancel := context.WithTimeout(ctx, setPressureStats.Get(e.cfg, config.Instance))
	defer cancel()
	step := uint64(setReclaimStep.Get(e.cfg, config.Instance)) //nolint:gosec // bounded by the range
	if hard {
		step *= uint64(setReclaimLow.Get(e.cfg, config.Instance)) //nolint:gosec // bounded by the range
	}
	var freed uint64
	for _, s := range from {
		n := min(step, s.svc.Gain-min(s.svc.Keep, s.svc.Gain))
		c, err := e.comps.Container(s.container)
		var gave uint64
		for _, h := range s.handles {
			if err != nil || ctx.Err() != nil {
				break
			}
			var res *connect.Response[containerv1.ReclaimResponse]
			if res, err = onServer(c).Reclaim(ctx, connect.NewRequest(&containerv1.ReclaimRequest{Handle: h, Bytes: n / uint64(len(s.handles))})); err == nil {
				gave += res.Msg.Bytes
			}
		}
		freed += gave
		if err != nil || gave == 0 && ctx.Err() == nil { // or it is asked at every step, and the next class never
			e.press.mu.Lock()
			if e.press.dry == nil {
				e.press.dry = map[string]time.Time{}
			}
			e.press.dry[s.d.ID] = time.Now().Add(setPressureCool.Get(e.cfg, config.Instance))
			e.press.mu.Unlock()
		}
		if err != nil && ctx.Err() == nil && connect.CodeOf(err) != connect.CodeNotFound { // it stopped meanwhile
			e.log.Warn("memory pressure: taking back a service's unused memory", "service", s.svc.Name, "err", err)
		}
	}
	if freed > 0 {
		e.noteStep(MemoryStep{Kind: "reclaim", Text: "Took back memory that services did not use", FreedBytes: freed})
	}
}

// hintLimit tells a service that the memory it waits for is its own limit. room: the host has some.
func (e *Engine) hintLimit(id string, cs []pressureCandidate, room bool) {
	p := &e.press
	if p.hinted == id {
		return
	}
	p.hinted = id
	for i := range cs {
		if c := &cs[i]; c.d.ID == id {
			has := ", and the host has room"
			if !room {
				has = ""
			}
			e.logs(c.d.ResourceID, c.d.ID, "system", fmt.Sprintf("Waiting for memory: %s is at its own limit of %s%s. Raise memoryLimit in Settings → Resources, or check for a leak.",
				c.svc.Name, hostmem.Size(c.plan.Limit), has))
		}
	}
}

// containerID is in the cgroup of a program in a container, with every container engine.
var containerID = regexp.MustCompile(`[0-9a-f]{64}`)

// whose says what a program is, by its cgroup.
func whose(x hostmem.Process) string {
	switch id := containerID.FindString(x.Cgroup); {
	case x.PID == os.Getpid():
		return "Kild itself"
	case id != "":
		return fmt.Sprintf("the program %s (process %d), in the container %s,", x.Name, x.PID, id[:12])
	case strings.HasPrefix(x.Cgroup, "/kild/"):
		return fmt.Sprintf("the program %s (process %d), in a build, a sandbox or a component of Kild,", x.Name, x.PID)
	}
	return fmt.Sprintf("the program %s (process %d), which is not one of Kild's services,", x.Name, x.PID)
}

// tellShort tells the people who run this Kild that no sleep would help, and what
// uses the memory. slept: one made room before. outside: what takes it may not sleep.
func (e *Engine) tellShort(ctx context.Context, v hostmem.Verdict, cs []pressureCandidate, slept, outside bool) {
	top := slices.DeleteFunc(slices.Clone(cs), func(c pressureCandidate) bool { return c.guess })
	slices.SortFunc(top, func(a, b pressureCandidate) int { return int(b.svc.Gain>>20) - int(a.svc.Gain>>20) }) //nolint:gosec // MiB fit
	var uses, inside []string
	for i := range top {
		inside = append(inside, top[i].handles...)
		if i < 3 {
			uses = append(uses, fmt.Sprintf("%s %s (%s priority)", top[i].svc.Name, hostmem.Size(top[i].svc.Gain), top[i].plan.Priority))
		}
	}
	if x, ok := hostmem.TopProcess("/proc", func(x hostmem.Process) bool {
		return slices.ContainsFunc(inside, func(s string) bool { return strings.Contains(x.Cgroup, s) })
	}); ok && (len(top) == 0 || x.Bytes > top[0].svc.Gain/2) {
		uses = append([]string{whose(x) + " " + hostmem.Size(x.Bytes)}, uses...)
	}
	no := "No service was put to sleep"
	if slept {
		no = "No other service is put to sleep"
	}
	why := "since none that may sleep would free enough (memory.pressure.min_gain, memory.pressure.order)"
	if outside {
		why = "since what takes the memory may not sleep and would take what that frees too"
	}
	body := fmt.Sprintf("%s. %s, %s. ", strings.ToUpper(v.Reason[:1])+v.Reason[1:], no, why)
	if len(uses) > 0 {
		body += "Most of it is used by: " + strings.Join(uses, ", ") + ". "
	}
	body += "Stop what you do not need, set a memory limit, or give the server more memory or swap. Without that the kernel ends a program soon."
	e.log.Warn("memory pressure: putting a service to sleep would not help", "why", v.Reason, "uses", uses)
	e.noteStep(MemoryStep{Kind: "none", Text: no + ", since that would not help. The admins were told what uses the memory"})
	if PressureNotify != nil {
		PressureNotify(ctx, "", "", "", "The server is short of memory", body)
	}
}

// MemoryRoom is what programs can still get, in its parts.
type MemoryRoom struct {
	Bytes          uint64 `json:"bytes" doc:"availableBytes and zfsBytes, less reservedBytes."`
	AvailableBytes uint64 `json:"availableBytes" doc:"What the kernel can hand out without swapping (MemAvailable)."`
	ZFSBytes       uint64 `json:"zfsBytes" doc:"What ZFS' cache gives back when programs need it."`
	ReservedBytes  uint64 `json:"reservedBytes" doc:"Kept for Kild (memory.reserve.kild_bytes)."`
	LowBytes       uint64 `json:"lowBytes" doc:"Less room than this is little (memory.pressure.available_percent)."`
}

// MemoryState is what Kild makes of the host's memory.
type MemoryState struct {
	State  string       `json:"state" enum:"fine,tight,short" doc:"tight: little room, but nothing waits for it, so nothing sleeps. short: little room, and programs wait or it is about to run out."`
	Reason string       `json:"reason,omitempty" doc:"Why, in words."`
	Room   MemoryRoom   `json:"room"`
	Steps  []MemoryStep `json:"steps" nullable:"false" doc:"What was done to make room since the server started, newest first (the last 20)."`
}

// MemoryState is what the loop found last, or for a server that only just started, what h says.
func (e *Engine) MemoryState(h HostMemory) MemoryState {
	p := &e.press
	p.mu.Lock()
	defer p.mu.Unlock()
	rules, v := e.pressureRules(), p.v
	if v.State == "" {
		v = hostmem.Decide([]HostMemory{h}, "", rules)
	}
	out := MemoryState{State: string(v.State), Reason: v.Reason, Steps: []MemoryStep{},
		Room: MemoryRoom{Bytes: h.Room(rules.Reserve), AvailableBytes: h.AvailableBytes, ZFSBytes: h.Room(0) - h.AvailableBytes, ReservedBytes: rules.Reserve, LowBytes: v.LineBytes}}
	for _, s := range slices.Backward(p.steps) {
		out.Steps = append(out.Steps, s)
	}
	return out
}

// memoryShort says why the host is short of memory, "" when it is not. It is for
// as long as a step has to show after it was, so that builds do not start in between.
func (e *Engine) memoryShort() string {
	p := &e.press
	p.mu.Lock()
	v, why, at := p.v, p.why, p.shortAt
	p.mu.Unlock()
	if v.State == "" && setPressureOn.Get(e.cfg, config.Instance) { // the server only just started
		if h, err := p.reader()(); err == nil {
			v = hostmem.Decide([]HostMemory{h}, "", e.pressureRules())
		}
	}
	switch {
	case v.State == hostmem.Short:
		return v.Reason
	case why != "" && time.Since(at) < setPressureStep.Get(e.cfg, config.Instance):
		return why
	}
	return ""
}

func (p *press) reader() func() (HostMemory, error) {
	if p.read != nil {
		return p.read
	}
	return ReadHostMemory
}

// WaitForMemory waits while the host is short of memory, at most
// memory.pressure.build_wait. say hears once that and why it waits.
func (e *Engine) WaitForMemory(ctx context.Context, say func(string)) (waited bool, err error) {
	most := setPressureBuilds.Get(e.cfg, config.Instance)
	for end := time.Now().Add(most); time.Now().Before(end); {
		why := e.memoryShort()
		if why == "" {
			return waited, nil
		}
		if !waited {
			waited = true
			say(fmt.Sprintf("Waiting for memory on the server: %s. It starts when there is room, and in %s at the latest (memory.pressure.build_wait)", why, most))
		}
		if !sleep(ctx, min(time.Second, time.Until(end))) {
			return waited, ctx.Err()
		}
	}
	return waited, nil
}

// waitToBuild is WaitForMemory for a build that got this place on this server.
// Its time stands still, and its page says why. One without a page does not
// wait: somebody sits in front of it.
func (e *Engine) waitToBuild(ctx context.Context, in build.IsolatedBuild, here build.Place) error {
	if in.At == nil {
		return nil
	}
	waited, err := e.WaitForMemory(ctx, func(why string) {
		in.Log(why)
		p := here
		p.Wait = why
		in.At(p)
	})
	if waited && err == nil {
		in.At(here)
	}
	if errors.Is(err, context.Canceled) {
		return context.Cause(ctx)
	}
	return err
}

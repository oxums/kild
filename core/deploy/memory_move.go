package deploy

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/hostmem"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// The memory of a service that is paused while it sleeps (pauseWhenSleeping, frozen.go) goes
// to swap by itself, in a moment when the machine has little else to do (D467).
//
// Each machine's loop does a small step at a time, looks at the disk again, and goes on only
// while that is quiet (hostmem.Busy). What a wake, a stop or a deployment needs comes first:
// it ends a step at once (endMoves), and never waits for one. When the machine is short of
// memory this file does nothing, since the ladder takes from paused services first then,
// quiet or not (hostmem.Ladder).

var (
	setMoveAfter = config.NewDuration("memory.paused.after", 10*time.Minute, memGroup, config.UnitOf("ms"), config.Range(0, 365*24*3_600_000),
		config.Desc("Move out a paused service's memory", "A sleeping service that has been paused for this long gives its memory to swap, in a quiet moment, and gets it back when it wakes. Its first answer then takes a second or two instead of milliseconds. Needs swap on an SSD or compressed memory (zram). Services with Swap off or critical memory priority keep theirs. 0: never."))
	setMovePays = config.NewDuration("memory.paused.pays_after", 30*time.Minute, memGroup, config.IsAdvanced(), config.UnitOf("ms"), config.Range(0, 7*24*3_600_000),
		config.Desc("Worth moving out", "Only when the service is likely to stay paused for this much longer, by how long its last pauses were."))
	setMoveRate = config.NewInt("memory.paused.rate", 16<<20, memGroup, config.IsAdvanced(), config.UnitOf("bytes"), config.Range(1<<20, 4<<30),
		config.Desc("Move out at most", "About how much a second goes to swap, in small pieces, so that others on the same disk hardly feel it. After each memory.reclaim.step Kild looks whether the disk is still quiet."))
	setMoveDay = config.NewInt("memory.paused.max_per_day", 20<<30, memGroup, config.IsAdvanced(), config.UnitOf("bytes"), config.Range(0, 1<<50),
		config.Desc("Move out at most in a day", "For each machine, since writing wears an SSD. Compressed memory (zram) does not count. 0: no limit."))
	setMoveKeep = config.NewInt("memory.paused.keep_percent", 25, memGroup, config.IsAdvanced(), config.UnitOf("%"), config.Range(0, 100),
		config.Desc("Swap kept for running services", "Paused services leave this share of a machine's swap free."))
	setMoveBack = config.NewInt("memory.paused.read_ahead", 1<<30, memGroup, config.IsAdvanced(), config.UnitOf("bytes"), config.Range(0, 1<<40),
		config.Desc("Read back when it wakes", "How much of its memory is read back at once when a paused service wakes, if the machine has the room. That is far faster than one page after another. What is beyond it comes back as it is used. 0: all of it does."))
	setMoveReturn = config.NewInt("memory.paused.return_rate", 16<<20, memGroup, config.IsAdvanced(), config.UnitOf("bytes"), config.Range(1<<20, 4<<30),
		config.Desc("Comes back at least", "How much a second a program gets back from swap on a slow disk, one page after another. A service that wakes or stops with memory in swap may take that much longer before it is started anew or killed."))
	setQuietFor = config.NewDuration("memory.quiet.for", time.Minute, memGroup, config.IsAdvanced(), config.UnitOf("ms"), config.Range(10_000, 3_600_000),
		config.Desc("Quiet for", "How long the disk and the processor have to be no busier than usual before work that can wait begins."))
	setQuietLearn = config.NewDuration("memory.quiet.learn", 3*time.Hour, memGroup, config.IsAdvanced(), config.UnitOf("ms"), config.Range(0, 7*24*3_600_000),
		config.Desc("Learn what is usual", "How long Kild watches a machine, after it or Kild started, before it knows what is usual there."))
	setQuietMemory = config.NewDuration("memory.quiet.remember", 7*24*time.Hour, memGroup, config.IsAdvanced(), config.UnitOf("ms"), config.Range(3_600_000, 30*24*3_600_000),
		config.Desc("Usual of the last", "What is usual is the middle of all minutes of this time, so a part of the day that is always busy stays a busy one."))
	setQuietMargin = config.NewFloat("memory.quiet.margin_percent", 2, memGroup, config.IsAdvanced(), config.UnitOf("%"), config.Range(0, 100),
		config.Desc("Still quiet", "This much over the usual is quiet too, for a machine where every minute is like the last."))
	setQuietMax = config.NewFloat("memory.quiet.max_busy_percent", 40, memGroup, config.IsAdvanced(), config.UnitOf("%"), config.Range(0, 100),
		config.Desc("Never quiet above", "When something waited for the disk or the processor for more than this share of the time, it is no quiet moment, however usual that is."))
)

func (e *Engine) quietRules() hostmem.QuietRules {
	on := config.Instance
	least := 2 * setPressureEvery.Get(e.cfg, on) // or no reading would count
	return hostmem.QuietRules{For: max(setQuietFor.Get(e.cfg, on), least), Learn: setQuietLearn.Get(e.cfg, on), Memory: setQuietMemory.Get(e.cfg, on), Margin: setQuietMargin.Get(e.cfg, on), Max: setQuietMax.Get(e.cfg, on)}
}

// movesOut is what a machine's loop knows about moving memory out. The mutex of press guards all of it.
//
// shortcut: forgotten when Kild starts again, the daily amount too. Kild then has to learn what
// is usual first (memory.quiet.learn), so that is a few times the amount in a day at most.
type movesOut struct {
	disk, cpu hostmem.Busy
	running   bool // a step
	own       bool // Kild wrote to swap since the last reading, here or in takeBack
	state     string
	why       string
	day       time.Time            // when the daily amount began to count
	out       uint64               // what went since then
	told      map[string]time.Time // deployment → the pause its log tells about
}

// What PausedMemory.State says.
const (
	moveOff      = "off"
	moveDone     = "done"
	moveWaiting  = "waiting"
	moveLearning = "learning"
	moveBusy     = "busy"
	moveMoving   = "moving"
)

// moveStep is a step that is under way.
type moveStep struct {
	dep, node string
	end       context.CancelFunc
}

// startMove notes a step, unless the deployment wakes up or is about to be stopped or changed.
func (s *sleepState) startMove(m *moveStep) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, frozen := s.frozen[m.dep]; !frozen || s.waking[m.dep] != nil || s.hurried[m.dep] > 0 {
		return false
	}
	if s.moves == nil {
		s.moves = map[*moveStep]bool{}
	}
	s.moves[m] = true
	return true
}

func (s *sleepState) doneMove(m *moveStep) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.moves, m)
}

// endStepsLocked ends the steps that take memory from a deployment. It waits for nothing. The caller has the mutex.
func (s *sleepState) endStepsLocked(depID string) {
	for m := range s.moves {
		if m.dep == depID {
			m.end()
		}
	}
}

// endMoves ends the steps that take memory from a deployment that wakes up, and from others on its
// machines, since it needs the disk. It waits for nothing.
func (e *Engine) endMoves(depID string) {
	e.sleep.mu.Lock()
	var on []*moveStep
	for m := range e.sleep.moves {
		on = append(on, m)
	}
	e.sleep.mu.Unlock()
	for _, m := range on {
		if m.dep == depID || e.runsAt(depID, m.node) {
			m.end()
		}
	}
}

// wakesOn says whether a service on this machine wakes up now.
func (e *Engine) wakesOn(node string) bool {
	e.sleep.mu.Lock()
	var ids []string
	for id := range e.sleep.waking {
		ids = append(ids, id)
	}
	e.sleep.mu.Unlock()
	return slices.ContainsFunc(ids, func(id string) bool { return e.runsAt(id, node) })
}

const keptNaps = 5

// woke notes how long a pause was. The caller has the mutex.
//
// shortcut: never forgotten for a service that is deleted, five numbers each, until Kild starts again.
func (s *sleepState) woke(f FrozenService) {
	if s.naps == nil {
		s.naps = map[string][]time.Duration{}
	}
	who := inEnv(f.EnvironmentID, f.ResourceID)
	n := append(s.naps[who], time.Since(f.Since))
	s.naps[who] = n[max(0, len(n)-keptNaps):]
}

// noteBusy takes a reading, and moves some memory out if this is the moment for it. Only the loop calls it.
func (e *Engine) noteBusy(ctx context.Context, p *press, h HostMemory) {
	rules := e.quietRules()
	p.mu.Lock()
	own := p.move.own
	p.move.own = p.move.running || p.reclaiming.Load() // the next reading has the end of it in it
	if h.Waits.KnowsDisk {
		p.move.disk.Add(h.At, h.Waits.Disk, own, rules)
	}
	if h.Waits.KnowsCPU {
		p.move.cpu.Add(h.At, h.Waits.CPU, own, rules)
	}
	p.mu.Unlock()
	if own { // this reading says nothing about the others
		return
	}
	wakes := e.wakesOn(p.node)
	frozen := e.FrozenServices()
	by := e.SwapBy(p.node)
	p.mu.Lock()
	c, w, n := e.nextMove(p, h, rules, by, frozen, wakes)
	if c == nil {
		p.mu.Unlock()
		return
	}
	p.move.running, p.move.own = true, true
	p.mu.Unlock()
	p.work.Go(func() {
		e.moveOut(ctx, p, c, w, n)
		p.mu.Lock()
		p.move.running = false
		p.mu.Unlock()
	})
}

// nextMove picks whose memory goes next and how much of it, and notes why if none does. The caller has the mutex of p.
func (e *Engine) nextMove(p *press, h HostMemory, rules hostmem.QuietRules, by string, frozen []FrozenService, wakes bool) (*pressureCandidate, workloadUse, uint64) {
	on, m := config.Instance, &p.move
	none := func(state, why string) (*pressureCandidate, workloadUse, uint64) {
		m.state, m.why = state, why
		return nil, workloadUse{}, 0
	}
	disk, slow := p.swapOn()
	after := setMoveAfter.Get(e.cfg, on)
	switch {
	case after == 0:
		return none(moveOff, "Paused services keep their memory (memory.paused.after is 0)")
	case h.SwapTotalBytes == 0:
		return none(moveOff, "This machine has no swap")
	case len(p.of.Areas) == 0:
		return none(moveWaiting, "Kild has not looked at the swap of this machine yet")
	case by == SwapSystem:
		return none(moveOff, "The system manages swap here")
	case slow:
		return none(moveOff, "Swap here is on a slow disk, from which a service would take too long to wake")
	case disk && !h.Waits.KnowsDisk && m.disk.Known() || !disk && !h.Waits.KnowsCPU && m.cpu.Known():
		return none(moveWaiting, "This machine was too slow to say how busy it is")
	case disk && !h.Waits.KnowsDisk:
		return none(moveOff, "Kild cannot see how busy the disk is that swap is on")
	case !disk && !h.Waits.KnowsCPU:
		return none(moveOff, "Kild cannot see how busy the processor is (the kernel has no pressure stall information)")
	}
	now := h.At
	var c *pressureCandidate
	var w workloadUse
	later, dry, silent := false, false, false
	for _, f := range frozen { // the longest paused first
		i := slices.IndexFunc(p.list, func(c pressureCandidate) bool { return c.d.ID == f.DeploymentID })
		if i < 0 {
			continue
		}
		u := p.uses[p.list[i].container]
		if e.staysIn(&p.list[i].plan, u.can.GetSwapLimit()) {
			continue
		}
		if now.Before(p.dry[f.DeploymentID]) {
			dry = true
			continue
		}
		silent = silent || u.old || u.of == nil
		j := slices.IndexFunc(u.of[f.DeploymentID], func(w workloadUse) bool { return w.gives && min(own(w.WorkloadStats), w.left()) >= 1<<20 })
		if u.old || j < 0 {
			continue
		}
		if at := now.Sub(f.Since); at < after || !hostmem.PaysOff(e.naps(f), at, setMovePays.Get(e.cfg, on)) {
			later = true
			continue
		}
		c, w = &p.list[i], u.of[f.DeploymentID][j]
		break
	}
	switch {
	case c == nil && later:
		return none(moveWaiting, "They have not been paused for long enough")
	case c == nil && silent:
		return none(moveWaiting, "Their container component did not say what they use")
	case c == nil && dry:
		return none(moveWaiting, "The system gave no more of their memory when it was asked. Kild asks again in a while")
	case c == nil:
		return none(moveDone, "")
	}
	learn := time.Duration(0)
	if disk {
		learn = m.disk.Learning(rules)
	}
	if h.Waits.KnowsCPU {
		learn = max(learn, m.cpu.Learning(rules))
	}
	if learn > 0 {
		return none(moveLearning, "Kild is learning how busy this machine usually is, for "+shortDur(learn.Round(time.Minute))+" more")
	}
	if yes, now, usual := m.disk.Quiet(rules); disk && !yes {
		return none(moveBusy, notQuiet("disk", now, usual, rules))
	}
	if yes, now, usual := m.cpu.Quiet(rules); h.Waits.KnowsCPU && !yes {
		return none(moveBusy, notQuiet("processor", now, usual, rules))
	}
	if now.Sub(m.day) >= 24*time.Hour {
		m.day, m.out = now, 0
	}
	n := min(uint64(setReclaimStep.Get(e.cfg, on)), own(w.WorkloadStats), w.left())                          //nolint:gosec // bounded by the range
	keep, most := h.SwapTotalBytes/100*uint64(setMoveKeep.Get(e.cfg, on)), uint64(setMoveDay.Get(e.cfg, on)) //nolint:gosec // bounded by the range
	switch {
	case wakes:
		return none(moveBusy, "A service is waking up")
	case p.v.State != "" && p.v.State != hostmem.Fine:
		return none(moveBusy, "The machine has little memory left, so Kild makes room in other steps")
	case h.SwapFreeBytes < keep+n:
		return none(moveWaiting, "The rest of the swap is kept for running services (memory.paused.keep_percent)")
	case disk && most > 0 && m.out+n > most:
		return none(moveWaiting, hostmem.Size(m.out)+" went to swap within a day, which is the most (memory.paused.max_per_day)")
	}
	if disk {
		m.out += n // what it did not give is small, and comes again
	}
	m.state, m.why = moveMoving, ""
	return c, w, n
}

func (e *Engine) naps(f FrozenService) []time.Duration {
	e.sleep.mu.Lock()
	defer e.sleep.mu.Unlock()
	return slices.Clone(e.sleep.naps[inEnv(f.EnvironmentID, f.ResourceID)])
}

// whilePaused lets f take memory from a deployment that is paused. A wake on that machine, a stop or a
// change of it ends f's context at once, and waits for nothing. false: one of them came first.
func (e *Engine) whilePaused(ctx context.Context, depID, node string, f func(context.Context)) bool {
	ctx, end := context.WithCancel(ctx)
	defer end()
	m := &moveStep{dep: depID, node: node, end: end}
	if !e.sleep.startMove(m) {
		return false
	}
	defer e.sleep.doneMove(m)
	if e.wakesOn(node) { // since somebody looked. One that begins from here on finds this step, and ends it
		return false
	}
	f(ctx)
	return true
}

// moveOut moves n bytes of a paused replica's memory to swap.
func (e *Engine) moveOut(ctx context.Context, p *press, c *pressureCandidate, w workloadUse, n uint64) {
	rate := uint64(setMoveRate.Get(e.cfg, config.Instance)) //nolint:gosec // bounded by the range
	ctx, cancel := context.WithTimeout(ctx, 2*lasts(n, rate)+setPressureStats.Get(e.cfg, config.Instance))
	defer cancel()
	var gave uint64
	e.whilePaused(ctx, c.d.ID, p.node, func(ctx context.Context) {
		b, err := e.backendOn(p.node, c.container)
		if err == nil {
			var res *connect.Response[containerv1.ReclaimResponse]
			if res, err = b.Reclaim(ctx, connect.NewRequest(&containerv1.ReclaimRequest{Handle: w.Handle, Bytes: n, BytesPerSecond: rate})); err == nil {
				gave = res.Msg.Bytes
			}
		}
		if ctx.Err() != nil {
			return // somebody needs it, or the disk. How much went is known at the next look
		}
		if err != nil && connect.CodeOf(err) != connect.CodeNotFound { // it stopped meanwhile
			e.log.Warn("the memory of a paused service could not be moved to swap (tried again later)", "node", nodeName(p.node), "service", c.svc.Name, "err", err)
		}
		if gave == 0 {
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.dry == nil {
				p.dry = map[string]time.Time{}
			}
			p.dry[c.d.ID] = time.Now().Add(setMoveAfter.Get(e.cfg, config.Instance))
		}
	})
	if gave == 0 {
		return
	}
	p.mu.Lock()
	for _, x := range p.uses[c.container].of[c.d.ID] {
		if x.Handle == w.Handle { // until the next look
			x.SwapBytes += gave
			if x.MemoryAnonBytes != nil {
				*x.MemoryAnonBytes -= min(gave, *x.MemoryAnonBytes)
			}
		}
	}
	first := !p.move.told[c.d.ID].Equal(c.d.UpdatedAt)
	maps.DeleteFunc(p.move.told, func(id string, _ time.Time) bool { return !e.sleep.isFrozen(id) })
	if p.move.told == nil {
		p.move.told = map[string]time.Time{}
	}
	p.move.told[c.d.ID] = c.d.UpdatedAt
	p.mu.Unlock()
	if first {
		e.logs(c.d.ResourceID, c.d.ID, "system", "Its memory goes to swap while it is paused, since the machine has little else to do. It comes back when the service wakes")
	}
}

// lasts is how long n bytes take at so many a second.
func lasts(n, perSecond uint64) time.Duration {
	return time.Duration(float64(n) / float64(max(perSecond, 1)) * float64(time.Second))
}

// inSwapOf is how much of a deployment's memory is in swap on its machines, as of the last look.
// Where none has found it yet, as right after a start of Kild, its backend is asked.
func (e *Engine) inSwapOf(ctx context.Context, depID, binding string) (n uint64) {
	ctx, cancel := context.WithTimeout(ctx, setPressureStats.Get(e.cfg, config.Instance))
	defer cancel()
	for _, node := range append([]string{""}, e.nodesNow()...) {
		if !e.runsAt(depID, node) {
			continue
		}
		p := e.pressOf(node)
		p.mu.Lock()
		known := len(p.uses[binding].of[depID]) > 0
		for _, w := range p.uses[binding].of[depID] {
			n += w.SwapBytes
		}
		p.mu.Unlock()
		if known {
			continue
		}
		u, err := e.usesOn(ctx, p, binding)
		if err != nil {
			e.log.Info("how much of a paused service's memory is in swap is not known, so it gets no longer than usual", "node", nodeName(p.node), "deployment", depID, "err", err)
		}
		for _, w := range u.of[depID] {
			n += w.SwapBytes
		}
	}
	return n
}

// comesBack is how long a program may need until it has n bytes back from swap.
func (e *Engine) comesBack(n uint64) time.Duration {
	return lasts(n, uint64(setMoveReturn.Get(e.cfg, config.Instance))) //nolint:gosec // bounded by the range
}

// staysIn says whether a service's memory is not to go to swap, whatever its backend would do: its Swap is
// off, or an amount that the backend cannot hold it to, or its priority gives it none.
func (e *Engine) staysIn(plan *memoryPlan, can *containerv1.SwapLimit) bool {
	if plan.Swap.Own {
		return plan.Swap.Bytes == 0 || cannotLimit(can, plan)
	}
	return setSwapPercent[plan.Priority].Get(e.cfg, config.Instance) == 0
}

// swapOn says whether the swap of a machine is on a disk, and whether on a slow one. The caller has the mutex.
func (p *press) swapOn() (disk, slow bool) {
	for _, a := range p.of.Areas {
		disk = disk || a.Speed != "memory"
		slow = slow || a.Speed == "slow"
	}
	return disk, slow
}

// notQuiet says in words why this is no quiet moment.
func notQuiet(what string, now, usual float64, r hostmem.QuietRules) string {
	switch {
	case now > r.Max:
		return fmt.Sprintf("The %s is busy for %.0f%% of the time, and above %.0f%% is never quiet (memory.quiet.max_busy_percent)", what, now, r.Max)
	case now > usual+r.Margin:
		return fmt.Sprintf("The %s is busier than usual (%.0f%%, usually %.0f%%)", what, now, usual)
	}
	return "The " + what + " has not been quiet for " + shortDur(r.For) + " yet"
}

// PausedMemory is where the memory of a machine's paused services is.
type PausedMemory struct {
	Services    int    `json:"services" doc:"How many sleep here and are only paused (pauseWhenSleeping)."`
	MemoryBytes uint64 `json:"memoryBytes" doc:"What they still hold in memory."`
	SwapBytes   uint64 `json:"swapBytes" doc:"What of theirs moved to swap."`
	State       string `json:"state" enum:"off,done,waiting,learning,busy,moving" doc:"off: nothing moves out here. done: there is nothing more to move. waiting: not yet. learning: Kild does not know yet how busy this machine usually is. busy: the machine has more to do than usual. moving: it goes out now."`
	Why         string `json:"why,omitempty" doc:"The reason for that, in words."`
}

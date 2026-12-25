package peers

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/monitors/checks"
	"github.com/lu2000luk/kild/core/monitors/probe"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

// see takes one answer (problem nil: it is there) and says which event it makes.
func (p *Peer) see(now time.Time, version string, problem error, downAfter time.Duration) (event string, changed bool) {
	up := problem == nil
	st := &p.State
	if !st.Known || st.Up != up {
		st.Known, st.Up, st.Since, changed = true, up, now, true
		if p.Watch {
			p.History = append(p.History, Change{At: now, Up: up})
		}
	}
	if up {
		changed = changed || st.Code != "" || p.Version != version
		st.Code, st.Problem, p.Version = "", "", version
		if st.Down {
			st.Down, changed, event = false, true, "peer.up"
		}
	} else {
		code := codeOf(problem)
		changed = changed || st.Code != code
		st.Code, st.Problem = code, problem.Error()
		if p.Watch && !st.Down && now.Sub(st.Since) >= downAfter {
			st.Down, changed, event = true, true, "peer.down"
		}
	}
	// The last one before the kept day says how that day began.
	if i := slices.IndexFunc(p.History, func(c Change) bool { return now.Sub(c.At) < historyKept }); i > 1 {
		p.History = p.History[i-1:]
	}
	if n := len(p.History); n > 500 { // it comes and goes all day
		p.History = p.History[n-500:]
	}
	return event, changed
}

// Check asks a peer now and keeps what it saw.
func (s *Service) Check(ctx context.Context, id string) (*Peer, error) {
	if err := s.off(); err != nil {
		return nil, err
	}
	p, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	p, event, err := s.look(ctx, p)
	if err == nil && event != "" {
		s.tell(ctx, p, event, false)
	}
	return p, err
}

func (s *Service) look(ctx context.Context, p *Peer) (*Peer, string, error) {
	start := time.Now()
	version := ""
	h, problem := s.is(ctx, p.URL, p.InstanceID)
	if ctx.Err() != nil { // we are the ones who left
		return p, "", ctx.Err()
	}
	if h != nil {
		version = h.Version
	}
	if problem != nil && codeOf(problem) == "too_old" { // it was rolled back, but it is there
		problem = nil
	}
	now := s.Now().UTC()
	s.mu.Lock()
	s.seen[p.ID] = Seen{At: now, Ms: time.Since(start).Milliseconds()}
	s.mu.Unlock()
	downAfter := setDownAfter.Get(s.cfg, config.Instance)
	if _, changed := clone(p).see(now, version, problem, downAfter); !changed {
		return p, "", nil // nothing new, nothing written
	}
	event := ""
	out, err := s.change(ctx, p.ID, func(p *Peer) error {
		event, _ = p.see(now, version, problem, downAfter)
		return nil
	})
	return out, event, err
}

func clone(p *Peer) *Peer {
	c := *p
	c.History = slices.Clone(p.History)
	return &c
}

func (s *Service) tell(ctx context.Context, p *Peer, event string, allSilent bool) {
	if s.Notify == nil {
		return
	}
	here := s.Name()
	n := notify.Notification{Event: event, Link: "/settings/instances?open=" + p.ID, Fields: map[string]string{"Instance": p.Name, "Address": p.URL, "Seen from": here}}
	switch event {
	case "peer.down":
		n.Severity, n.Title = notify.Critical, p.Name+" does not answer"
		n.Body = fmt.Sprintf("Seen from %s, %s has been silent since %s. %s\nThis is the view from here: it may still answer others.", here, p.URL, p.State.Since.Format("2006-01-02 15:04 MST"), p.State.Problem)
		if allSilent {
			n.Body += "\nEvery instance watched from here went silent, so the network of this server is the likelier cause."
		}
		n.DedupKey = event + ":" + p.ID + ":" + p.State.Since.Format(time.RFC3339)
	case "peer.up":
		n.Severity, n.Title = notify.Info, p.Name+" answers again"
		n.Body = fmt.Sprintf("%s answers %s again, with Kild %s.", p.URL, here, p.Version)
		n.DedupKey = event + ":" + p.ID + ":" + p.State.Since.Format(time.RFC3339)
	case "peer.update_available":
		n.Severity, n.Title = notify.Info, p.Name+" can be updated to Kild "+p.Told
		n.Body = fmt.Sprintf("%s runs Kild %s. Choose Update on its card, or run: kild peers update %s", p.URL, p.Version, p.URL)
		n.DedupKey = event + ":" + p.ID + ":" + p.Told
	}
	if err := s.Notify.Send(ctx, n); err != nil {
		s.log.Warn("telling about another instance", "peer", p.ID, "event", event, "err", err)
	}
}

// SetWatch turns watching on or off.
func (s *Service) SetWatch(ctx context.Context, id string, on bool) (*Peer, error) {
	if err := s.off(); err != nil {
		return nil, err
	}
	p, err := s.change(ctx, id, func(p *Peer) error {
		if p.Watch == on {
			return nil
		}
		p.Watch, p.History, p.State.Down = on, []Change{}, false
		if on && p.State.Known {
			p.State.Since = s.Now().UTC() // silent since it is watched, not since somebody last looked
			p.History = []Change{{At: p.State.Since, Up: p.State.Up}}
		}
		return nil
	})
	s.poke()
	return p, err
}

// running is the context background work lives in.
func (s *Service) running() context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.base
}

// Start watches until ctx ends.
func (s *Service) Start(ctx context.Context) {
	s.mu.Lock()
	s.base = ctx
	s.mu.Unlock()
	var swept time.Time
	for {
		if SetEnabled.Get(s.cfg, config.Instance) {
			s.WatchOnce(ctx)
			if time.Since(swept) > time.Hour {
				swept = time.Now()
				s.sweep(ctx)
			}
		} else {
			s.reconcile(ctx, nil)
		}
		t := time.NewTimer(setWatchEvery.Get(s.cfg, config.Instance))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-s.wake:
			t.Stop()
		case <-t.C:
		}
	}
}

// WatchOnce asks every watched peer, a few at a time, and tells people what changed.
func (s *Service) WatchOnce(ctx context.Context) {
	all, err := s.List(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.log.Warn("reading the list of instances", "err", err)
		}
		return
	}
	watched := slices.DeleteFunc(all, func(p *Peer) bool { return !p.Watch })
	s.reconcile(ctx, watched)
	events := make([]string, len(watched))
	sem := make(chan struct{}, setWatchParallel.Get(s.cfg, config.Instance))
	var wg sync.WaitGroup
	for i, p := range watched {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			got, event, err := s.look(ctx, p)
			if err != nil {
				if ctx.Err() == nil && codeOf(err) != "not_found" {
					s.log.Warn("watching another instance", "peer", p.ID, "err", err)
				}
				return
			}
			watched[i], events[i] = got, event
		})
	}
	wg.Wait()
	allSilent := len(watched) > 1 && !slices.ContainsFunc(watched, func(p *Peer) bool { return p.State.Up })
	for i, p := range watched {
		if events[i] != "" { // it is written down as told, so also while the server stops
			s.tell(context.WithoutCancel(ctx), p, events[i], allSilent)
		}
		if ctx.Err() != nil || s.Newest == nil || !p.State.Up {
			continue
		}
		if v, ok := s.Newest(p.Version); ok && v != p.Told {
			if q, err := s.change(ctx, p.ID, func(p *Peer) error { p.Told = v; return nil }); err == nil {
				s.tell(ctx, q, "peer.update_available", false)
			}
		}
	}
}

// ---- its uptime checks, run from here ----

// Probe is a project of the peer whose uptime checks also run on this server, with
// a probe token made over there (Monitors, Probes). That token can only read the
// checks and post results, so this needs no wider access.
type Probe struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Checks  int    `json:"checks" doc:"How many run from here."`
	Skipped int    `json:"skipped,omitempty" doc:"How many do not: DNS checks without a resolver, checks that send data, and what is over peers.probe.max_checks."`
	Problem string `json:"problem,omitempty" doc:"Why it stopped, and what to do."`
	Token   string `json:"token,omitempty" doc:"Never answered."`
}

type runner struct {
	stop  context.CancelFunc
	token string
}

// AddProbe runs the checks a probe token stands for, and watches the peer.
func (s *Service) AddProbe(ctx context.Context, id, token string) (*Peer, error) {
	if err := s.off(); err != nil {
		return nil, err
	}
	token = strings.TrimSpace(token)
	rest, ok := strings.CutPrefix(token, "kpr_")
	pid, _, ok2 := strings.Cut(rest, ".")
	if !ok || !ok2 || pid == "" || len(token) > 200 || strings.ContainsAny(token, " \r\n\t") {
		return nil, fail(422, "bad_probe_token", "This is not a probe token", "Probe tokens begin with kpr_. Create a probe over there (Monitors, Probes) and copy the token it shows once.")
	}
	p, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := s.is(ctx, p.URL, p.InstanceID); err != nil {
		return nil, err
	}
	var plan probe.Plan
	if err := s.ask(ctx, p.URL, question{method: http.MethodGet, path: probe.PathChecks, header: map[string]string{probe.TokenHeader: token}, out: &plan}); err != nil {
		if codeOf(err) == signedOut {
			return nil, fail(422, "bad_probe_token", "That probe token does not work", "%s refused it: the probe was deleted or got a new token. Create a probe over there (Monitors, Probes) and copy its token.", p.URL)
		}
		return nil, err
	}
	skipped := s.trim(&plan)
	sealed, err := s.seal(ctx, "peer.probe:"+id+":"+pid, token)
	if err != nil {
		return nil, err
	}
	most := setProbes.Get(s.cfg, config.Instance)
	pr := Probe{ID: clean(pid, 60), Name: clean(plan.ProbeName, 60), Checks: len(plan.Checks), Skipped: skipped, Token: sealed}
	out, err := s.change(ctx, id, func(p *Peer) error {
		p.Probes = slices.DeleteFunc(p.Probes, func(o Probe) bool { return o.ID == pr.ID })
		if len(p.Probes) >= most {
			return fail(422, "too_many", "Too many projects", "This server runs the checks of at most %d projects of one instance. Stop one first, or raise peers.probe.max_projects in Settings.", most)
		}
		p.Probes = append(p.Probes, pr)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !out.Watch {
		out, err = s.SetWatch(ctx, id, true)
	}
	s.poke()
	return out, err
}

// RemoveProbe stops running a project's checks. The probe over there stays until somebody deletes it.
func (s *Service) RemoveProbe(ctx context.Context, id, probeID string) (*Peer, error) {
	p, err := s.change(ctx, id, func(p *Peer) error {
		n := len(p.Probes)
		if p.Probes = slices.DeleteFunc(p.Probes, func(o Probe) bool { return o.ID == probeID }); len(p.Probes) == n {
			return fail(404, "not_found", "Not running here", "%s is not among the checks this server runs for %s; it may have been removed already.", clean(probeID, 60), p.Name)
		}
		return nil
	})
	s.poke()
	return p, err
}

// trim cuts a plan down to what this server is willing to do for another instance, and says how
// much it left out. The plan is that instance's word: it may be hostile. So: no fallback posts, no
// check that sends data of its choosing, no DNS check (the hosts file and
// the search domain of this machine would answer, or go out to a resolver of its choosing), bounded
// work. New ids do not run sooner: the plan is not asked for more often than a check may run.
func (s *Service) trim(plan *probe.Plan) int {
	n := len(plan.Checks)
	most := setProbeChecks.Get(s.cfg, config.Instance)
	every := int(setProbeEvery.Get(s.cfg, config.Instance) / time.Second)
	kept := []probe.Check{}
	for _, c := range plan.Checks {
		sp := &c.Spec
		if len(kept) >= most || c.MonitorID == "" || len(c.MonitorID) > 64 || sp.Type == checks.DNS || sp.Send != "" ||
			sp.Method != "" && sp.Method != http.MethodGet && sp.Method != http.MethodHead || checks.Normalize(sp) != nil {
			continue
		}
		sp.Retries, sp.RetryDelayMs = min(sp.Retries, 3), min(max(sp.RetryDelayMs, 0), 10_000)
		sp.TimeoutMs = min(sp.TimeoutMs, 30_000)
		c.IntervalSeconds = max(c.IntervalSeconds, every)
		kept = append(kept, c)
	}
	plan.Checks, plan.Fallback = kept, nil
	plan.PollSeconds = max(min(plan.PollSeconds, 3600), 15, every)
	return n - len(kept)
}

var errNotPublic = errors.New("not a public address: checks run for another Kild reach public addresses only")

// options are the checks' limits. Whatever is allowed for this instance's own checks, those of
// another reach public addresses only: they must not become a way to look around in this network.
func (s *Service) options() checks.Options {
	o := checks.Options{}
	if s.Checks != nil {
		o = s.Checks()
	}
	own, err := net.InterfaceAddrs()
	if err != nil {
		s.log.Warn("reading this machine's addresses", "err", err)
	}
	o.Refuse = func(ip net.IP) error {
		if err != nil || slices.ContainsFunc(own, func(a net.Addr) bool { n, ok := a.(*net.IPNet); return ok && n.IP.Equal(ip) }) && !s.Loopback {
			return errNotPublic // its own public address, where the firewall does not look
		}
		a, ok := netip.AddrFromSlice(ip)
		if ok && s.Loopback && a.Unmap().IsLoopback() {
			return nil
		}
		if !ok || outbound.Blocked(a) {
			return errNotPublic
		}
		return nil
	}
	return o
}

// reconcile starts and stops the runners of the watched peers' probes.
func (s *Service) reconcile(ctx context.Context, watched []*Peer) {
	want := map[string]bool{}
	for _, p := range watched {
		for _, pr := range p.Probes {
			if pr.Problem != "" { // it was refused: waits for a new token
				continue
			}
			key := p.ID + "." + pr.ID
			want[key] = true
			s.mu.Lock()
			r := s.runners[key]
			if r != nil && r.token != pr.Token {
				r.stop()
				r = nil
			}
			if r == nil {
				rctx, stop := context.WithCancel(ctx)
				s.runners[key] = &runner{stop: stop, token: pr.Token}
				go s.runProbe(rctx, p.ID, key, pr)
			}
			s.mu.Unlock()
		}
	}
	s.mu.Lock()
	for key, r := range s.runners {
		if !want[key] {
			r.stop()
			delete(s.runners, key)
		}
	}
	s.mu.Unlock()
}

func (s *Service) runProbe(ctx context.Context, id, key string, pr Probe) {
	token, err := s.open(ctx, "peer.probe:"+id+":"+pr.ID, pr.Token)
	if err != nil {
		if ctx.Err() == nil {
			s.log.Warn("the token of a probe", "peer", id, "err", err)
			s.mu.Lock() // the next round tries again
			if r := s.runners[key]; r != nil && r.token == pr.Token {
				r.stop()
				delete(s.runners, key)
			}
			s.mu.Unlock()
		}
		return
	}
	r := &probe.Runner{Token: token, Trim: func(p *probe.Plan) { s.trim(p) },
		Logf: func(f string, a ...any) {
			s.log.Debug("checks for another instance", "peer", id, "msg", clean(fmt.Sprintf(f, a...), 300))
		}}
	for {
		wait := time.Minute
		if p, err := s.Get(ctx, id); err == nil {
			if _, err := s.is(ctx, p.URL, p.InstanceID); err == nil {
				r.Server, r.Client, r.Options = p.URL, s.client(strings.HasPrefix(p.URL, "http://")), s.options()
				r.MaxAnswer = int64(setMaxAnswer.Get(s.cfg, config.Instance))
				wait, err = r.Step(ctx)
				var no *probe.RevokedError
				if errors.As(err, &no) && ctx.Err() == nil {
					if _, err := s.change(ctx, id, func(p *Peer) error {
						for i := range p.Probes {
							if p.Probes[i].ID == pr.ID && p.Probes[i].Token == pr.Token {
								p.Probes[i].Problem = "It stopped: " + clean(no.Detail, 300)
							}
						}
						return nil
					}); err == nil { // else it is refused again, and written down then
						return
					}
				}
			}
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

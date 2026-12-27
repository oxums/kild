package deploy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// A process that runs is not an app that answers (D400). A service without a
// health check is Active as soon as its process is there, which for a game
// server or a JVM can be minutes before anything listens. So Kild asks the
// ports the service publishes itself, and what it hears is the one truth every
// surface shows:
//
//   - nothing listens yet: "Starting: …" in the deployment's message (as a wake
//     does it), and the public port is starting;
//   - still nothing after the health check timeout: "Not answering: …" with what
//     to look at, and the port is refusing;
//   - an app that listened and does not any more: "Not answering: …" at once;
//   - it answers: the message is what it was, by itself.
//
// Only a refused connection says that nobody listens (see listening). A port that
// took a connection is not asked again until its process starts anew or somebody
// was refused there: databases log every connection that says nothing. One
// published port that answers makes the service Running; the others have their
// own state on their rows.
//
// Not asked: a service with a health check of its own (that answer wins), one that
// publishes no TCP port (Kild cannot know that it should listen), UDP (nothing
// refuses there), machines, isolate functions, and clusters (a listener of ours
// answers for them).

const (
	msgStarting = "Starting: "
	msgSilent   = "Not answering: "
)

// saysListen reports whether a message is one of listen.go's.
func saysListen(msg string) bool {
	return strings.HasPrefix(msg, msgStarting) || strings.HasPrefix(msg, msgSilent)
}

// ListenWord is the state of an active deployment that takes no connections, in a word:
// "starting" or "not answering"; "" for any other.
func ListenWord(state domain.DeploymentState, msg string) string {
	switch {
	case state != domain.DeployActive || !saysListen(msg):
		return ""
	case strings.HasPrefix(msg, msgStarting):
		return "starting"
	}
	return "not answering"
}

type listenPhase int

const (
	phaseUnknown   listenPhase = iota // not asked yet, or its address says nothing
	phaseStarting                     // refused since it started
	phaseOverdue                      // the same, for longer than the health check timeout
	phaseStopped                      // refused, after it listened
	phaseListening                    // took a connection
)

type listenState struct {
	mu   sync.Mutex
	deps map[string]*listenDep // running deployments with a port to ask
}

// listenDep is what the replicas of one deployment said; listenState.mu guards it.
type listenDep struct {
	resID   string
	asking  bool             // one question at a time
	started map[string]int64 // workload → the start its answers are of
	said    string           // the prefix of what was logged last
	was     string           // the message ours stands in for
	gone    bool             // not active in the last pass (forget)
	ports   map[int]*listenPort
}

type listenPort struct {
	since   time.Time // refused since
	settled bool      // nothing to ask now
	refused bool
	late    bool
	told    bool      // logged by itself, while another port answers
	okAt    time.Time // took a connection
	doubt   time.Time // the router's failed connection that made us ask again
	cleared time.Time // failed connections up to here are explained: it answers again
}

func (p *listenPort) phase() listenPhase {
	switch {
	case p.settled && !p.okAt.IsZero():
		return phaseListening
	case !p.refused:
		return phaseUnknown
	case !p.okAt.IsZero():
		return phaseStopped
	case p.late:
		return phaseOverdue
	}
	return phaseStarting
}

// stage is what the whole deployment says: nothing while a port answers or none was judged.
func (l *listenDep) stage() (prefix string, ports []int) {
	prefix = msgSilent
	for _, n := range slices.Sorted(maps.Keys(l.ports)) {
		switch l.ports[n].phase() {
		case phaseUnknown, phaseListening:
			return "", nil
		case phaseStarting:
			prefix = msgStarting
		}
		ports = append(ports, n)
	}
	return prefix, ports
}

// listenPorts are the ports of the app that a deployment publishes over TCP and nobody else checks.
func listenPorts(snap *Snapshot) []int {
	cfg := specOf(snap.Resource).Config
	if snap.Resource == nil || snap.Foreign || isVM(snap) || isolate(snap) || cfg.CronSchedule != "" || snap.Bindings[KindNetwork] == "" ||
		strings.TrimSpace(cfg.HealthcheckPath) != "" && snap.Port > 0 || strings.TrimSpace(cfg.HealthcheckCommand) != "" {
		return nil
	}
	var out []int
	for _, dm := range cfg.Domains {
		p := 0
		switch {
		case dm.Kind == "udp" || dm.Kind == "tcp" && dm.PublicPort == 0 || dm.Kind != "tcp" && dm.Host == "":
		case dm.Kind == "tcp":
			p = dm.Port
		default:
			p = cmp.Or(max(dm.TargetPort, 0), snap.Port)
		}
		if p > 0 && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// of is what is known of d, made with ports that are silent since then.
func (s *listenState) of(d *domain.Deployment, ports []int, since time.Time) *listenDep {
	if s.deps == nil {
		s.deps = map[string]*listenDep{}
	}
	l := s.deps[d.ID]
	if l == nil {
		l = &listenDep{resID: d.ResourceID, started: map[string]int64{}, ports: map[int]*listenPort{}}
		for _, p := range ports {
			l.ports[p] = &listenPort{since: since, late: strings.HasPrefix(d.Message, msgSilent)}
		}
		if saysListen(d.Message) { // from before Kild restarted
			l.said = msgStarting
			if strings.HasPrefix(d.Message, msgSilent) {
				l.said = msgSilent
			}
		}
		s.deps[d.ID] = l
	}
	return l
}

// forget drops the deployments that are not active two passes in a row: one that
// became active while a pass was already under way is missing from that one.
func (s *listenState) forget(active func(depID string) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.DeleteFunc(s.deps, func(id string, l *listenDep) bool {
		if l.asking || active(id) {
			l.gone = false
			return false
		}
		gone := l.gone
		l.gone = true
		return gone
	})
}

// port is what the running deployments behind a public port say of the app's
// port, and until when failed connections there are explained. A route that also
// has replicas of a deployment that is not asked (the old one, while both serve)
// has somebody who answers.
func (s *listenState) port(deps []string, port int) (listenPhase, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out, heard := phaseUnknown, time.Time{}
	silent, others := 0, 0
	for _, id := range deps {
		l := s.deps[id]
		if l == nil || l.ports[port] == nil {
			others++
			continue
		}
		p := l.ports[port]
		switch ph := p.phase(); ph {
		case phaseListening:
			others++
			for _, t := range []time.Time{p.okAt, p.cleared} {
				if t.After(heard) {
					heard = t
				}
			}
		case phaseUnknown:
			others++
		default:
			silent++
			if out == phaseUnknown || ph == phaseStarting {
				out = ph
			}
		}
	}
	switch {
	case silent > 0 && others > 0:
		return phaseListening, time.Now()
	case silent > 0:
		return out, time.Time{}
	case !heard.IsZero():
		return phaseListening, heard
	}
	return phaseUnknown, time.Time{}
}

// doubt has the ports of a resource that answered asked again: the router could
// not connect there (at: when, by its clock).
func (s *listenState) doubt(resID string, port int, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range s.deps {
		p := l.ports[port]
		if l.resID != resID || p == nil || !p.settled || !at.After(p.okAt) || !at.After(p.doubt) {
			continue
		}
		p.settled, p.doubt = false, at
	}
}

// PortRefused tells the engine that every replica of a resource refused a
// connection to port just now, as core/tcphttp found. The supervisor's next pass
// asks again.
func (e *Engine) PortRefused(resID string, port int) {
	e.listen.mu.Lock()
	changed := false
	for _, l := range e.listen.deps {
		if p := l.ports[port]; l.resID == resID && p != nil && !p.refused {
			if !p.okAt.IsZero() {
				p.since = time.Now()
			}
			p.settled, p.refused, changed = false, true, true
		}
	}
	e.listen.mu.Unlock()
	if changed {
		e.routes.request()
	}
}

// PortState is what the app of a running deployment says on one of its own ports:
// PortListening, PortStarting, PortRefusing, or "" when nobody asks it.
func (e *Engine) PortState(depID string, port int) string {
	switch phase, _ := e.listen.port([]string{depID}, port); phase {
	case phaseStarting:
		return PortStarting
	case phaseOverdue, phaseStopped:
		return PortRefusing
	case phaseListening:
		return PortListening
	}
	return ""
}

// watchListen asks the ports of a running deployment that have not answered since
// their process started, beside the supervisor: a dial that hangs holds up nothing.
func (e *Engine) watchListen(ctx context.Context, c logsClient, d *domain.Deployment, snap *Snapshot, ws map[string]*containerv1.Workload) {
	ports := listenPorts(snap)
	if len(ports) == 0 {
		return
	}
	handle := ""
	started := map[string]int64{}
	for _, id := range slices.Sorted(maps.Keys(ws)) {
		if w := ws[id]; w.State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING && !Silent(w) {
			started[id] = w.StartedAtMs
			handle = firstOf(handle, w.Handle)
		}
	}
	if len(started) == 0 {
		return // what ended them is said elsewhere
	}
	now := time.Now()
	since := d.UpdatedAt // since it runs, or was restarted, by this server's clock: its machine's may be hours off
	if since.After(now) {
		since = now
	}
	e.listen.mu.Lock()
	l := e.listen.of(d, ports, since)
	again := false
	for id, at := range started {
		if was, ok := l.started[id]; ok && was != at {
			again = true
		}
		l.started[id] = at
	}
	ask := false
	for _, p := range l.ports {
		if again && p.refused && p.okAt.IsZero() {
			p.settled = false // it never listened: a restart is no new chance, or a crash loop would be starting for ever
		} else if again {
			*p = listenPort{since: now}
		}
		ask = ask || !p.settled
	}
	if prefix, _ := l.stage(); l.asking || !ask && (prefix == "" && !saysListen(d.Message) || prefix != "" && strings.HasPrefix(d.Message, prefix)) {
		e.listen.mu.Unlock()
		return
	}
	l.asking = true
	e.listen.mu.Unlock()
	cur := *d
	e.wg.Go(func() {
		defer func() {
			e.listen.mu.Lock()
			l.asking = false
			e.listen.mu.Unlock()
		}()
		e.askPorts(ctx, &cur, snap, l, slices.Sorted(maps.Keys(started)))
		e.sayListen(ctx, c, &cur, snap, l, handle)
	})
}

// askPorts tries each port of l that is not settled on the replicas, until one takes the connection.
func (e *Engine) askPorts(ctx context.Context, d *domain.Deployment, snap *Snapshot, l *listenDep, workloads []string) {
	addrs, err := e.attachments(ctx, snap.Bindings[KindNetwork])
	if err != nil {
		return // the next pass asks again
	}
	e.listen.mu.Lock()
	var ports []int
	for n, p := range l.ports {
		if !p.settled {
			ports = append(ports, n)
		}
	}
	e.listen.mu.Unlock()
	limit, changed := e.healthTimeout(snap), false
	for _, n := range ports {
		ok, refused, asked := false, false, false
		for _, wid := range workloads {
			if addrs[wid] == "" || ok {
				continue
			}
			c, err := dialReplica(ctx, "tcp", net.JoinHostPort(addrs[wid], strconv.Itoa(n)))
			if err == nil {
				_ = c.Close()
			}
			ok, refused, asked = err == nil, refused || ConnRefused(err), true
		}
		if !asked || ctx.Err() != nil {
			continue
		}
		e.listen.mu.Lock()
		p := l.ports[n]
		was := p.phase()
		switch now := time.Now(); {
		case ok:
			changed = changed || !p.cleared.Equal(p.doubt) // the router's word is out of date
			p.settled, p.refused, p.late, p.okAt, p.cleared = true, false, false, now, p.doubt
		case refused:
			if !p.refused && !p.okAt.IsZero() {
				p.since = now
			}
			p.refused, p.late = true, p.late || now.Sub(p.since) >= limit
		case !p.refused:
			p.settled = true // nothing that can be judged from here
		}
		changed = changed || was != p.phase()
		e.listen.mu.Unlock()
	}
	if changed {
		e.routes.request() // the port's state follows
	}
}

// ConnRefused: the machine answered that nobody listens on that port.
func ConnRefused(err error) bool {
	var no syscall.Errno
	return errors.As(err, &no) && (no == syscall.ECONNREFUSED || no == wsaeConnRefused)
}

// firstListen asks a deployment that just became ready for up to one poll
// interval, so that a fast app is never called starting, and returns the message
// it goes live with: msg, unless nothing listens yet.
func (e *Engine) firstListen(ctx context.Context, d *domain.Deployment, snap *Snapshot, msg string) string {
	ports := listenPorts(snap)
	if len(ports) == 0 || e.overlap(snap, d.EnvironmentID) > 0 && e.othersServe(ctx, d) {
		return msg
	}
	e.listen.mu.Lock()
	delete(e.listen.deps, d.ID)
	l := e.listen.of(&domain.Deployment{ID: d.ID, ResourceID: d.ResourceID}, ports, time.Now())
	l.asking = true
	e.listen.mu.Unlock()
	var ids []string
	for i := range e.replicasOf(d.ID, specOf(snap.Resource).Config) {
		ids = append(ids, workloadID(d.ID, i))
	}
	prefix, silent := "", []int(nil)
	for end := time.Now().Add(e.poll(snap)); ; {
		e.askPorts(ctx, d, snap, l, ids)
		e.listen.mu.Lock()
		prefix, silent = l.stage()
		e.listen.mu.Unlock()
		if prefix == "" || time.Now().After(end) || !sleep(ctx, 25*time.Millisecond) {
			break
		}
	}
	e.listen.mu.Lock()
	defer e.listen.mu.Unlock()
	l.asking, l.was = false, msg
	if prefix == "" || ctx.Err() != nil {
		return msg
	}
	l.said = msgStarting
	e.logs(d.ResourceID, d.ID, "system", startedText(silent))
	return startingText(silent, "")
}

func startedText(ports []int) string {
	return fmt.Sprintf("Its process runs, but nothing listens on %s yet: it shows as Starting until the app answers", portList(ports))
}

// othersServe reports whether another deployment of the same resource answers
// visitors next to d: the old one in its overlap, or both sides of a release.
func (e *Engine) othersServe(ctx context.Context, d *domain.Deployment) bool {
	list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID,
		States: []domain.DeploymentState{domain.DeployActive, domain.DeployDraining}}, store.Page{Limit: 100})
	return err == nil && slices.ContainsFunc(list.Items, func(o *domain.Deployment) bool {
		return o.ID != d.ID && (o.State == domain.DeployActive || o.Step == stepOverlap)
	})
}

// sayListen brings the deployment's message in line with what its ports said, and
// logs a change of it once.
func (e *Engine) sayListen(ctx context.Context, c logsClient, d *domain.Deployment, snap *Snapshot, l *listenDep, handle string) {
	e.listen.mu.Lock()
	prefix, ports := l.stage()
	said := l.said
	stopped, long := false, time.Duration(0)
	var alone []int // silent for too long while another port answers
	for _, n := range slices.Sorted(maps.Keys(l.ports)) {
		p := l.ports[n]
		if ph := p.phase(); ph == phaseOverdue || ph == phaseStopped {
			stopped, long = stopped || ph == phaseStopped, max(long, time.Since(p.since))
			if prefix == "" && !p.told {
				p.told = true
				alone = append(alone, n)
			}
		} else if ph == phaseListening {
			p.told = false
		}
	}
	e.listen.mu.Unlock()
	if len(alone) > 0 {
		e.logs(d.ResourceID, d.ID, "stderr", upperFirst(silentText(alone, stopped, long, ""))+" Its other ports answer.")
	}
	if prefix != "" && e.othersServe(ctx, d) {
		prefix = "" // visitors are answered: nothing to warn about while both serve
	}
	if prefix == said && (prefix == "" && !saysListen(d.Message) || prefix != "" && strings.HasPrefix(d.Message, prefix)) {
		return
	}
	text := ""
	if prefix == msgSilent {
		text = msgSilent + silentText(ports, stopped, long, e.quoteOutput(ctx, c, d, snap, handle))
	}
	err := e.setMessage(ctx, d.ID, func(cur *domain.Deployment) string {
		e.listen.mu.Lock()
		defer e.listen.mu.Unlock()
		if !saysListen(cur.Message) {
			l.was = cur.Message
		}
		was := l.was
		l.said = prefix
		if was == "" || cur.Attempt == 0 && strings.HasPrefix(was, msgRestarted) {
			was = "Running"
		}
		switch prefix {
		case "":
			return was
		case msgStarting:
			return startingText(ports, was)
		}
		return text
	})
	if err != nil {
		if ctx.Err() == nil {
			e.log.Warn("say whether an app listens", "deployment", d.ID, "err", err)
		}
		return
	}
	switch {
	case prefix == said:
	case prefix == msgStarting && said == "":
		e.logs(d.ResourceID, d.ID, "system", startedText(ports))
	case prefix == msgSilent:
		e.logs(d.ResourceID, d.ID, "stderr", upperFirst(strings.TrimPrefix(text, msgSilent)))
	case prefix == "":
		e.logs(d.ResourceID, d.ID, "system", "The app listens now: Running")
	}
}

// setMessage changes what a running deployment says.
func (e *Engine) setMessage(ctx context.Context, depID string, to func(*domain.Deployment) string) error {
	return e.st.Tx(ctx, func(tx store.Tx) error {
		cur, err := tx.GetDeployment(ctx, depID)
		if err != nil || cur.State != domain.DeployActive {
			return err // paused, asleep or replaced meanwhile: that says more
		}
		msg := to(cur)
		if msg == cur.Message {
			return nil
		}
		cur.Message = msg
		if err := tx.UpdateDeploymentProgress(ctx, cur); err != nil {
			return err
		}
		evs, err := e.eventsFor(ctx, tx, "deployment.updated", cur)
		if err != nil {
			return err
		}
		return tx.Emit(evs...)
	})
}

// quoteOutput is the end of what a running replica printed, in quotes ("" when it printed nothing or quoting is off).
func (e *Engine) quoteOutput(ctx context.Context, c logsClient, d *domain.Deployment, snap *Snapshot, handle string) string {
	chain := e.chain(snap.ProjectID, d.EnvironmentID)
	n, limit := setCrashTail.Get(e.cfg, chain), setCrashQuote.Get(e.cfg, chain)
	if n <= 0 || limit <= 0 || handle == "" {
		return ""
	}
	lines := e.outputTail(ctx, c, handle, n)
	if e.redact != nil { // before anything is cut out of them, as in lastWords
		for i, l := range lines {
			lines[i] = e.redact(d.ResourceID, l)
		}
	}
	return quoteTail(lines, limit)
}

func portList(ports []int) string {
	out := make([]string, len(ports))
	for i, p := range ports {
		out[i] = strconv.Itoa(p)
	}
	if len(out) == 1 {
		return "port " + out[0]
	}
	return "ports " + strings.Join(out[:len(out)-1], ", ") + " and " + out[len(out)-1]
}

func startingText(ports []int, was string) string {
	msg := msgStarting + "nothing listens on " + portList(ports) + " yet. This is usual while an app loads"
	if strings.HasPrefix(was, msgRestarted) {
		return msg + ". " + was
	}
	return msg + "; it turns to Running by itself"
}

// silentText says what is wrong with ports nobody listens on, and what to do.
func silentText(ports []int, stopped bool, long time.Duration, quote string) string {
	where := portList(ports)
	msg := fmt.Sprintf("nothing listens on %s, %s after it started.", where, shortDur(long))
	if stopped {
		msg = fmt.Sprintf("nothing listens on %s any more, though its process still runs.", where)
	}
	if quote != "" {
		msg += " Its last output: “" + quote + "”."
	}
	if stopped {
		return msg + " Read its logs from when it stopped, and restart it if it hangs. It turns to Running by itself once it listens again."
	}
	return msg + fmt.Sprintf(" Make the app listen on %s on 0.0.0.0 (all interfaces), not 127.0.0.1, or change the port in Settings → Networking. "+
		"If it only loads for longer, raise Health check timeout in Settings → Deploy. It turns to Running by itself once it listens.", where)
}

// shortDur is a duration in its largest units: 45s, 5m, 1h20m.
func shortDur(d time.Duration) string {
	if d < time.Minute {
		return d.Round(time.Second).String()
	}
	s := strings.TrimSuffix(d.Round(time.Minute).String(), "0s")
	if h, ok := strings.CutSuffix(s, "h0m"); ok {
		return h + "h"
	}
	return s
}

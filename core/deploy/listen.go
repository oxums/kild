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

	"golang.org/x/sync/singleflight"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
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
// was refused there (the router's failed connections, its 502s, kild-tcp):
// databases log every connection that says nothing. One published port that
// answers makes the service Running; the others have their own state on their rows.
//
// Not asked: a service with a health check of its own (that answer wins), one that
// publishes no TCP port (Kild cannot know that it should listen), UDP (nothing
// refuses there), machines, isolate functions, and clusters (a listener of ours
// answers for them).

const (
	msgStarting = domain.SaysStarting
	msgSilent   = domain.SaysSilent
)

// A refused connection is about 130 bytes. Asked in every pass, a few silent
// ports would be traffic (deploy.sleep.idle_bytes) and keep a service that
// sleeps when idle awake for ever.
var setSilentEvery = config.NewDuration("deploy.supervise.silent_interval", 15*time.Second,
	config.Desc("Ask a silent port again", "How often Kild asks a port of a service that is Not answering whether something listens there by now, once it has been silent for longer than the health check timeout. "+
		"Until then it asks at every supervisor pass. Set very low, the questions count as traffic: a service that sleeps when idle then stays awake."),
	config.UnitOf("ms"), config.Range(0, 3_600_000), config.IsAdvanced())

// saysListen reports whether a message is one of listen.go's.
func saysListen(msg string) bool {
	return strings.HasPrefix(msg, msgStarting) || strings.HasPrefix(msg, msgSilent)
}

type listenPhase int

const (
	phaseUnknown   listenPhase = iota // not asked yet, or its address says nothing
	phaseStarting                     // refused since it started
	phaseOverdue                      // the same, for longer than the health check timeout
	phaseStopped                      // refused, after it listened
	phaseListening                    // took a connection, and has not refused one since
)

type listenState struct {
	mu    sync.Mutex
	deps  map[string]*listenDep // running deployments with a port to ask
	where singleflight.Group    // one lookup of a network's addresses, however many services ask at once (Kild has just started)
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
	next    time.Time // silent for long: not asked again before
	settled bool      // nothing to ask now
	refused bool
	late    bool
	told    bool      // logged by itself, while another port answers
	okAt    time.Time // took a connection
	doubt   time.Time // the router's failed connection that made us ask again
	cleared time.Time // failed connections up to here are explained: it answers again
}

// due reports whether to ask the port now.
func (p *listenPort) due() bool { return !p.settled && !time.Now().Before(p.next) }

func (p *listenPort) phase() listenPhase {
	switch {
	case !p.refused && !p.okAt.IsZero():
		return phaseListening // also while it is asked again: one failed connection is no proof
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

// doubt has a port of these deployments that answered asked again: the router
// could not connect there (at: when, by its clock). It reports whether one that
// answered is being asked, so that its word counts until then: with a silent
// replica beside it the router fails again and again.
func (s *listenState) doubt(deps []string, port int, at time.Time) (asking bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range deps {
		l := s.deps[id]
		if l == nil || l.ports[port] == nil {
			continue
		}
		p := l.ports[port]
		if p.settled && at.After(p.okAt) && at.After(p.doubt) {
			p.settled, p.doubt = false, at
		}
		asking = asking || !p.settled && p.phase() == phaseListening
	}
	return asking
}

// judge is the state of a public port: what its router says, and what the app says itself.
func (s *listenState) judge(in routeInfo, st *ingressv1.RouteStatus, now time.Time) RoutePort {
	phase, heard := s.port(in.deployments, in.appPort)
	if ms := st.GetL4().GetLastDialErrorMs(); ms > 0 && time.UnixMilli(ms).After(heard) && s.doubt(in.deployments, in.appPort, time.UnixMilli(ms)) {
		phase, heard = phaseListening, time.UnixMilli(ms)
	}
	return portOf(in, st, now, phase, heard)
}

// WebFailed tells the engine that a router answered a visitor of a deployment's
// port itself (502, 504): the supervisor's next pass asks whether it still listens.
func (e *Engine) WebFailed(depID string, port int) {
	e.listen.mu.Lock()
	defer e.listen.mu.Unlock()
	if l := e.listen.deps[depID]; l != nil && l.ports[port] != nil {
		l.ports[port].settled = false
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

// PortState is what the app of a resource says behind a public TCP port, over all
// deployments the router sends connections to (depID when it has none yet; port:
// the app's own): PortListening, PortStarting, PortRefusing, or "" when nobody asks it.
func (e *Engine) PortState(resID, depID string, public, port int) string {
	deps := []string{depID}
	for _, p := range e.RoutePorts(resID) {
		if p.Kind == "tcp" && p.Port == public && len(p.deployments) > 0 {
			deps = p.deployments
		}
	}
	switch phase, _ := e.listen.port(deps, port); phase {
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
	since := d.UpdatedAt // since it runs, or was restarted; later when the container backend started it by itself (the machine was)
	for _, id := range slices.Sorted(maps.Keys(ws)) {
		if w := ws[id]; w.State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING && !Silent(w) {
			started[id] = w.StartedAtMs
			handle = firstOf(handle, w.Handle)
			if at := time.UnixMilli(w.StartedAtMs); at.After(since) {
				since = at
			}
		}
	}
	if len(started) == 0 {
		return // what ended them is said elsewhere
	}
	now := time.Now()
	if since.After(now) { // the clock of its machine may be hours off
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
			p.settled, p.next = false, time.Time{} // it never listened: a restart is no new chance, or a crash loop would be starting for ever
		} else if again {
			*p = listenPort{since: now}
		}
		ask = ask || p.due()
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
	e.listen.mu.Lock()
	var ports []int
	for n, p := range l.ports {
		if p.due() {
			ports = append(ports, n)
		}
	}
	e.listen.mu.Unlock()
	if len(ports) == 0 {
		return
	}
	nid := snap.Bindings[KindNetwork]
	got, err, _ := e.listen.where.Do(nid, func() (any, error) { return e.attachments(ctx, nid) })
	if err != nil {
		return // the next pass asks again
	}
	addrs := got.(map[string]string)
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
			p.settled, p.refused, p.late, p.okAt, p.cleared = true, false, false, now, p.doubt
		case refused:
			if !p.refused && !p.okAt.IsZero() {
				p.since = now
			}
			p.refused = true
		case !p.refused:
			p.settled = true                      // nothing that can be judged from here
			changed = changed || !p.okAt.IsZero() // then the router's word counts again
		}
		p.late = p.late || p.refused && time.Since(p.since) >= limit
		if p.late {
			p.next = time.Now().Add(setSilentEvery.Get(e.cfg, config.Instance))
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
	if len(ports) == 0 || e.overlap(snap, d.EnvironmentID) > 0 && e.unseen(ctx, d) {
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
		if prefix == "" || time.Now().After(end) || !sleep(ctx, setPollFirst.Get(e.cfg, config.Instance)) {
			break
		}
	}
	e.listen.mu.Lock()
	l.asking, l.was = false, msg
	starting := prefix != "" && ctx.Err() == nil
	if starting {
		l.said = msgStarting
	}
	e.listen.mu.Unlock()
	if !starting {
		return msg
	}
	e.logs(d.ResourceID, d.ID, "system", startedText(silent))
	return startingText(silent, "")
}

func startedText(ports []int) string {
	return fmt.Sprintf("Its process runs, but nothing listens on %s yet. This is usual while an app loads", portList(ports))
}

// restarted is what a deployment says after its restart policy restarted a replica
// (msg): one whose app has not listened yet is still starting, not Running for a moment.
func (s *listenState) restarted(d *domain.Deployment, msg string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.deps[d.ID]
	if l == nil || !saysListen(d.Message) {
		return msg
	}
	l.was = msg
	if prefix, ports := l.stage(); prefix == msgStarting {
		return startingText(ports, msg)
	}
	return d.Message
}

// unseen reports whether no visitor gets d although it runs: the deployment it
// replaces answers in its overlap, or a release gives all of them to the other version.
func (e *Engine) unseen(ctx context.Context, d *domain.Deployment) bool {
	list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: d.EnvironmentID, ResourceID: d.ResourceID,
		States: []domain.DeploymentState{domain.DeployActive, domain.DeployDraining}}, store.Page{Limit: 100})
	if err != nil {
		return false
	}
	for _, o := range list.Items {
		if o.ID == d.ID || o.State == domain.DeployDraining && o.Step != stepOverlap {
			continue
		}
		if o.State == domain.DeployDraining {
			return true
		}
		r, err := e.GetRollout(ctx, max(d.ID, o.ID)) // a release has the id of its new version
		if err != nil {
			return true // no release: o hands over to d just now
		}
		share := r.Target
		if d.ID != r.ID {
			share = 1000 - share
		}
		return share <= 0
	}
	return false
}

// sayListen brings the deployment's message in line with what its ports said, and
// logs a change of it once.
func (e *Engine) sayListen(ctx context.Context, c logsClient, d *domain.Deployment, snap *Snapshot, l *listenDep, handle string) {
	if strings.HasPrefix(d.Message, msgEnding) {
		return // toldWhy needs that; what the ports say comes once the restart is over
	}
	e.listen.mu.Lock()
	prefix, ports := l.stage()
	said := l.said
	stopped, long := false, time.Duration(0)
	answers, unasked := false, false
	var alone []int // silent for too long while another port answers
	for _, n := range slices.Sorted(maps.Keys(l.ports)) {
		p := l.ports[n]
		switch ph := p.phase(); ph {
		case phaseOverdue, phaseStopped:
			stopped, long = stopped || ph == phaseStopped, max(long, time.Since(p.since))
			if prefix == "" && !p.told {
				p.told = true
				alone = append(alone, n)
			}
		case phaseListening:
			answers, p.told = true, false
		case phaseUnknown:
			unasked = unasked || !p.settled
		}
	}
	e.listen.mu.Unlock()
	if len(alone) > 0 {
		text := upperFirst(silentText(alone, stopped, long, ""))
		if answers {
			text += " The service counts as Running, as another of its ports answers."
		}
		e.logs(d.ResourceID, d.ID, "stderr", text)
	}
	if prefix == "" && !answers && unasked {
		return // it could not be asked just now
	}
	if prefix == said && (prefix == "" && !saysListen(d.Message) || prefix != "" && strings.HasPrefix(d.Message, prefix)) {
		return
	}
	shown := prefix
	if prefix != "" && e.unseen(ctx, d) {
		if shown = ""; prefix == said && !saysListen(d.Message) {
			return
		}
	}
	text := ""
	if prefix == msgSilent {
		text = msgSilent + silentText(ports, stopped, long, e.quoteOutput(ctx, c, d, snap, handle)) + " It turns to Running by itself once it listens."
	}
	active := false
	err := e.setMessage(ctx, d.ID, func(cur *domain.Deployment) string {
		active = true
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
		switch shown {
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
	case !active || prefix == said:
	case prefix == msgStarting && said == "":
		e.logs(d.ResourceID, d.ID, "system", startedText(ports))
	case prefix == msgSilent:
		e.logs(d.ResourceID, d.ID, "stderr", upperFirst(strings.TrimPrefix(text, msgSilent)))
	case prefix == "" && answers:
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
		return msg + " Read its logs from when it stopped, then restart it."
	}
	return msg + fmt.Sprintf(" Make the app listen on %s on 0.0.0.0 (all interfaces), not 127.0.0.1, or change the port in Settings → Networking. "+
		"If it only loads for longer, raise Health check timeout in Settings → Deploy.", where)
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

package component

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/grpchealth"

	"github.com/oxums/kild/core/config"

	componentv1 "github.com/oxums/kild/gen/kild/component/v1"
	"github.com/oxums/kild/gen/kild/component/v1/componentv1connect"
)

// Supervision follows proven designs:
//   - restart delay: capped exponential backoff with jitter (AWS Architecture
//     Blog, "Exponential Backoff and Jitter"), reset after a stable run like
//     Kubernetes' CrashLoopBackOff;
//   - crash loop: more than N restarts within a window gives up, like an
//     Erlang/OTP supervisor's restart intensity, here into Degraded with a slow
//     retry instead of a crash of the host;
//   - permanent errors (no shared contract, rejected config) skip the backoff,
//     and so does a host that misses something, which is looked at again slowly.

type op int

const (
	opStart op = iota
	opStop
	opRestart
	opKill
	opDelete
	opReconfigure
)

type command struct {
	op    op
	rec   Record // opReconfigure
	reply chan error
}

var (
	errStopped   = errors.New("stopped by request")
	errRestarted = errors.New("restarted by request")
	errDeleted   = errors.New("deleted")
)

type instance struct {
	h    *Host
	id   string
	def  Definition
	cmds chan command
	done chan struct{} // closed when the loop exits

	mu       sync.Mutex
	rec      Record
	snap     Snapshot
	proc     *proc
	info     *componentv1.GetInfoResponse
	logs     []LogLine
	logHead  int
	opCancel context.CancelFunc
	crashes  []time.Time
	degraded bool
}

func newInstance(h *Host, def Definition, rec Record) *instance {
	in := &instance{h: h, id: rec.ID, def: def, rec: rec, cmds: make(chan command, 8), done: make(chan struct{})}
	in.snap = Snapshot{ID: rec.ID, Component: rec.Component, Name: rec.Name, Mode: def.Mode, State: StateCreated, Since: time.Now(), Enabled: rec.Enabled}
	if info := h.cachedInfo(rec.Component); info != nil {
		in.snap.Kind, in.snap.Version = info.Kind, info.Version
	}
	return in
}

// ---- observable state ----

func (in *instance) snapshot() Snapshot {
	in.mu.Lock()
	defer in.mu.Unlock()
	s := in.snap
	s.Contracts = append([]Contract(nil), s.Contracts...)
	return s
}

func (in *instance) record() Record {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.rec
}

// update changes the snapshot and emits a state event when state or health changed.
func (in *instance) update(f func(s *Snapshot)) {
	in.mu.Lock()
	before := in.snap
	f(&in.snap)
	after := in.snap
	in.mu.Unlock()
	if before.State != after.State || before.Healthy != after.Healthy || before.Reason != after.Reason {
		in.h.emit(Event{Kind: EventState, InstanceID: after.ID, Time: time.Now(), From: before.State, Snapshot: &after})
	}
}

func (in *instance) setState(st State, reason string) {
	in.update(func(s *Snapshot) {
		if s.State != st {
			s.Since = time.Now()
		}
		s.State, s.Reason = st, reason
		if st != StateBackoff && st != StateDegraded {
			s.NextRetryAt = nil
		}
		if !st.Running() {
			s.Healthy = false
		}
	})
}

// hostLog writes a lifecycle line into the instance's log view.
func (in *instance) hostLog(level, msg string, attrs ...any) {
	l := LogLine{Time: time.Now(), Level: level, Msg: msg, Stream: "host"}
	if len(attrs) > 0 {
		l.Attrs = map[string]any{}
		for i := 0; i+1 < len(attrs); i += 2 {
			l.Attrs[fmt.Sprint(attrs[i])] = attrs[i+1]
		}
	}
	in.addLog(l)
}

func (in *instance) addLog(l LogLine) {
	size := setLogBuffer.Get(in.h.cfg, config.Instance)
	in.mu.Lock()
	switch {
	case size <= 0:
		in.logs, in.logHead = nil, 0
	case len(in.logs) < size:
		in.logs = append(in.logs, l)
	default:
		if len(in.logs) > size { // the buffer setting shrank
			in.logs, in.logHead = append([]LogLine(nil), in.logs[len(in.logs)-size:]...), 0
		}
		in.logs[in.logHead%size] = l
		in.logHead = (in.logHead + 1) % size
	}
	in.mu.Unlock()
	in.h.emit(Event{Kind: EventLog, InstanceID: in.id, Time: l.Time, Log: &l})
}

func (in *instance) recentLogs() []LogLine {
	in.mu.Lock()
	defer in.mu.Unlock()
	out := make([]LogLine, 0, len(in.logs))
	out = append(out, in.logs[in.logHead:]...)
	return append(out, in.logs[:in.logHead]...)
}

// serving returns the live process if the instance takes calls.
func (in *instance) serving() (*proc, State) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.proc != nil && (in.snap.State == StateServing || in.snap.State == StateReconfiguring) {
		return in.proc, in.snap.State
	}
	return nil, in.snap.State
}

// ---- commands ----

// send delivers a command and waits for the loop's reply. Commands that end
// the current attempt also cancel a boot or backoff wait in progress.
func (in *instance) send(ctx context.Context, c command) error {
	c.reply = make(chan error, 1)
	if c.op == opStop || c.op == opRestart || c.op == opDelete {
		in.mu.Lock()
		if in.opCancel != nil {
			in.opCancel()
		}
		in.mu.Unlock()
	}
	select {
	case in.cmds <- c:
	case <-in.done:
		return errDeleted
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-c.reply:
		return err
	case <-in.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ---- the loop ----

func (in *instance) run(ctx context.Context) {
	defer close(in.done)
	if !in.record().Enabled {
		in.setState(StateStopped, "disabled")
	}
	for {
		if ctx.Err() != nil {
			return
		}
		if !in.record().Enabled {
			select {
			case c := <-in.cmds:
				if in.idle(c) {
					return
				}
			case <-ctx.Done():
				return
			}
			continue
		}

		opCtx, cancel := context.WithCancel(ctx)
		in.mu.Lock()
		in.opCancel = cancel
		in.mu.Unlock()
		started := time.Now()
		p, err := in.boot(opCtx)
		in.mu.Lock()
		in.opCancel = nil // later commands are handled by serve, not by cancelling
		in.mu.Unlock()
		if err == nil {
			err = in.serve(ctx, p)
		}
		cancelled := opCtx.Err() != nil
		cancel()
		switch {
		case ctx.Err() != nil:
			in.setState(StateStopped, "host shut down")
			return
		case errors.Is(err, errDeleted):
			return
		case errors.Is(err, errStopped):
			in.setState(StateStopped, "stopped by request")
			continue
		case errors.Is(err, errRestarted):
			in.resetBackoff()
			continue
		case cancelled: // a stop/start/restart/delete arrived during boot
			select {
			case c := <-in.cmds:
				if in.idle(c) {
					return
				}
			case <-ctx.Done():
				return
			}
			continue
		}

		if time.Since(started) >= setStable.Get(in.h.cfg, config.Instance) {
			in.resetBackoff()
		}
		delay := in.failed(err)
		if in.wait(ctx, delay) {
			return
		}
	}
}

// wait sleeps through backoff or degraded, handling commands. d < 0 waits for
// a command. It reports whether the loop must exit.
func (in *instance) wait(ctx context.Context, d time.Duration) bool {
	var timer <-chan time.Time
	if d >= 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		timer = t.C
	}
	for {
		select {
		case <-timer:
			return false
		case <-ctx.Done():
			return true
		case c := <-in.cmds:
			if in.idle(c) {
				return true
			}
			switch c.op {
			case opStart, opRestart, opStop:
				return false
			case opReconfigure: // a new config for a failing instance is worth trying at once
				in.resetBackoff()
				return false
			}
		}
	}
}

// idle handles a command while no process runs. It reports whether the loop must exit.
func (in *instance) idle(c command) bool {
	switch c.op {
	case opStart, opRestart:
		in.setEnabled(true)
		in.resetBackoff()
	case opStop:
		in.setEnabled(false)
		in.setState(StateStopped, "stopped by request")
	case opReconfigure:
		in.mu.Lock()
		in.rec = c.rec
		in.mu.Unlock()
	case opDelete:
		c.reply <- nil
		return true
	case opKill:
		c.reply <- errors.New("not running")
		return false
	}
	c.reply <- nil
	return false
}

func (in *instance) setEnabled(v bool) {
	in.mu.Lock()
	in.rec.Enabled, in.snap.Enabled = v, v
	in.mu.Unlock()
}

func (in *instance) resetBackoff() {
	in.mu.Lock()
	in.snap.Attempt, in.crashes, in.degraded = 0, nil, false
	in.mu.Unlock()
}

// failed records a failure and returns how long to wait before the next start.
func (in *instance) failed(err error) time.Duration {
	err = in.explain(err) // what, why and the fix for packages and native libraries (tier.go)
	cfg := in.h.cfg
	now := time.Now()
	in.mu.Lock()
	window := setLoopWindow.Get(cfg, config.Instance)
	kept := in.crashes[:0]
	for _, t := range in.crashes {
		if now.Sub(t) < window {
			kept = append(kept, t)
		}
	}
	in.crashes = append(kept, now)
	crashes, attempt := len(in.crashes), in.snap.Attempt
	var waits waitError
	said := errors.As(err, &waits) && attempt > 0 && in.snap.LastError == err.Error() // a server that never has Docker would get a line every 30 s
	in.snap.Attempt++
	loop := crashes > setLoopRestarts.Get(cfg, config.Instance) || in.degraded
	if loop || isPermanent(err) {
		in.degraded = true
	}
	in.mu.Unlock()
	if !said {
		in.h.log.Warn("component failed", "instance", in.id, "component", in.def.ID, "err", err)
	}

	st, reason, delay := StateBackoff, err.Error(), time.Duration(0)
	var unfit unfitError
	soon := backoff(attempt, setBackoffBase.Get(cfg, config.Instance), setBackoffMax.Get(cfg, config.Instance),
		setBackoffFactor.Get(cfg, config.Instance), setBackoffJitter.Get(cfg, config.Instance))
	switch {
	case isPermanent(err):
		st, delay = StateDegraded, -1
		in.hostLog("error", "permanent failure; fix the cause and restart", "err", reason)
	case errors.As(err, &waits):
		delay = soon
		if loop {
			st = StateDegraded
		}
		if !said {
			in.hostLog("warn", "waiting for what it needs, and looking again at least every "+setBackoffMax.Get(cfg, config.Instance).String(), "err", reason)
		}
	case errors.As(err, &unfit), loop:
		st, delay = StateDegraded, setDegradedRetry.Get(cfg, config.Instance)
		what := "cannot start here"
		if unfit.error == nil {
			what, reason = "crash loop", fmt.Sprintf("crash loop: %d crashes in %s; last: %v", crashes, window, err)
		}
		if delay <= 0 {
			delay = -1
			in.hostLog("error", what+"; waiting for a manual restart", "err", err.Error())
		} else {
			in.hostLog("error", what+"; retrying slowly", "retryIn", delay.String(), "err", err.Error())
		}
	default:
		delay = soon
		in.hostLog("warn", "restarting after backoff", "delay", delay.String(), "attempt", attempt+1, "err", err.Error())
	}
	var next *time.Time
	if delay >= 0 {
		t := now.Add(delay)
		next = &t
	}
	// One update, so no observer sees the new restart count with the old state.
	in.update(func(s *Snapshot) {
		if s.State != st {
			s.Since = now
		}
		s.State, s.Reason, s.NextRetryAt, s.Healthy = st, reason, next, false
		s.Restarts++
		s.LastError = err.Error()
	})
	return delay
}

// backoff is capped exponential backoff with proportional jitter: the delay is
// base·factor^attempt, capped at max, minus up to jitter of itself.
func backoff(attempt int, base, max time.Duration, factor, jitter float64) time.Duration {
	d := float64(base) * math.Pow(factor, float64(attempt))
	if d > float64(max) || math.IsInf(d, 0) {
		d = float64(max)
	}
	return time.Duration(d * (1 - jitter*rand.Float64()))
}

// ---- boot ----

func componentClient(p *proc) componentv1connect.ComponentServiceClient {
	return componentv1connect.NewComponentServiceClient(p.client, p.baseURL)
}

func (in *instance) boot(ctx context.Context) (*proc, error) {
	h := in.h
	in.setState(StateStarting, "")
	if d, err := h.definition(in.def.ID); err == nil { // a package loaded or upgraded since (D99) applies at the next start
		in.def = d
		in.update(func(s *Snapshot) { s.Mode = d.Mode })
	}
	rec := in.record()
	spec, err := h.startSpec(in.def, rec.ID, func(l LogLine) { in.addLog(l) })
	if err != nil {
		return nil, permanent(err)
	}
	if in.def.Mode == ModeProcess {
		in.setState(StateHandshake, "")
	}
	if in.def.Mode == ModeNative || in.def.Mode == ModeWasm {
		in.setState(StateHandshake, "")
	}
	p, err := start(ctx, spec)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	in.mu.Lock()
	in.proc = p
	in.snap.PID, in.snap.StartedAt = p.pid, &now
	in.mu.Unlock()
	ok := false
	defer func() {
		if !ok {
			in.terminate(p, false)
		}
	}()

	callTimeout := setCallTimeout.Get(h.cfg, config.Instance)
	call := func() (context.Context, context.CancelFunc) { return context.WithTimeout(ctx, callTimeout) }
	cc := componentClient(p)

	in.setState(StateNegotiating, "")
	cctx, cancel := call()
	infoRes, err := cc.GetInfo(cctx, connect.NewRequest(&componentv1.GetInfoRequest{HostContracts: hostContracts()}))
	cancel()
	if err != nil {
		return nil, fmt.Errorf("GetInfo: %w", err)
	}
	info := infoRes.Msg
	if info.Id != rec.Component {
		return nil, permanent(fmt.Errorf("the program says it is component %q, and %q was expected. If it is yours, write the same id in its info and in manifest.yaml, and pack it again", info.Id, rec.Component))
	}
	contracts, err := negotiate(info)
	if err != nil {
		return nil, err
	}
	h.storeInfo(in.def, info)
	in.mu.Lock()
	in.info = info
	in.snap.Contracts, in.snap.Kind, in.snap.Version = contracts, info.Kind, info.Version
	in.mu.Unlock()

	if rec.ConfigVersion > info.ConfigVersion {
		return nil, permanent(fmt.Errorf("stored config version %d is newer than the component's %d; install a newer component", rec.ConfigVersion, info.ConfigVersion))
	}
	if rec.ConfigVersion < info.ConfigVersion {
		cctx, cancel := call()
		m, err := cc.MigrateConfig(cctx, connect.NewRequest(&componentv1.MigrateConfigRequest{Config: rec.Config, FromVersion: rec.ConfigVersion}))
		cancel()
		if err != nil {
			return nil, permanent(fmt.Errorf("migrate config from version %d: %w", rec.ConfigVersion, err))
		}
		rec.Config, rec.ConfigVersion, rec.UpdatedAt = m.Msg.Config, m.Msg.ConfigVersion, time.Now().UTC()
		if err := h.put(ctx, rec); err != nil {
			return nil, fmt.Errorf("save migrated config: %w", err)
		}
		in.mu.Lock()
		in.rec.Config, in.rec.ConfigVersion, in.rec.UpdatedAt = rec.Config, rec.ConfigVersion, rec.UpdatedAt
		in.mu.Unlock()
		in.hostLog("info", "config migrated", "to", rec.ConfigVersion, "notes", m.Msg.Notes)
	}

	in.setState(StateConfiguring, "")
	cctx, cancel = call()
	_, err = cc.Configure(cctx, connect.NewRequest(&componentv1.ConfigureRequest{Config: in.h.give(rec.Component, rec.Config), ConfigVersion: rec.ConfigVersion, InstanceId: rec.ID}))
	cancel()
	if err != nil {
		switch connect.CodeOf(err) {
		case connect.CodeInvalidArgument: // only other settings help
			return nil, permanent(fmt.Errorf("config rejected: %w", err))
		case connect.CodeFailedPrecondition: // its own words are enough: the settings may be fine
			var why *connect.Error
			errors.As(err, &why)
			return nil, unfitError{errors.New(why.Message())}
		case connect.CodeUnavailable:
			var why *connect.Error
			if errors.As(err, &why) && connect.IsWireError(err) { // its own answer, not a connection that broke
				return nil, waitError{errors.New(why.Message())}
			}
		}
		return nil, fmt.Errorf("configure: %w", err)
	}

	if err := in.checkHealth(ctx, p); err != nil {
		return nil, fmt.Errorf("first health check: %w", err)
	}
	in.setState(StateHealthy, "")
	in.update(func(s *Snapshot) { s.Healthy = true })

	var desired json.RawMessage
	if h.opts.Desired != nil {
		if desired, err = h.opts.Desired(ctx, rec.ID); err != nil {
			return nil, fmt.Errorf("load desired state: %w", err)
		}
	}
	cctx, cancel = call()
	rr, err := cc.Reconcile(cctx, connect.NewRequest(&componentv1.ReconcileRequest{Desired: desired}))
	cancel()
	if err != nil {
		return nil, fmt.Errorf("reconcile: %w", err)
	}
	for _, a := range rr.Msg.Actions {
		in.hostLog("info", "reconcile: "+a)
	}
	ok = true
	in.setState(StateServing, "")
	in.hostLog("info", "serving", "contracts", contracts)
	return p, nil
}

func (in *instance) checkHealth(ctx context.Context, p *proc) error {
	ctx, cancel := context.WithTimeout(ctx, setHealthTimeout.Get(in.h.cfg, config.Instance))
	defer cancel()
	res, err := grpchealth.NewClient(p.client, p.baseURL).Check(ctx, &grpchealth.CheckRequest{})
	if err != nil {
		return err
	}
	if res.Status != grpchealth.StatusServing {
		return fmt.Errorf("health status %s", res.Status)
	}
	return nil
}

// ---- serving ----

func (in *instance) serve(ctx context.Context, p *proc) error {
	failures := 0
	timer := time.NewTimer(setHealthInterval.Get(in.h.cfg, config.Instance))
	defer timer.Stop()
	for {
		select {
		case <-p.done:
			in.terminate(p, false)
			return fmt.Errorf("crashed: %s", p.exitReason())
		case <-ctx.Done():
			in.drainAndStop(p)
			return ctx.Err()
		case <-timer.C:
			if err := in.checkHealth(ctx, p); err != nil {
				if p.exited() {
					continue // the done case reports the crash
				}
				failures++
				in.update(func(s *Snapshot) { s.Healthy = false })
				in.hostLog("warn", "health check failed", "failures", failures, "err", err.Error())
				if failures >= setHealthFailures.Get(in.h.cfg, config.Instance) {
					in.terminate(p, true)
					return fmt.Errorf("unhealthy: %d failed health checks; last: %v", failures, err)
				}
			} else if failures > 0 || !in.snapshot().Healthy {
				failures = 0
				in.update(func(s *Snapshot) { s.Healthy = true })
			}
			timer.Reset(setHealthInterval.Get(in.h.cfg, config.Instance))
		case c := <-in.cmds:
			switch c.op {
			case opStart:
				c.reply <- nil
			case opReconfigure:
				restart, err := in.reconfigure(ctx, p, c.rec)
				c.reply <- err
				if restart {
					in.drainAndStop(p)
					return errRestarted
				}
			case opStop:
				in.drainAndStop(p)
				in.setEnabled(false)
				c.reply <- nil
				return errStopped
			case opRestart:
				in.drainAndStop(p)
				c.reply <- nil
				return errRestarted
			case opKill:
				in.hostLog("warn", "killed by request")
				in.terminate(p, true)
				c.reply <- nil
				return errors.New("killed by request")
			case opDelete:
				in.drainAndStop(p)
				c.reply <- nil
				return errDeleted
			}
		}
	}
}

// reconfigure applies rec's config live, or asks for a restart when the
// component only reloads on restart. On error the old config stays.
func (in *instance) reconfigure(ctx context.Context, p *proc, rec Record) (restart bool, err error) {
	in.mu.Lock()
	live := in.info != nil && in.info.ConfigReload == componentv1.ConfigReload_CONFIG_RELOAD_LIVE
	in.mu.Unlock()
	if !live {
		in.mu.Lock()
		in.rec = rec
		in.mu.Unlock()
		in.hostLog("info", "config changed; restarting to apply it")
		return true, nil
	}
	in.setState(StateReconfiguring, "")
	cctx, cancel := context.WithTimeout(ctx, setCallTimeout.Get(in.h.cfg, config.Instance))
	defer cancel()
	_, err = componentClient(p).Configure(cctx, connect.NewRequest(&componentv1.ConfigureRequest{Config: in.h.give(rec.Component, rec.Config), ConfigVersion: rec.ConfigVersion, InstanceId: rec.ID}))
	if err != nil {
		in.setState(StateServing, "")
		in.hostLog("warn", "new config rejected; keeping the old one", "err", err.Error())
		return false, fmt.Errorf("config rejected: %w", err)
	}
	in.mu.Lock()
	in.rec = rec
	in.mu.Unlock()
	in.setState(StateServing, "")
	in.hostLog("info", "config applied live")
	return false, nil
}

// drainAndStop lets in-flight calls finish, asks the process to exit and kills
// it if it does not.
func (in *instance) drainAndStop(p *proc) {
	in.setState(StateDraining, "")
	p.draining.Store(true)
	deadline := time.NewTimer(setDrainTimeout.Get(in.h.cfg, config.Instance))
	defer deadline.Stop()
wait:
	for p.inflight.Load() > 0 {
		select {
		case <-p.idle:
		case <-deadline.C:
			in.hostLog("warn", "drain timeout; stopping with calls in flight", "inflight", p.inflight.Load())
			break wait
		case <-p.done:
			break wait
		}
	}
	in.terminate(p, false)
}

// terminate ends p (gracefully unless kill) and clears the process fields.
func (in *instance) terminate(p *proc, kill bool) {
	hangUp := func() {
		if t, ok := p.client.Transport.(*countingTransport); ok {
			if tr, ok := t.next.(*http.Transport); ok {
				tr.CloseIdleConnections()
			}
		}
	}
	hangUp() // first: a component waits a second for each connection that its host leaves open (goAwayTimeout in net/http)
	if !p.exited() {
		if kill {
			p.kill()
		} else {
			p.stop()
			select {
			case <-p.done:
			case <-time.After(setStopTimeout.Get(in.h.cfg, config.Instance)):
				in.hostLog("warn", "did not exit in time; killing")
				p.kill()
			}
		}
		<-p.done
	}
	if p.cleanup != nil {
		p.cleanup()
	}
	hangUp()
	in.mu.Lock()
	if in.proc == p {
		in.proc, in.snap.PID, in.snap.StartedAt = nil, 0, nil
	}
	in.mu.Unlock()
}

func hostContracts() []*componentv1.ContractVersion {
	out := make([]*componentv1.ContractVersion, 0, len(Supported))
	for name, v := range Supported {
		out = append(out, &componentv1.ContractVersion{Name: name, Versions: v})
	}
	return out
}

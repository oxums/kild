package container

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// prober runs a workload's health check, Docker-style: failures in the start
// period do not count, one success makes it healthy, `retries` consecutive
// failures make it unhealthy. A deploy-time check (continuous=false) stops
// after the first success. While a workload starts it is also asked in between
// (HealthDefaults.pace), so a service that is up at once does not wait a whole
// interval; what those early checks find wrong is not counted and not logged. An
// HTTP check that gets no answer meanwhile does not hold up the next (beside).
type prober struct {
	mu     sync.Mutex
	health containerv1.Health
	cancel context.CancelFunc
	last   *overtime // the last command that ran out of time, in a workload with a GPU
}

func (p *prober) current() containerv1.Health {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.health
}

func (p *prober) stop() { p.cancel() }

// command runs a check's command. In a workload with a GPU none is started as long
// as the last one is still there though it was killed: on a card that failed each
// check would leave one more behind.
func (p *prober) command(run func() error) error {
	if p.last != nil && p.last.programs.Hang() {
		return errors.New("the command of the last check is still there although it was killed, so no other one was started. It waits in the kernel, mostly for a GPU that failed. A restart of the machine ends it")
	}
	err := run()
	p.last, _ = errors.AsType[*overtime](err)
	return err
}

func (b *backend) startProbe(handle string, spec *containerv1.WorkloadSpec) {
	h := spec.GetHealth()
	if h == nil || h.Probe == nil {
		return
	}
	d := b.cfg.Get().HealthDefaults
	interval, timeout := orDefault(h.IntervalMs, d.IntervalMs), orDefault(h.TimeoutMs, d.TimeoutMs)
	retries := max(cmp.Or(h.Retries, d.Retries), 1)
	startPeriod := time.Duration(cmp.Or(h.StartPeriodMs, d.StartPeriodMs)) * time.Millisecond
	ctx, cancel := context.WithCancel(b.ctx)
	p := &prober{health: containerv1.Health_HEALTH_STARTING, cancel: cancel}
	b.mu.Lock()
	if old := b.probes[handle]; old != nil {
		old.stop()
	}
	b.probes[handle] = p
	b.mu.Unlock()
	go func() {
		began := time.Now()
		asked := began // the last check that counts
		fails := uint32(0)
		lastErr := ""
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(d.pace(interval, time.Since(began), p.current() == containerv1.Health_HEALTH_STARTING)):
			}
			early := time.Since(asked) < interval
			if !early {
				asked = time.Now()
			}
			ask := func(ctx context.Context) error { return b.probeOnce(ctx, handle, h, timeout) }
			var err error
			if h.GetHttp() != nil && p.current() == containerv1.Health_HEALTH_STARTING { // a command may be heavy: one at a time
				err = beside(ctx, orDefault(d.LaterMs, 1000), ask)
			} else {
				err = p.command(func() error { return ask(ctx) })
			}
			if ctx.Err() != nil {
				return // stopped or paused in the middle of a check: it says nothing
			}
			if early && err != nil {
				continue
			}
			// Say why a check fails as soon as the reason changes, not only once the start period is
			// over: a check that can never pass otherwise looks like a slow start.
			if err == nil {
				lastErr = ""
			} else if err.Error() != lastErr {
				lastErr = err.Error()
				b.sysLog(handle, "health check failed: "+lastErr)
			}
			next := p.current()
			switch {
			case err == nil:
				fails, next = 0, containerv1.Health_HEALTH_HEALTHY
			case time.Since(began) < startPeriod:
			default:
				if fails++; fails >= retries {
					next = containerv1.Health_HEALTH_UNHEALTHY
				}
			}
			p.mu.Lock()
			changed := p.health != next
			p.health = next
			p.mu.Unlock()
			if changed {
				msg := "health: " + next.String()
				if err != nil {
					msg += " (" + err.Error() + ")"
				}
				b.sysLog(handle, msg)
				b.publish(ctx, handle, containerv1.EventType_EVENT_TYPE_HEALTH)
			}
			if next == containerv1.Health_HEALTH_HEALTHY && !h.Continuous {
				return
			}
		}
	}()
}

// orDefault is v in milliseconds; the default only fills a gap, however large it is.
func orDefault(v, def uint32) time.Duration {
	return time.Duration(max(cmp.Or(v, def), 1)) * time.Millisecond
}

// pace is how long until the next check: a fifth of the start so far while it
// starts, from FirstMs up to SoonMs, and later to LaterMs. Never longer than the interval.
func (d HealthDefaults) pace(interval, ran time.Duration, starting bool) time.Duration {
	if !starting {
		return interval
	}
	most := orDefault(d.SoonMs, 500)
	if ran >= orDefault(d.LaterAfterMs, 5000) {
		most = orDefault(d.LaterMs, 1000)
	}
	return min(interval, most, max(orDefault(d.FirstMs, 100), ran/5))
}

// beside asks, and while no answer comes asks again beside it, after wait and then
// less and less often: an app that took the connection before it was ready may never
// answer that one, and one that honestly takes seconds still has its whole timeout.
// The first success counts, or what the first one says (hedged requests: Dean and
// Barroso, The Tail at Scale).
func beside(ctx context.Context, wait time.Duration, ask func(context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	answers := make(chan error)
	for first := true; ; first = false {
		go func() {
			err := ask(ctx)
			if err != nil && !first { // it may have been one too many for the app
				return
			}
			select {
			case answers <- err:
			case <-ctx.Done():
			}
		}()
		select {
		case err := <-answers:
			return err
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
			wait *= 2
		}
	}
}

func (b *backend) probeOnce(ctx context.Context, handle string, h *containerv1.HealthCheck, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ctr, t, err := b.task(ctx, handle)
	if err != nil || t == nil {
		return fmt.Errorf("not running")
	}
	switch pr := h.Probe.(type) {
	case *containerv1.HealthCheck_Exec:
		var out bytes.Buffer
		code, err := b.runProcess(ctx, ctr, t, []string{"/bin/sh", "-c", pr.Exec}, nil, false, 0, 0, nil, &out, &out, nil)
		if err != nil {
			return err
		}
		if code != 0 {
			return fmt.Errorf("command exited %d: %.200s", code, out.String())
		}
		return nil
	case *containerv1.HealthCheck_Http:
		pid := int(t.Pid())
		transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) { return dialInNetns(ctx, pid, addr) }}
		if b.fl.VM != nil {
			transport = b.httpIn(handle, timeout)
		}
		client := &http.Client{Timeout: timeout, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		p := pr.Http.GetPath()
		if p == "" {
			p = "/"
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(int(pr.Http.GetPort()))+p, nil)
		req.Header.Set("User-Agent", "kild-healthcheck")
		res, err := client.Do(req)
		if err != nil {
			return err
		}
		_ = res.Body.Close()
		if res.StatusCode >= 400 {
			return fmt.Errorf("HTTP %d", res.StatusCode)
		}
		return nil
	}
	return nil
}

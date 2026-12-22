package container

import (
	"bytes"
	"context"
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
// after the first success.
type prober struct {
	mu     sync.Mutex
	health containerv1.Health
	cancel context.CancelFunc
}

func (p *prober) current() containerv1.Health {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.health
}

func (p *prober) stop() { p.cancel() }

func (b *backend) startProbe(handle string, spec *containerv1.WorkloadSpec) {
	h := spec.GetHealth()
	if h == nil || h.Probe == nil {
		return
	}
	d := b.cfg.Get().HealthDefaults
	pick := func(v, def uint32) time.Duration { return time.Duration(max(v, def, 1)) * time.Millisecond }
	interval, timeout := pick(h.IntervalMs, d.IntervalMs), pick(h.TimeoutMs, d.TimeoutMs)
	retries := max(h.Retries, d.Retries, 1)
	startPeriod := time.Duration(max(h.StartPeriodMs, d.StartPeriodMs)) * time.Millisecond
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
		fails := uint32(0)
		lastErr := ""
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(interval):
			}
			err := b.probeOnce(ctx, handle, h, timeout)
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
		transport := &http.Transport{DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) { return dialInNetns(ctx, pid, addr) }}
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

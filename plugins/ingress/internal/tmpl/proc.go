package tmpl

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"sync"
	"time"
)

// proc runs the router binary and starts it again when it exits.
type proc struct {
	log *slog.Logger

	mu      sync.Mutex
	args    []string
	cancel  context.CancelFunc
	done    chan struct{}
	up      bool
	lastErr string
}

func (p *proc) ensure(args []string, restart time.Duration) {
	p.mu.Lock()
	same := p.cancel != nil && fmt.Sprint(p.args) == fmt.Sprint(args)
	p.mu.Unlock()
	if same {
		return
	}
	p.stop()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	p.mu.Lock()
	p.args, p.cancel, p.done, p.lastErr = args, cancel, done, ""
	p.mu.Unlock()
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			cmd := exec.CommandContext(ctx, args[0], args[1:]...)
			cmd.WaitDelay = 10 * time.Second
			out, err := cmd.StderrPipe()
			cmd.Stdout = cmd.Stderr
			if err == nil {
				err = cmd.Start()
			}
			last := ""
			if err == nil {
				p.set(true, "")
				sc := bufio.NewScanner(out)
				for sc.Scan() {
					last = sc.Text()
					p.log.Info(args[0], "line", last)
				}
				err = cmd.Wait()
			}
			if ctx.Err() != nil {
				p.set(false, "")
				return
			}
			p.set(false, fmt.Sprintf("%s exited (%v): %s; starting it again in %s", args[0], err, last, restart))
			select {
			case <-ctx.Done():
				return
			case <-time.After(restart):
			}
		}
	}()
}

func (p *proc) set(up bool, msg string) {
	p.mu.Lock()
	p.up, p.lastErr = up, msg
	p.mu.Unlock()
	if msg != "" {
		p.log.Warn(msg)
	}
}

// problem says why the router is not running; empty when it is.
func (p *proc) problem() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.up || p.cancel == nil {
		return ""
	}
	if p.lastErr == "" {
		return "starting the router"
	}
	return p.lastErr
}

// running reports whether the router process is up.
func (p *proc) running() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cancel != nil && p.up
}

func (p *proc) stop() {
	p.mu.Lock()
	cancel, done := p.cancel, p.done
	p.cancel, p.done, p.up = nil, nil, false
	p.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

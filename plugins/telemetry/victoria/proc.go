package victoria

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// child supervises one Victoria process. It survives the component itself:
// a pid file lets a restarted component adopt the running process instead of
// starting a second one on the same port and data (as backends reattach to
// workloads, docs/04).
type child struct {
	name       string
	bin        string
	args       []string
	env        []string
	addr       string // 127.0.0.1:port
	pidFile    string
	logFile    string // the process's output
	logMax     int64  // truncated at start past this size
	log        *slog.Logger
	stopWait   time.Duration
	backoffMax time.Duration

	mu      sync.Mutex
	pid     int
	cmd     *exec.Cmd // nil when adopted
	exited  chan struct{}
	lastErr string
}

// run starts or adopts the process and keeps it running until ctx ends.
// ready is closed the first time it answers /health.
func (c *child) run(ctx context.Context, ready chan<- struct{}) {
	wait := time.Second
	readyOnce := sync.OnceFunc(func() { close(ready) })
	for ctx.Err() == nil {
		started := time.Now()
		err := c.startOrAdopt()
		if err == nil {
			if c.waitHealthy(ctx) {
				c.mu.Lock()
				c.lastErr = "" // serving again: status reports only current trouble
				c.mu.Unlock()
				readyOnce()
			}
			err = c.watch(ctx)
		}
		if ctx.Err() != nil {
			return
		}
		c.mu.Lock()
		c.lastErr = err.Error()
		c.mu.Unlock()
		c.log.Warn(c.name+" stopped; restarting", "err", err, "in", wait)
		if time.Since(started) > 2*c.backoffMax {
			wait = time.Second // it ran for a while: not a crash loop
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(wait*2, c.backoffMax)
	}
}

func (c *child) startOrAdopt() error {
	argLine := strings.Join(append([]string{c.bin}, append(c.args, c.env...)...), "\x00")
	argsFile := strings.TrimSuffix(c.pidFile, ".pid") + ".args"
	if pid := adoptable(c.pidFile, c.bin); pid > 0 {
		c.mu.Lock()
		c.pid, c.cmd, c.exited = pid, nil, nil
		c.mu.Unlock()
		if prev, _ := os.ReadFile(argsFile); string(prev) == argLine {
			c.log.Info("adopted the running "+c.name, "pid", pid)
			return nil
		}
		c.log.Info("the running "+c.name+" has other settings; restarting it", "pid", pid)
		c.stop()
	}
	if ln, err := net.Listen("tcp", c.addr); err != nil {
		return fmt.Errorf("%s is in use by another program (not a %s this component started): free it, or choose another port in the o/victoria settings", c.addr, c.name)
	} else {
		_ = ln.Close() // only probing
	}
	// Output goes to a file, not a pipe: the process outlives this component,
	// and a broken pipe would kill it at its next log line.
	if st, err := os.Stat(c.logFile); err == nil && st.Size() > c.logMax {
		_ = os.Truncate(c.logFile, 0)
	}
	out, err := os.OpenFile(c.logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open %s: %w", c.logFile, err)
	}
	defer func() { _ = out.Close() }() // the child holds its own copy
	cmd := exec.Command(c.bin, c.args...)
	cmd.Env = append(os.Environ(), c.env...)
	cmd.SysProcAttr = detach()
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", c.bin, err)
	}
	exited := make(chan struct{})
	c.mu.Lock()
	c.pid, c.cmd, c.exited = cmd.Process.Pid, cmd, exited
	c.mu.Unlock()
	_ = os.WriteFile(argsFile, []byte(argLine), 0o644) // missing: the next start restarts instead of adopting
	if err := os.WriteFile(c.pidFile, []byte(strconv.Itoa(cmd.Process.Pid)), 0o644); err != nil {
		c.log.Warn("could not write the pid file; a restarted component will not find this process", "file", c.pidFile, "err", err)
	}
	go func() {
		_ = cmd.Wait() // the exit status is reported through watch
		close(exited)
	}()
	c.log.Info("started "+c.name, "pid", cmd.Process.Pid, "addr", c.addr)
	return nil
}

func (c *child) healthy(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+c.addr+"/health", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	_ = res.Body.Close() // nothing to read
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("health answered %s", res.Status)
	}
	return nil
}

// waitHealthy polls /health until it answers, the process exits, or ctx ends.
func (c *child) waitHealthy(ctx context.Context) bool {
	for {
		if c.healthy(ctx) == nil {
			return true
		}
		if !c.alive() {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (c *child) alive() bool {
	c.mu.Lock()
	pid, exited := c.pid, c.exited
	c.mu.Unlock()
	if exited != nil {
		select {
		case <-exited:
			return false
		default:
			return true
		}
	}
	return pidAlive(pid)
}

// watch returns when the process exits (an error saying how) or ctx ends.
func (c *child) watch(ctx context.Context) error {
	c.mu.Lock()
	exited := c.exited
	c.mu.Unlock()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-exited: // nil when adopted: never fires
			return c.exitError()
		case <-tick.C:
			if exited == nil && !c.alive() {
				return fmt.Errorf("the adopted %s (pid %d) exited", c.name, c.pid)
			}
		}
	}
}

func (c *child) exitError() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	state := "exited"
	if c.cmd != nil && c.cmd.ProcessState != nil {
		state = c.cmd.ProcessState.String()
	}
	msg := fmt.Sprintf("%s %s", c.name, state)
	if t := lastLines(c.logFile, 5); t != "" {
		msg += "; its last output (" + c.logFile + "): " + t
	}
	return errors.New(msg)
}

// lastLines is the end of a log file, joined with " | ".
func lastLines(path string, n int) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }() // read side
	st, err := f.Stat()
	if err != nil {
		return ""
	}
	off := max(st.Size()-4096, 0)
	b := make([]byte, st.Size()-off)
	if _, err := f.ReadAt(b, off); err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}

// stop ends the process: SIGTERM, then SIGKILL after stopWait.
func (c *child) stop() {
	c.mu.Lock()
	pid, exited := c.pid, c.exited
	c.mu.Unlock()
	if pid <= 0 {
		return
	}
	terminate(pid)
	deadline := time.After(c.stopWait)
	for c.alive() {
		select {
		case <-deadline:
			c.log.Warn(c.name+" did not stop in time; killing it", "pid", pid, "after", c.stopWait)
			kill(pid)
			if exited != nil {
				<-exited
			}
			_ = os.Remove(c.pidFile)
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
	_ = os.Remove(c.pidFile)
}

// status is "" when serving, else why not.
func (c *child) status() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastErr
}

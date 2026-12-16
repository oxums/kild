package cf

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// connector runs cloudflared with the tunnel token and restarts it when it
// exits. The token goes in the environment (TUNNEL_TOKEN), not the command
// line, so it does not show in the process list.
type connector struct {
	log *slog.Logger

	mu      sync.Mutex
	path    string
	token   string
	cancel  context.CancelFunc
	done    chan struct{}
	up      bool   // cloudflared is running now
	lastErr string // why it last stopped
}

func newConnector(log *slog.Logger) *connector { return &connector{log: log} }

func (c *connector) ensure(path, token string, restart time.Duration) error {
	if _, err := exec.LookPath(path); err != nil {
		return fmt.Errorf("cloudflared is not installed (%q was not found): install it from developers.cloudflare.com/cloudflare-one/connections/connect-networks/downloads, set \"cloudflared command\" to its full path, or set Connector to external and run it yourself", path)
	}
	c.mu.Lock()
	same := c.cancel != nil && c.path == path && c.token == token
	c.mu.Unlock()
	if same {
		return nil
	}
	c.stop()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	c.mu.Lock()
	c.path, c.token, c.cancel, c.done, c.lastErr = path, token, cancel, done, ""
	c.mu.Unlock()
	go c.supervise(ctx, done, path, token, restart)
	return nil
}

func (c *connector) supervise(ctx context.Context, done chan struct{}, path, token string, restart time.Duration) {
	defer close(done)
	for ctx.Err() == nil {
		cmd := exec.CommandContext(ctx, path, "tunnel", "--no-autoupdate", "run")
		cmd.Env = append(os.Environ(), "TUNNEL_TOKEN="+token)
		cmd.WaitDelay = 5 * time.Second
		stderr, err := cmd.StderrPipe()
		if err == nil {
			err = cmd.Start()
		}
		if err != nil {
			c.set(false, "start cloudflared: "+err.Error())
		} else {
			c.set(true, "")
			last := ""
			sc := bufio.NewScanner(stderr)
			for sc.Scan() {
				line := sc.Text()
				c.log.Info("cloudflared", "line", line)
				if strings.Contains(line, " ERR ") {
					last = line
				}
			}
			err := cmd.Wait()
			if ctx.Err() != nil {
				c.set(false, "")
				return
			}
			c.set(false, fmt.Sprintf("cloudflared exited (%v)%s; restarting in %s", err, suffix(last), restart))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(restart):
		}
	}
}

func suffix(line string) string {
	if line == "" {
		return ""
	}
	return ": " + line
}

func (c *connector) set(up bool, msg string) {
	c.mu.Lock()
	c.up, c.lastErr = up, msg
	c.mu.Unlock()
	if msg != "" {
		c.log.Warn(msg)
	}
}

// problem says why cloudflared is not running; empty when it is.
func (c *connector) problem() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.up || c.cancel == nil {
		return ""
	}
	if c.lastErr == "" {
		return "starting cloudflared"
	}
	return c.lastErr
}

// stop ends cloudflared and waits for it.
func (c *connector) stop() {
	c.mu.Lock()
	cancel, done := c.cancel, c.done
	c.cancel, c.done, c.up = nil, nil, false
	c.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

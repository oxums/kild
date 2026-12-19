package cf

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/plugins/hostreq"
)

// connector runs cloudflared with the tunnel token and restarts it when it
// exits. The token goes in the environment (TUNNEL_TOKEN), not the command
// line, so it does not show in the process list; so do the tunnel settings
// (protocol, edge IP version, region, log level), as cloudflared reads each
// flag from a TUNNEL_* variable.
//
// It also reads what cloudflared says about the tunnel leg (its edge
// connections from the log, the QUIC round trip and packet loss from its
// metrics endpoint), the hop Kild can't time itself.
type connector struct {
	log *slog.Logger

	mu      sync.Mutex
	run     runOpts
	cancel  context.CancelFunc
	done    chan struct{}
	up      bool   // cloudflared is running now
	lastErr string // why it last stopped
	scrape  time.Duration
	conns   map[string]edgeConn // connIndex → where it connects; from the log
	metrics string              // cloudflared's metrics address, from the log
	quic    quicStats           // from the metrics endpoint
}

// runOpts is what cloudflared is started with; a change restarts it.
type runOpts struct {
	path  string
	token string
	env   []string // TUNNEL_* settings besides the token
}

type edgeConn struct{ location, protocol string }

// quicStats is the last scrape of cloudflared's QUIC metrics.
type quicStats struct {
	ok      bool    // the last scrape worked
	rttMs   float64 // quic_client_smoothed_rtt averaged over the connections
	lost    uint64  // quic_client_lost_packets summed
	haConns int     // cloudflared_tunnel_ha_connections; -1: not reported
}

// tunnelEnv is the cloudflared environment for c's tunnel settings
// (developers.cloudflare.com, Tunnel run parameters).
func tunnelEnv(c *Config) []string {
	env := []string{
		"TUNNEL_TRANSPORT_PROTOCOL=" + or(c.Protocol, "auto"),
		"TUNNEL_EDGE_IP_VERSION=" + or(c.EdgeIPVersion, "4"),
		"TUNNEL_LOGLEVEL=" + or(c.LogLevel, "info"),
	}
	if c.Region != "" {
		env = append(env, "TUNNEL_REGION="+c.Region)
	}
	return env
}

// tunnelFlags is tunnelEnv as cloudflared flags, for an external connector's instructions.
func tunnelFlags(c *Config) string {
	f := fmt.Sprintf("--protocol %s --edge-ip-version %s", or(c.Protocol, "auto"), or(c.EdgeIPVersion, "4"))
	if c.Region != "" {
		f += " --region " + c.Region
	}
	return f
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func newConnector(log *slog.Logger) *connector { return &connector{log: log} }

// ensure runs cloudflared with o, restarting it when o changed; scrape is how
// often its metrics are read.
func (c *connector) ensure(o runOpts, restart, scrape time.Duration) error {
	if _, err := exec.LookPath(o.path); err != nil {
		return fmt.Errorf("cloudflared is not installed (%q was not found). %s; or set \"cloudflared command\" to its full path, or set Connector to external and run it yourself", o.path, hostreq.Cloudflared.Fix())
	}
	c.mu.Lock()
	c.scrape = scrape
	same := c.cancel != nil && c.run.path == o.path && c.run.token == o.token && slices.Equal(c.run.env, o.env)
	c.mu.Unlock()
	if same {
		return nil
	}
	c.stop()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	c.mu.Lock()
	c.run, c.cancel, c.done, c.lastErr = o, cancel, done, ""
	c.mu.Unlock()
	go c.supervise(ctx, done, o, restart)
	go c.scrapeLoop(ctx)
	return nil
}

func (c *connector) supervise(ctx context.Context, done chan struct{}, o runOpts, restart time.Duration) {
	defer close(done)
	for ctx.Err() == nil {
		cmd := exec.CommandContext(ctx, o.path, "tunnel", "--no-autoupdate", "run")
		cmd.Env = append(append(os.Environ(), o.env...), "TUNNEL_TOKEN="+o.token)
		cmd.WaitDelay = 5 * time.Second
		stderr, err := cmd.StderrPipe()
		if err == nil {
			err = cmd.Start()
		}
		c.forget()
		if err != nil {
			c.set(false, "start cloudflared: "+err.Error())
		} else {
			c.set(true, "")
			last := ""
			sc := bufio.NewScanner(stderr)
			for sc.Scan() {
				line := sc.Text()
				c.log.Info("cloudflared", "line", line)
				c.read(line)
				if strings.Contains(line, " ERR ") {
					last = line
				}
			}
			err := cmd.Wait()
			c.forget()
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

var (
	connIndexRe = regexp.MustCompile(`connIndex=(\d+)`)
	locationRe  = regexp.MustCompile(`location=([A-Za-z0-9-]+)`)
	protocolRe  = regexp.MustCompile(`protocol=([A-Za-z0-9]+)`)
	metricsRe   = regexp.MustCompile(`Starting metrics server on ([^\s/]+)`)
)

// read takes what a cloudflared log line says about the tunnel: a registered
// or lost edge connection, or where its metrics are served.
func (c *connector) read(line string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if m := metricsRe.FindStringSubmatch(line); m != nil {
		c.metrics = m[1]
		return
	}
	idx := connIndexRe.FindStringSubmatch(line)
	if idx == nil {
		return
	}
	switch {
	case strings.Contains(line, "Unregistered tunnel connection"), strings.Contains(line, "Connection terminated"), strings.Contains(line, "Lost connection with the edge"):
		delete(c.conns, idx[1])
	case strings.Contains(line, "Registered tunnel connection"):
		e := edgeConn{}
		if m := locationRe.FindStringSubmatch(line); m != nil {
			e.location = m[1]
		}
		if m := protocolRe.FindStringSubmatch(line); m != nil {
			e.protocol = strings.ToLower(m[1])
		}
		if c.conns == nil {
			c.conns = map[string]edgeConn{}
		}
		c.conns[idx[1]] = e
	}
}

// forget drops what the last cloudflared run reported.
func (c *connector) forget() {
	c.mu.Lock()
	c.conns, c.metrics, c.quic = nil, "", quicStats{}
	c.mu.Unlock()
}

// scrapeLoop reads cloudflared's metrics every scrape interval until ctx ends.
func (c *connector) scrapeLoop(ctx context.Context) {
	for {
		c.mu.Lock()
		every, addr := max(c.scrape, 100*time.Millisecond), c.metrics
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		if addr == "" {
			continue
		}
		q := scrapeQUIC(ctx, "http://"+addr+"/metrics", every)
		c.mu.Lock()
		if c.metrics == addr { // not restarted meanwhile
			c.quic = q
		}
		c.mu.Unlock()
	}
}

// scrapeQUIC reads the QUIC figures from a Prometheus text endpoint.
func scrapeQUIC(ctx context.Context, url string, timeout time.Duration) quicStats {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return quicStats{}
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return quicStats{}
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return quicStats{}
	}
	return parseQUIC(io.LimitReader(res.Body, 4<<20))
}

// parseQUIC reads quic_client_smoothed_rtt (ms, one per connection),
// quic_client_lost_packets (per connection and reason) and
// cloudflared_tunnel_ha_connections from Prometheus text.
func parseQUIC(r io.Reader) quicStats {
	q := quicStats{ok: true, haConns: -1}
	var rttSum float64
	var rttN int
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || line[0] == '#' {
			continue
		}
		name, rest, _ := strings.Cut(line, " ")
		if i := strings.IndexByte(name, '{'); i >= 0 {
			if j := strings.LastIndexByte(line, '}'); j > i {
				name, rest = line[:i], strings.TrimSpace(line[j+1:])
			} else {
				name = name[:i]
			}
		}
		val, _, _ := strings.Cut(strings.TrimSpace(rest), " ") // drop a timestamp
		v, err := strconv.ParseFloat(val, 64)
		if err != nil {
			continue
		}
		switch name {
		case "quic_client_smoothed_rtt":
			rttSum += v
			rttN++
		case "quic_client_lost_packets":
			q.lost += uint64(max(0, v))
		case "cloudflared_tunnel_ha_connections":
			q.haConns = int(v)
		}
	}
	if rttN > 0 {
		q.rttMs = rttSum / float64(rttN)
	}
	return q
}

// health is what cloudflared reports about the tunnel leg; nil before it
// registered any connection.
func (c *connector) health() *ingressv1.TunnelHealth {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancel == nil || len(c.conns) == 0 && !c.quic.ok {
		return nil
	}
	h := &ingressv1.TunnelHealth{Connections: uint32(len(c.conns))} //nolint:gosec // a handful
	seen := map[string]bool{}
	for _, e := range c.conns {
		if e.location != "" && !seen[e.location] {
			seen[e.location] = true
			h.Locations = append(h.Locations, e.location)
		}
		if h.Protocol == "" {
			h.Protocol = e.protocol
		}
	}
	sort.Strings(h.Locations)
	if c.quic.ok {
		if c.quic.haConns >= 0 {
			h.Connections = uint32(c.quic.haConns) //nolint:gosec // a handful
		}
		h.RttMs, h.LostPackets = c.quic.rttMs, c.quic.lost
	}
	if c.metrics != "" {
		h.MetricsUrl = "http://" + c.metrics + "/metrics"
	}
	return h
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
	c.forget()
}

package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/gen/kild/ingress/v1/ingressv1connect"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

var (
	setDiscoverEvery = config.NewDuration("telemetry.collect.discover_interval", 5*time.Second,
		config.Desc("Workload discovery interval", "How often Kild lists running workloads and routers to start or stop following their logs and stats."),
		config.UnitOf("ms"), config.Range(500, 600_000), config.IsAdvanced())
	setStatsEvery = config.NewDuration("telemetry.collect.stats_interval", time.Second,
		config.Desc("Workload stats interval", "How often container backends report CPU, memory and network per workload (the canvas sparklines and live metrics)."),
		config.UnitOf("ms"), config.Range(200, 600_000))
	setCallTimeout = config.NewDuration("telemetry.collect.call_timeout", 10*time.Second,
		config.Desc("Collector call timeout", "How long a List call to a container backend may take."),
		config.UnitOf("ms"), config.Range(100, 300_000), config.IsAdvanced())
	setRetryMax = config.NewDuration("telemetry.collect.retry_max", 30*time.Second,
		config.Desc("Collector reconnect backoff cap", "Longest wait between attempts to reopen a broken stats or access-log stream (doubling from 1 s)."),
		config.UnitOf("ms"), config.Range(1000, 3_600_000), config.IsAdvanced())
)

// Host is the part of the component host the collector uses.
type Host interface {
	List() []component.Snapshot
	Conn(id string) (component.Conn, error)
}

// Line is one collected log line.
type Line struct {
	Time   time.Time
	Stream string // stdout, stderr, system, http
	Text   string
	Level  string            // "" lets the receiver detect it
	Attrs  map[string]string // structured fields (access logs)
}

// Collector follows every running workload's logs and stats and every
// router's access logs. Discovery is level-triggered: each pass compares what
// backends report with what is followed.
type Collector struct {
	Host   Host
	Config *config.Resolver
	Log    *slog.Logger
	// Labels says whose workload an instance's list entry is, from its labels;
	// nil: nobody's, so it is not collected. A nil func keeps the labels.
	Labels func(instance string, labels map[string]string) map[string]string
	// OnLog receives every line with its workload's kild.* labels.
	OnLog func(labels map[string]string, l Line)
	// OnSpan receives the span of every request a router traced (D462).
	OnSpan func(sp *telemetryv1.Span)
	// OnStats receives every workload reading with its kild.* labels.
	OnStats func(labels map[string]string, s Stats)
	// Since says where a workload's stream was last collected up to (zero:
	// from the start), so a restarted server neither repeats nor loses lines.
	// created is when the workload was made, by the clock that dates its lines.
	Since func(ctx context.Context, labels map[string]string, stream string, created time.Time) time.Time
	// Deployment turns an access log's deployment id into workload labels.
	Deployment func(ctx context.Context, id string) (map[string]string, bool)
	// Serves reports whether a router serves that deployment for that route;
	// what it says about others is dropped. nil: every router is trusted.
	Serves func(router, route, deployment string) bool
	// Networks lists the network ids to watch traffic on (one per environment).
	Networks func(ctx context.Context) []string
	// OnTraffic receives each traffic sample of a network: per pair of
	// workload ids (a < b), rates over the last interval and cumulative bytes.
	OnTraffic func(network string, t time.Time, wires []*networkv1.WireSample)

	mu      sync.Mutex
	pass    int              // counts what discover did
	tasks   map[string]*task // nil: not running
	listErr map[string]bool  // instance → its last List failed (logged once)
	loads   map[string]*load // instance/handle → what is known of it
	started time.Time
	spans   spanBudget
}

// task is a stream that is followed.
type task struct {
	cancel context.CancelFunc
	done   chan struct{} // closed when it ended
	pass   int           // the last pass that wanted it
}

// load is what is known of a workload for as long as its backend lists it.
//
// shortcut: those of an instance that is gone for good stay until the server
// restarts (under 1 kB each); forget them with the instance if nodes ever come and go by the thousand.
type load struct {
	inst   string
	labels map[string]string
	cpuLim float64          // cores its spec allows (0: none)
	marks  map[string]*mark // stream → watermark; nil: nothing was read yet
	ended  int64            // the exit (finished_at_ms) up to which all is read; -1: none
	pass   int              // the last pass that listed it
}

// mark is a stream's resume point: lines before ms are old; at ms, n were seen.
type mark struct {
	ms int64
	n  int
}

// keep reports whether a line at ms is new, advancing the mark.
func (m *mark) keep(ms int64, seenAtMs *int) bool {
	switch {
	case ms < m.ms:
		return false
	case ms == m.ms:
		*seenAtMs++
		if *seenAtMs <= m.n {
			return false
		}
		m.n++
		return true
	}
	m.ms, m.n, *seenAtMs = ms, 1, 1
	return true
}

func serving(s component.State) bool {
	return s == component.StateHealthy || s == component.StateServing || s == component.StateReconfiguring
}

// Run discovers and follows until ctx ends.
func (c *Collector) Run(ctx context.Context) {
	c.mu.Lock()
	c.tasks, c.loads, c.listErr, c.started = map[string]*task{}, map[string]*load{}, map[string]bool{}, time.Now()
	c.mu.Unlock()
	for {
		c.discover(ctx)
		select {
		case <-ctx.Done():
			c.mu.Lock()
			for _, t := range c.tasks {
				t.cancel()
			}
			c.tasks = nil
			c.mu.Unlock()
			return
		case <-time.After(setDiscoverEvery.Get(c.Config, config.Instance)):
		}
	}
}

// start runs f as task key unless it is already running, and returns the one
// that runs (nil: the collector does not). The task removes itself when f returns.
func (c *Collector) start(ctx context.Context, key string, f func(ctx context.Context)) *task {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t := c.tasks[key]; t != nil || c.tasks == nil {
		return t
	}
	tctx, cancel := context.WithCancel(ctx)
	t := &task{cancel: cancel, done: make(chan struct{}), pass: c.pass}
	c.tasks[key] = t
	go func() {
		defer func() {
			c.mu.Lock()
			delete(c.tasks, key)
			c.mu.Unlock()
			cancel()
			close(t.done)
		}()
		f(tctx)
	}()
	return t
}

// know notes that a backend has a workload; nil: it is not one of Kild's.
func (c *Collector) know(inst, handle string, w *containerv1.Workload) *load {
	if len(handle) > maxHandle {
		return nil
	}
	lb := w.GetSpec().GetLabels()
	if c.Labels != nil {
		lb = c.Labels(inst, lb)
	}
	if lb = sandboxLabels(lb); lb[LabelResource] == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tasks == nil {
		return nil
	}
	l := c.loads[inst+"/"+handle]
	if l == nil {
		l = &load{inst: inst, ended: -1}
		c.loads[inst+"/"+handle] = l
	}
	l.labels, l.cpuLim, l.pass = lb, float64(w.GetSpec().GetResources().GetCpuMillis())/1000, c.pass
	return l
}

// unread reports whether a workload exited and printed what nobody read yet.
func (c *Collector) unread(l *load, w *containerv1.Workload) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return w.State == containerv1.WorkloadState_WORKLOAD_STATE_EXITED && l.ended != w.FinishedAtMs
}

// ReadToEnd reads what a workload printed before it exited, as far as nobody
// did, and returns when all of it is in the log, or ctx ends. The deploy engine
// calls it before it deletes a workload, which takes its output along: a
// replica in a crash loop or a short run is mostly gone before the next pass.
func (c *Collector) ReadToEnd(ctx context.Context, inst, handle string, w *containerv1.Workload) {
	l := c.know(inst, handle, w)
	if l == nil || !c.unread(l, w) {
		return
	}
	conn, err := c.Host.Conn(inst)
	if err != nil {
		return
	}
	cl := containerv1connect.NewContainerServiceClient(conn.HTTPClient, conn.BaseURL)
	for i := 0; i < 2 && c.unread(l, w); i++ { // the first may be one that began before the exit
		t := c.start(context.WithoutCancel(ctx), "logs/"+inst+"/"+handle, func(ctx context.Context) { c.follow(ctx, l, handle, w, cl) })
		if t == nil {
			return
		}
		select {
		case <-t.done:
		case <-ctx.Done(): // it goes on for as long as the backend sends
			return
		}
	}
}

func (c *Collector) discover(ctx context.Context) {
	c.mu.Lock()
	c.pass++
	c.mu.Unlock()
	want, listed := map[string]bool{}, map[string]bool{} // tasks, and the instances that said what they run
	for _, s := range c.Host.List() {
		if !serving(s.State) {
			continue
		}
		conn, err := c.Host.Conn(s.ID)
		if err != nil {
			continue
		}
		switch s.Kind {
		case "container":
			cl := containerv1connect.NewContainerServiceClient(conn.HTTPClient, conn.BaseURL)
			key := "stats/" + s.ID
			want[key] = true
			c.start(ctx, key, func(ctx context.Context) { c.stats(ctx, s.ID, cl) })
			lctx, cancel := context.WithTimeout(ctx, setCallTimeout.Get(c.Config, config.Instance))
			res, err := cl.List(lctx, connect.NewRequest(&containerv1.ListRequest{}))
			cancel()
			c.mu.Lock()
			wasFailing := c.listErr[s.ID]
			c.listErr[s.ID] = err != nil
			c.mu.Unlock()
			if err != nil {
				if wasFailing {
					c.Log.Debug("listing workloads", "instance", s.ID, "err", err)
				} else {
					c.Log.Warn("listing workloads failed, so new workloads on this backend get no logs or stats until it answers; check the component in Settings → Components, "+
						"and for agent:* instances the kild agent (sudo kild agent status; sudo journalctl -u kild-agent)", "instance", s.ID, "err", err)
				}
				c.keepPrefix(want, "logs/"+s.ID+"/") // a failed List must not stop followers
				continue
			}
			if wasFailing {
				c.Log.Info("listing workloads works again", "instance", s.ID)
			}
			listed[s.ID] = true
			// A sandbox has one workload. A node can list any number under one id, and each one followed costs a stream.
			boxes := map[string]*containerv1.Workload{}
			for _, w := range res.Msg.Workloads {
				if id := w.GetSpec().GetLabels()[labelSandbox]; id != "" && (boxes[id] == nil || !runs(boxes[id]) && runs(w)) {
					boxes[id] = w
				}
			}
			for _, w := range res.Msg.Workloads {
				if id := w.GetSpec().GetLabels()[labelSandbox]; id != "" && boxes[id] != w {
					continue
				}
				l := c.know(s.ID, w.Handle, w)
				if l == nil {
					continue
				}
				key := "logs/" + s.ID + "/" + w.Handle
				want[key] = true // listed in any state: let a follower drain to the end
				// One that exited between two passes is read once: what it printed before it died.
				if st := w.State; st == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING || st == containerv1.WorkloadState_WORKLOAD_STATE_STARTING || c.unread(l, w) {
					c.start(ctx, key, func(ctx context.Context) { c.follow(ctx, l, w.Handle, w, cl) })
				}
			}
		case "network":
			if c.Networks == nil || c.OnTraffic == nil {
				continue
			}
			cl := networkv1connect.NewNetworkServiceClient(conn.HTTPClient, conn.BaseURL)
			for _, n := range c.Networks(ctx) {
				key := "traffic/" + s.ID + "/" + n
				want[key] = true
				c.start(ctx, key, func(ctx context.Context) { c.traffic(ctx, n, cl) })
			}
		case "ingress":
			key := "access/" + s.ID
			want[key] = true
			cl := ingressv1connect.NewIngressServiceClient(conn.HTTPClient, conn.BaseURL)
			c.start(ctx, key, func(ctx context.Context) { c.access(ctx, s.ID, path.Base(s.Component), cl) })
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, t := range c.tasks {
		switch {
		case want[key]:
			t.pass = c.pass
		case !strings.HasPrefix(key, "logs/") || t.pass < c.pass-1: // the log of a deleted workload ends by itself, after its last lines
			t.cancel() // instance stopped, or workload deleted
		}
	}
	for hk, l := range c.loads {
		if listed[l.inst] && l.pass < c.pass { // an instance that does not answer now still has them later
			delete(c.loads, hk)
		}
	}
}

// maxHandle bounds what a node can make the server keep per workload; real handles are container ids.
const maxHandle = 1024

func runs(w *containerv1.Workload) bool {
	return w.State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING
}

// Sandbox workloads (core/sandbox, D90) carry their own labels.
const (
	labelSandbox    = "kild.sandbox"
	labelSandboxEnv = "kild.sandbox.environment"
	labelCron       = "kild.cron" // a run (core/deploy)
)

// sandboxLabels gives a sandbox's workload the resource labels (the sandbox
// id is its resource), so its stats and logs are collected like a service's.
func sandboxLabels(lb map[string]string) map[string]string {
	if lb[LabelResource] != "" || lb[labelSandbox] == "" {
		return lb
	}
	return withLabel(withLabel(lb, LabelResource, lb[labelSandbox]), LabelEnvironment, lb[labelSandboxEnv])
}

// keepPrefix marks every running task under prefix as wanted.
func (c *Collector) keepPrefix(want map[string]bool, prefix string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.tasks {
		if len(key) >= len(prefix) && key[:len(prefix)] == prefix {
			want[key] = true
		}
	}
}

var streamName = map[containerv1.LogStream]string{
	containerv1.LogStream_LOG_STREAM_STDOUT: "stdout",
	containerv1.LogStream_LOG_STREAM_STDERR: "stderr",
	containerv1.LogStream_LOG_STREAM_SYSTEM: "system",
}

// follow streams one workload's logs from its resume point until the stream
// ends (the workload exited or was deleted) or fails; the next discovery pass
// resumes a workload that is still running.
func (c *Collector) follow(ctx context.Context, l *load, handle string, w *containerv1.Workload, cl containerv1connect.ContainerServiceClient) {
	c.mu.Lock()
	lb, marks := l.labels, l.marks
	fresh := marks == nil
	if fresh {
		marks = map[string]*mark{}
		l.marks = marks
	}
	// What was made after the collector started has nothing in the log yet, and need not wait for the store.
	// Up to a minute later it may be older, by the clock of another machine. Not a run: nothing in the log
	// tells those of one schedule apart, so what a new one would find there is another's.
	created, from := time.UnixMilli(w.CreatedAtMs), c.started
	if lb[labelCron] == "" {
		from = from.Add(time.Minute)
	}
	fresh = fresh && created.Before(from)
	c.mu.Unlock()
	if fresh && c.Since != nil {
		for _, st := range []string{"stdout", "stderr", "system"} {
			if t := c.Since(ctx, lb, st, created); !t.IsZero() {
				marks[st] = &mark{ms: t.UnixMilli(), n: 1 << 30} // unknown count at that ms: drop ties
			}
		}
	}
	// Resume from the older of the two output streams; the marks drop what repeats.
	since := int64(-1)
	for _, st := range []string{"stdout", "stderr"} {
		if m := marks[st]; m != nil && (since < 0 || m.ms < since) {
			since = m.ms
		}
	}
	since = max(since, 0)
	stream, err := cl.Logs(ctx, connect.NewRequest(&containerv1.LogsRequest{Handle: handle, Follow: true, SinceMs: since}))
	if err != nil {
		c.Log.Debug("following logs", "handle", handle, "err", err)
		return
	}
	defer func() { _ = stream.Close() }() // read side: nothing to report on close
	seen := map[string]*int{}
	for stream.Receive() {
		for _, e := range stream.Msg().Entries {
			name := streamName[e.Stream]
			if name == "" {
				name = "stdout"
			}
			m := marks[name]
			if m == nil {
				m = &mark{ms: -1}
				marks[name] = m
			}
			if seen[name] == nil {
				seen[name] = new(int)
			}
			if !m.keep(e.TimeMs, seen[name]) {
				continue
			}
			c.OnLog(lb, Line{Time: time.UnixMilli(e.TimeMs), Stream: name, Text: e.Text})
		}
	}
	if err := stream.Err(); err != nil {
		if ctx.Err() == nil {
			c.Log.Debug("log stream ended", "handle", handle, "err", err)
		}
		return
	}
	if w.State == containerv1.WorkloadState_WORKLOAD_STATE_EXITED {
		c.mu.Lock()
		l.ended = w.FinishedAtMs
		c.mu.Unlock()
	}
}

// retry runs f until ctx ends, waiting with doubling backoff after failures.
// f returns true when it made progress (the backoff resets). The first failure
// in a row is a warning, repeats are debug, and the recovery is info.
func (c *Collector) retry(ctx context.Context, what, from string, f func() (progress bool, err error)) {
	wait, failing := time.Second, false
	for {
		progress, err := f()
		if ctx.Err() != nil {
			return
		}
		if connect.CodeOf(err) == connect.CodeUnimplemented {
			c.Log.Debug(what+" not offered by this component", "err", err)
			<-ctx.Done() // e.g. an exposure ingress has no access logs
			return
		}
		if progress {
			wait = time.Second
			if failing {
				c.Log.Info(what+" stream is back", "from", from)
			}
			failing = false
		}
		switch {
		case err != nil && !failing:
			c.Log.Warn(what+" stream failed, so what it carries stops until it reconnects; check the component in Settings → Components, "+
				"and for agent:* instances the kild agent (sudo kild agent status; sudo journalctl -u kild-agent)", "from", from, "err", err, "retry_in", wait)
			failing = true
		case err != nil:
			c.Log.Debug(what+" stream failed; reconnecting", "from", from, "err", err, "in", wait)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(wait*2, setRetryMax.Get(c.Config, config.Instance))
	}
}

func (c *Collector) stats(ctx context.Context, inst string, cl containerv1connect.ContainerServiceClient) {
	c.retry(ctx, "stats", inst, func() (bool, error) {
		// The host's size, for utilisation of workloads with no limit; unknown (0) when the backend does not say.
		var host *containerv1.FingerprintResponse
		fctx, cancel := context.WithTimeout(ctx, setCallTimeout.Get(c.Config, config.Instance))
		if res, err := cl.Fingerprint(fctx, connect.NewRequest(&containerv1.FingerprintRequest{})); err == nil {
			host = res.Msg
		}
		cancel()
		stream, err := cl.Stats(ctx, connect.NewRequest(&containerv1.StatsRequest{IntervalMs: uint32(setStatsEvery.Get(c.Config, config.Instance).Milliseconds())}))
		if err != nil {
			return false, err
		}
		defer func() { _ = stream.Close() }() // read side
		got := false
		for stream.Receive() {
			got = true
			msg := stream.Msg()
			t := time.UnixMilli(msg.TimeMs)
			if msg.TimeMs == 0 {
				t = time.Now()
			}
			for _, w := range msg.Stats {
				c.mu.Lock()
				var lb map[string]string
				var lim float64
				if l := c.loads[inst+"/"+w.Handle]; l != nil {
					lb, lim = l.labels, l.cpuLim
				}
				c.mu.Unlock()
				if lb == nil {
					continue // not discovered yet, or not a Kild workload
				}
				var gpus []GPU
				for _, g := range w.Gpus {
					gpus = append(gpus, GPU{ID: g.Id, Percent: float64(g.Percent), MemoryBytes: g.MemoryBytes, MemoryTotalBytes: g.MemoryTotalBytes, Temperature: float64(g.Temperature)})
				}
				c.OnStats(lb, Stats{GPUs: gpus, Time: t, CPU: w.Cpu, MemoryBytes: w.MemoryBytes, MemoryLimitBytes: w.MemoryLimitBytes, SwapBytes: w.SwapBytes,
					NetRxBps: w.NetRxBps, NetTxBps: w.NetTxBps, Pids: w.Pids,
					IOReadBps: w.IoReadBps, IOWriteBps: w.IoWriteBps, OOMKills: w.OomKills, CPUThrottledUs: w.CpuThrottledUs,
					MemoryHighBytes: w.MemoryHighBytes, MemoryHighEvents: w.MemoryHighEvents, MemoryPressure: w.MemoryPressure,
					CPULimit: lim, HostCPUCores: host.GetCpuCores(), HostMemoryBytes: host.GetMemoryBytes(), Backend: inst})
			}
		}
		err = stream.Err()
		if err == nil {
			err = errors.New("stats stream ended")
		}
		return got, err
	})
}

// traffic follows one network's per-pair traffic (the canvas wire bubble and D42's traffic wires).
func (c *Collector) traffic(ctx context.Context, network string, cl networkv1connect.NetworkServiceClient) {
	c.retry(ctx, "traffic", network, func() (bool, error) {
		stream, err := cl.WatchTraffic(ctx, connect.NewRequest(&networkv1.WatchTrafficRequest{NetworkId: network,
			IntervalMs: uint32(setStatsEvery.Get(c.Config, config.Instance).Milliseconds())}))
		if err != nil {
			return false, err
		}
		defer func() { _ = stream.Close() }() // read side
		got := false
		for stream.Receive() {
			got = true
			msg := stream.Msg()
			t := time.UnixMilli(msg.TimeMs)
			if msg.TimeMs == 0 {
				t = time.Now()
			}
			c.OnTraffic(network, t, msg.Wires)
		}
		err = stream.Err()
		if err == nil {
			err = errors.New("traffic stream ended")
		}
		return got, err
	})
}

// accessKey identifies an entry for deduplication across reconnects
// (routers replay their backlog with the original times).
type accessKey struct {
	route, remote, path string
	ms                  int64
}

// router is the component without its kind prefix (n/caddy: caddy), stored as @ingress.
func (c *Collector) access(ctx context.Context, inst, router string, cl ingressv1connect.IngressServiceClient) {
	// shortcut: entries older than the server's start are skipped on the first
	// connection (they may already be stored), so lines a router logged while
	// the server was down are lost; resume from the store's newest http line per router when that matters.
	lastMs := c.started.UnixMilli()
	atLast := map[accessKey]bool{}
	c.retry(ctx, "access log", inst, func() (bool, error) {
		stream, err := cl.AccessLogs(ctx, connect.NewRequest(&ingressv1.AccessLogsRequest{Follow: true}))
		if err != nil {
			return false, err
		}
		defer func() { _ = stream.Close() }() // read side
		got := false
		for stream.Receive() {
			got = true
			for _, e := range stream.Msg().Entries {
				k := accessKey{e.RouteId, e.RemoteAddr, e.Path, e.TimeMs}
				switch {
				case e.TimeMs < lastMs || atLast[k]:
					continue
				case e.TimeMs > lastMs:
					lastMs = e.TimeMs
					clear(atLast)
				}
				atLast[k] = true
				if e.DeploymentId == "" || c.Deployment == nil || c.Serves != nil && !c.Serves(inst, e.RouteId, e.DeploymentId) {
					continue
				}
				lb, ok := c.Deployment(ctx, e.DeploymentId)
				if !ok {
					continue
				}
				if e.Replica != "" {
					lb = withLabel(lb, LabelReplica, e.Replica)
				}
				c.OnLog(lb, accessLine(e, router))
				c.routerSpan(lb, e, router)
			}
		}
		err = stream.Err()
		if err == nil {
			err = errors.New("access log stream ended")
		}
		return got, err
	})
}

func withLabel(lb map[string]string, k, v string) map[string]string {
	out := make(map[string]string, len(lb)+1)
	for a, b := range lb {
		out[a] = b
	}
	out[k] = v
	return out
}

// AccessLine is accessLine for a line the core writes itself (TCP addresses).
func AccessLine(e *ingressv1.AccessLogEntry, router string) Line { return accessLine(e, router) }

// GateTCP is @gate of a connection through a TCP address (D325): the line
// covers the whole connection, so request metrics and analytics skip it.
const GateTCP = "tcp"

// accessLine renders an access log entry: `GET example.com/path?q=1 200 12ms 1.2 kB`.
// Routers report the path with its query string; it is split into @path and
// @query, with credential values in the query redacted (ScrubQuery).
func accessLine(e *ingressv1.AccessLogEntry, router string) Line {
	level := "info"
	switch {
	case e.Status >= 500:
		level = "error"
	case e.Status >= 400:
		level = "warn"
	}
	u := func(n uint64) string { return strconv.FormatUint(n, 10) }
	p, q, _ := strings.Cut(e.Path, "?")
	target := p
	if q != "" {
		q = ScrubQuery(q)
		target += "?" + q
	}
	attrs := map[string]string{
		"method": e.Method, "host": e.Host, "path": p, "status": u(uint64(e.Status)), "duration_ms": u(uint64(e.DurationMs)),
		"upstream_ms": u(uint64(e.UpstreamMs)), "bytes_in": u(e.BytesIn), "bytes_out": u(e.BytesOut), "route_id": e.RouteId,
		"status_class": statusClass(u(uint64(e.Status))), // queries group by it (http_status_class, D155)
	}
	for k, v := range map[string]string{"remote_addr": e.RemoteAddr, "user_agent": e.UserAgent, "trace_id": e.TraceId, "rule_id": e.RuleId, "query": q, "ingress": router, "referer": scrubURL(e.Referer), "country": e.Country, "gate": e.Gate} { // rule_id: router rules (core/router); referer, country: analytics (D202); gate: the edge gate (D197)
		if v != "" {
			attrs[k] = v
		}
	}
	if IsPreviewRoute(e.RouteId) {
		attrs[AttrPreview] = "true" // only when true: records without it, old ones included, are live traffic (D310)
	}
	text := fmt.Sprintf("%s %s%s %d %dms %s", e.Method, e.Host, target, e.Status, e.DurationMs, humanBytes(e.BytesOut))
	if e.Gate == "waf" && strings.HasPrefix(e.RuleId, "waf") { // the firewall's rule ids, which the HTTP log's menu reads (D217)
		text += " " + e.RuleId
	}
	return Line{Time: time.UnixMilli(e.TimeMs), Stream: "http", Level: level, Attrs: attrs, Text: text}
}

// AttrPreview marks a request to a static site's deployment preview (D308):
// queries leave those out unless they ask (http{include_previews}, D310).
const AttrPreview = "preview"

// previewRoute is in the id of every preview route core/static adds
// ("<res>:site" + static.PreviewRoutePrefix + "<deployment>"), spelled here
// so this package does not import core/static (its tests check they agree).
const previewRoute = ":site:p:"

// IsPreviewRoute reports whether a route id is a deployment preview's.
func IsPreviewRoute(routeID string) bool { return strings.Contains(routeID, previewRoute) }

// scrubURL redacts credential values in a URL's query (a Referer can carry
// another site's tokens).
func scrubURL(u string) string {
	if base, q, ok := strings.Cut(u, "?"); ok {
		return base + "?" + ScrubQuery(q)
	}
	return u
}

func humanBytes(n uint64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f kB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

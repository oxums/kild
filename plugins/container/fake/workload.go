package fake

import (
	"cmp"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/sdk/go/sim"
)

// workload is one pretend workload. Its state is a pure function of the
// timestamps below and the clock, which is what makes restarts seamless.
type workload struct {
	Handle     string `json:"handle"`
	WorkloadID string `json:"workloadId"`
	SpecJSON   []byte `json:"spec"`
	CreatedMs  int64  `json:"createdMs"`
	PullMs     int64  `json:"pullMs"`   // simulated pull duration, fixed at Apply
	StartMs    int64  `json:"startMs"`  // simulated start duration
	StopMs     int64  `json:"stopMs"`   // simulated stop duration
	HealthMs   int64  `json:"healthMs"` // time from running to healthy
	LogEveryMs int64  `json:"logEveryMs"`
	StopAt     int64  `json:"stopAt,omitempty"` // stop requested at
	ExitCode   int32  `json:"exitCode,omitempty"`
	Paused     string `json:"paused,omitempty"` // the checkpoint a pause saved (checkpoint.go)
	Source     int32  `json:"source,omitempty"` // a containerv1.StartSource (pool.go)
	Note       string `json:"note,omitempty"`   // why it started cold
	Broken     string `json:"broken,omitempty"` // it never runs, and this is why
	Frozen     int64  `json:"frozen,omitempty"` // Pause holds it since (Paused above is a checkpoint)

	GPUs []string `json:"gpus,omitempty"` // the made-up cards it has until it ends (gpu.go)

	VM *machine `json:"vm,omitempty"` // a virtual machine (vm.go)

	swapped    uint64 // taken back (Reclaim)
	spec       *containerv1.WorkloadSpec
	lastState  containerv1.WorkloadState
	lastHealth containerv1.Health
}

func (w *workload) seed() uint64 { return sim.Seed(w.Handle) }

func (w *workload) runningAt() int64 { return w.CreatedMs + w.PullMs + w.StartMs }

func (w *workload) hint(name string) string { return w.spec.GetRuntimeHints()["fake/"+name] }

func (w *workload) hintDuration(name string) time.Duration {
	d, _ := time.ParseDuration(w.hint(name))
	return d
}

// exitAt is when the workload ends by itself (exitAfter / oomAfter hints), or 0.
// exitAfter=0s exits the moment it would run, so it is never seen running.
func (w *workload) exitAt() (int64, bool) {
	if w.shutsDown() {
		return w.runningAt() + vmFirstStop, false
	}
	if d := w.hintDuration("oomAfter"); d > 0 {
		return w.runningAt() + d.Milliseconds(), true
	}
	if d, err := time.ParseDuration(w.hint("exitAfter")); err == nil && d >= 0 {
		return w.runningAt() + d.Milliseconds(), false
	}
	return 0, false
}

func (w *workload) oom(now time.Time) bool {
	at, oom := w.exitAt()
	return oom && at > 0 && now.UnixMilli() >= at && (w.StopAt == 0 || w.StopAt > at)
}

// finishedAt is when the workload stopped running, or 0 while it runs.
func (w *workload) finishedAt(now int64) int64 {
	end := int64(0)
	if at, _ := w.exitAt(); at > 0 && now >= at {
		end = at
	}
	if w.StopAt > 0 && now >= w.StopAt+w.StopMs && (end == 0 || w.StopAt+w.StopMs < end) {
		end = w.StopAt + w.StopMs
	}
	return end
}

func (w *workload) state(t time.Time) (containerv1.WorkloadState, containerv1.Health) {
	now := t.UnixMilli()
	switch {
	case w.hint("failPull") == "true" && now >= w.CreatedMs+w.PullMs:
		return containerv1.WorkloadState_WORKLOAD_STATE_FAILED, containerv1.Health_HEALTH_UNSPECIFIED
	case w.Broken != "" && now >= w.runningAt():
		return containerv1.WorkloadState_WORKLOAD_STATE_FAILED, containerv1.Health_HEALTH_UNSPECIFIED
	case w.finishedAt(now) > 0:
		return containerv1.WorkloadState_WORKLOAD_STATE_EXITED, containerv1.Health_HEALTH_UNSPECIFIED
	case w.StopAt > 0 && now >= w.StopAt:
		return containerv1.WorkloadState_WORKLOAD_STATE_STOPPING, containerv1.Health_HEALTH_UNSPECIFIED
	case now < w.CreatedMs+w.PullMs/10:
		return containerv1.WorkloadState_WORKLOAD_STATE_PENDING, containerv1.Health_HEALTH_UNSPECIFIED
	case now < w.CreatedMs+w.PullMs:
		return containerv1.WorkloadState_WORKLOAD_STATE_CREATING, containerv1.Health_HEALTH_UNSPECIFIED
	case now < w.runningAt():
		return containerv1.WorkloadState_WORKLOAD_STATE_STARTING, containerv1.Health_HEALTH_UNSPECIFIED
	}
	if w.spec.GetHealth() == nil || w.Frozen > 0 {
		return containerv1.WorkloadState_WORKLOAD_STATE_RUNNING, containerv1.Health_HEALTH_UNSPECIFIED
	}
	if now < w.runningAt()+w.HealthMs {
		return containerv1.WorkloadState_WORKLOAD_STATE_RUNNING, containerv1.Health_HEALTH_STARTING
	}
	return containerv1.WorkloadState_WORKLOAD_STATE_RUNNING, containerv1.Health_HEALTH_HEALTHY
}

func (w *workload) exitCode(now time.Time) int32 {
	n := now.UnixMilli()
	if w.oom(now) {
		return 137
	}
	if at, _ := w.exitAt(); at > 0 && n >= at && (w.StopAt == 0 || w.StopAt > at) {
		c, _ := strconv.Atoi(w.hint("exitCode"))
		return int32(c)
	}
	return w.ExitCode
}

func (w *workload) proto(t time.Time) *containerv1.Workload {
	st, h := w.state(t)
	out := &containerv1.Workload{Handle: w.Handle, WorkloadId: w.WorkloadID, State: st, Health: h, CreatedAtMs: w.CreatedMs, Spec: cloneSpec(w.spec), User: w.user()}
	if w.Source != 0 {
		out.Start = &containerv1.StartInfo{Source: containerv1.StartSource(w.Source), Note: w.Note}
	}
	if w.VM != nil {
		out.Vm, out.Spec.Vm.CloudInit = w.vmProto(st), "" // as c/kvm: it may hold secrets
	}
	now := t.UnixMilli()
	if now >= w.runningAt() && st != containerv1.WorkloadState_WORKLOAD_STATE_FAILED {
		out.StartedAtMs = w.runningAt()
	}
	if w.Frozen > 0 && st == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
		d := w.hintDuration("wantedAfter")
		out.PausedAtMs, out.Wanted = w.Frozen, d > 0 && now >= w.Frozen+d.Milliseconds()
	}
	switch st {
	case containerv1.WorkloadState_WORKLOAD_STATE_EXITED:
		out.FinishedAtMs, out.ExitCode, out.OomKilled = w.finishedAt(now), w.exitCode(t), w.oom(t)
		out.Message = fmt.Sprintf("exited with code %d", out.ExitCode)
		if out.OomKilled {
			out.Message = "out of memory: killed"
		}
		if w.Paused != "" {
			out.Message = "paused: saved as checkpoint " + w.Paused + " (Restore resumes it)"
		}
	case containerv1.WorkloadState_WORKLOAD_STATE_FAILED:
		out.Message = cmp.Or(w.Broken, "pull access denied for "+w.spec.GetImage().GetRef())
	case containerv1.WorkloadState_WORKLOAD_STATE_CREATING:
		out.Message = "pulling " + w.spec.GetImage().GetRef()
	}
	return out
}

// ---- metrics ----

const mib = 1 << 20

func (w *workload) stats(t time.Time) *containerv1.WorkloadStats {
	r := w.spec.GetResources()
	cores := float64(r.GetCpuMillis()) / 1000
	if cores == 0 {
		cores = 1
	}
	limit := r.GetMemoryBytes()
	if limit == 0 {
		limit = 512 * mib
	}
	s := w.seed()
	load := sim.Bursty(s, t, 40*time.Second) // shared by CPU and network, as real traffic drives both
	baseMem := 0.25 + 0.3*sim.Value1D(s^0x55, 0)
	mem := float64(limit) * baseMem * (0.9 + 0.25*sim.Smooth(s^0x77, t, 90*time.Second))
	scale := math.Pow(10, 3+3*sim.Value1D(s^0x99, 0)) // 1 KB/s … 1 MB/s typical traffic, per workload
	rx := scale * (0.1 + 2*load)
	used := uint64(math.Min(mem, float64(limit)))
	if b, err := strconv.ParseUint(w.hint("memoryBytes"), 10, 64); err == nil {
		used = b
	}
	used -= min(used/2, w.swapped)
	own := used / 10 * 9
	waits, _ := strconv.ParseFloat(w.hint("memoryPressure"), 64)
	if w.Frozen > 0 {
		load, scale, rx, cores = 0, 0, 0, 0
	}
	return &containerv1.WorkloadStats{
		Handle:           w.Handle,
		Cpu:              cores * (0.02 + 0.75*load),
		MemoryBytes:      used,
		MemoryLimitBytes: limit,
		SwapBytes:        w.swapped,
		MemoryPressure:   waits,
		MemoryAnonBytes:  &own,
		MemoryFileBytes:  used - own,
		NetRxBps:         uint64(rx),
		NetTxBps:         uint64(rx * (0.3 + 0.6*sim.Smooth(s^0x33, t, 30*time.Second))),
		Pids:             uint32(4 + 30*sim.Smooth(s^0x11, t, 120*time.Second)),
		IoReadBps:        uint64(scale * 0.5 * load),
		IoWriteBps:       uint64(scale * (0.05 + 0.4*sim.Smooth(s^0x44, t, 60*time.Second))),
		CpuThrottledUs:   uint64(max(0, load-0.6) * float64(t.Sub(time.UnixMilli(w.CreatedMs)).Microseconds()) * 0.1),
		MemoryHighBytes:  r.GetMemoryHighBytes(), // P2b: the soft limit, recorded as given
	}
}

// ---- logs: a deterministic schedule, so history and follow agree across restarts ----

// lineAt returns the i-th application log line's time.
func (w *workload) lineAt(i int64) int64 {
	jitter := int64(float64(w.LogEveryMs) * 0.8 * (sim.Value1D(w.seed()^0xfeed, float64(i)*0.37) - 0.5))
	return w.runningAt() + i*w.LogEveryMs + jitter + w.LogEveryMs/2
}

// logs returns entries with from <= time < to, at most limit of the newest (0: no limit).
func (w *workload) logs(from, to int64, limit int) []*containerv1.LogEntry {
	var out []*containerv1.LogEntry
	sys := func(at int64, text string) {
		if at >= from && at < to {
			out = append(out, &containerv1.LogEntry{TimeMs: at, Stream: containerv1.LogStream_LOG_STREAM_SYSTEM, Text: text})
		}
	}
	ref := w.spec.GetImage().GetRef()
	sys(w.CreatedMs, "Pulling image "+ref)
	if w.hint("failPull") == "true" {
		sys(w.CreatedMs+w.PullMs, "Error: pull access denied for "+ref+", repository does not exist or may require authorization")
		return tail(out, limit)
	}
	sys(w.CreatedMs+w.PullMs, fmt.Sprintf("Pulled %s in %.1fs", ref, float64(w.PullMs)/1000))
	sys(w.runningAt(), "Started "+w.Handle)
	if at := w.runningAt(); w.hint("prints") != "" && at >= from && at < to {
		out = append(out, &containerv1.LogEntry{TimeMs: at, Stream: containerv1.LogStream_LOG_STREAM_STDOUT, Text: w.hint("prints")})
	}
	end := w.finishedAt(to)
	if w.StopAt > 0 {
		sys(w.StopAt, "Stopping (SIGTERM)")
	}
	appEnd := to
	if end > 0 && end < appEnd {
		appEnd = end
	}
	if w.LogEveryMs > 0 && appEnd > w.runningAt() {
		first := max(int64(0), (from-w.runningAt())/w.LogEveryMs-1)
		if limit > 0 { // skip lines that the limit would drop anyway
			first = max(first, (appEnd-w.runningAt())/w.LogEveryMs-int64(limit)-1)
		}
		for i := first; ; i++ {
			at := w.lineAt(i)
			if at >= appEnd {
				break
			}
			if at >= from && at >= w.runningAt() {
				stream, text := w.line(i, at)
				out = append(out, &containerv1.LogEntry{TimeMs: at, Stream: stream, Text: text})
			}
		}
	}
	if end > 0 {
		if at, oom := w.exitAt(); at == end && !oom && end >= from && w.hint("lastWords") != "" {
			for _, l := range strings.Split(w.hint("lastWords"), "\n") { // its dying words, on stderr
				out = append(out, &containerv1.LogEntry{TimeMs: end, Stream: containerv1.LogStream_LOG_STREAM_STDERR, Text: l})
			}
		}
		if w.oom(time.UnixMilli(to)) {
			sys(end, "Killed: out of memory (exit code 137)")
		} else {
			sys(end, fmt.Sprintf("Exited with code %d", w.exitCode(time.UnixMilli(to))))
		}
	}
	sortEntries(out)
	return tail(out, limit)
}

func tail(e []*containerv1.LogEntry, limit int) []*containerv1.LogEntry {
	if limit > 0 && len(e) > limit {
		return e[len(e)-limit:]
	}
	return e
}

func sortEntries(e []*containerv1.LogEntry) {
	for i := 1; i < len(e); i++ { // insertion sort: nearly sorted already
		for j := i; j > 0 && e[j].TimeMs < e[j-1].TimeMs; j-- {
			e[j], e[j-1] = e[j-1], e[j]
		}
	}
}

var (
	paths   = []string{"/", "/api/users", "/api/orders", "/api/orders/42", "/healthz", "/static/app.js", "/login", "/api/search?q=kild", "/metrics"}
	methods = []string{"GET", "GET", "GET", "GET", "POST", "PUT", "DELETE"}
	dbLines = []string{
		"checkpoint starting: time", "checkpoint complete: wrote %d buffers (0.%d%%)", "connection received: host=10.0.3.%d port=5%d",
		"connection authorized: user=app database=app", "duration: %d.%d ms  statement: SELECT * FROM orders WHERE id = $1",
		"automatic vacuum of table \"app.public.sessions\": index scans: %d",
	}
	cacheLines = []string{"Accepted 10.0.3.%d:5%d", "DB saved on disk", "%d changes in 60 seconds. Saving...", "Background saving started by pid %d", "Background saving terminated with success"}
	appLines   = []string{
		"worker %d picked up job email.send", "cache hit ratio 0.%d", "flushed %d metrics", "user %d signed in",
		"scheduled task cleanup ran in %dms", "connected to postgres://db.internal:5432/app (pool %d)", "rendered dashboard in %dms",
	}
	warnLines = []string{"slow query took %dms", "retrying request to payments.internal (attempt %d)", "rate limit at %d%% for client 10.0.3.7"}
	errLines  = []string{"ERROR upstream timed out after %dms", "ERROR connection reset by peer (10.0.3.%d)", "ERROR failed to process job %d: context deadline exceeded"}
)

// fill formats t with only as many args as it has verbs, so shorter templates
// don't print "%!(EXTRA uint64=73)".
func fill(t string, args ...uint64) string {
	k := strings.Count(t, "%") - 2*strings.Count(t, "%%")
	vs := make([]any, min(k, len(args)))
	for i := range vs {
		vs[i] = args[i]
	}
	return fmt.Sprintf(t, vs...)
}

// line picks the i-th line's text from templates matching the image.
func (w *workload) line(i, at int64) (containerv1.LogStream, string) {
	r := func(k uint64) uint64 { return sim.Seed(fmt.Sprintf("%s/%d/%d", w.Handle, i, k)) }
	n := func(k uint64, mod uint64) uint64 { return r(k) % mod }
	img := strings.ToLower(w.spec.GetImage().GetRef())
	// Errors cluster where the load is high, like real incidents.
	load := sim.Bursty(w.seed(), time.UnixMilli(at), 40*time.Second)
	roll := float64(n(9, 1000)) / 1000
	if roll < 0.02+0.1*load {
		return containerv1.LogStream_LOG_STREAM_STDERR, fmt.Sprintf(errLines[n(1, uint64(len(errLines)))], 100+n(2, 4900))
	}
	if roll < 0.06+0.15*load {
		t := warnLines[n(1, uint64(len(warnLines)))]
		v := 50 + n(2, 950)
		if strings.Contains(t, "%%") {
			v = 80 + n(2, 20) // a percentage
		}
		return containerv1.LogStream_LOG_STREAM_STDERR, "WARN " + fill(t, v)
	}
	switch {
	case strings.Contains(img, "postgres") || strings.Contains(img, "mysql"):
		t := dbLines[n(1, uint64(len(dbLines)))]
		return containerv1.LogStream_LOG_STREAM_STDERR, "LOG:  " + fill(t, n(2, 400), n(3, 99))
	case strings.Contains(img, "redis") || strings.Contains(img, "valkey"):
		t := cacheLines[n(1, uint64(len(cacheLines)))]
		return containerv1.LogStream_LOG_STREAM_STDOUT, fill("1:M "+t, n(2, 250), n(3, 9999))
	case n(4, 3) == 0:
		t := appLines[n(1, uint64(len(appLines)))]
		return containerv1.LogStream_LOG_STREAM_STDOUT, "INFO " + fill(t, n(2, 900), n(3, 99))
	}
	status := []int{200, 200, 200, 200, 201, 204, 301, 304, 404, 500}[n(5, 10)]
	if status == 500 && load < 0.5 {
		status = 200
	}
	ms := 2 + int(float64(n(6, 40))*(1+4*load))
	return containerv1.LogStream_LOG_STREAM_STDOUT, fmt.Sprintf(`10.0.3.%d - "%s %s HTTP/1.1" %d %d %dms`,
		2+n(7, 200), methods[n(8, uint64(len(methods)))], paths[n(1, uint64(len(paths)))], status, 120+n(2, 9000), ms)
}

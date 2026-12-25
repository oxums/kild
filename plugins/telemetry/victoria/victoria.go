// Package victoria is o/victoria, Kild's default telemetry store (docs/09):
// VictoriaLogs for logs, VictoriaMetrics for metrics and VictoriaTraces for
// traces (P2, traces.go), single-node binaries
// (Apache-2.0) downloaded on demand and verified by core/helpers (install.go),
// and run as supervised child processes bound to 127.0.0.1.
//
// Live tail is served from Ingest itself: every record passes through this
// component, so tails see records with no polling and no delay.
package victoria

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/helpers"
	"github.com/lu2000luk/kild/core/slowhost"
	"github.com/lu2000luk/kild/core/telemetry/query"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
	"github.com/lu2000luk/kild/gen/kild/telemetry/v1/telemetryv1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "o/victoria"

// defaultURL is downloadURL's default: with it, core/helpers' own addresses count.
const defaultURL = "https://github.com/VictoriaMetrics/{repo}/releases/download/{version}/{asset}"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	Mode                   string   `json:"mode"`
	LogsRetentionDays      int      `json:"logsRetentionDays"`
	MetricsRetentionDays   int      `json:"metricsRetentionDays"`
	MaxDiskPercent         float64  `json:"maxDiskPercent"`
	MemoryPercent          int      `json:"memoryPercent"`
	LightMemoryMB          int      `json:"lightMemoryMB"`
	LogsPort               int      `json:"logsPort"`
	MetricsPort            int      `json:"metricsPort"`
	DataDir                string   `json:"dataDir"`
	BinDir                 string   `json:"binDir"`
	DownloadURL            string   `json:"downloadURL"`
	DownloadTimeoutSeconds int      `json:"downloadTimeoutSeconds"`
	LogsVersion            string   `json:"logsVersion"`
	MetricsVersion         string   `json:"metricsVersion"`
	LogsSha256             string   `json:"logsSha256"`
	MetricsSha256          string   `json:"metricsSha256"`
	StreamFields           []string `json:"streamFields"`
	DefaultLimit           int      `json:"defaultLimit"`
	MaxLimit               int      `json:"maxLimit"`
	MaxPointsPerSeries     int      `json:"maxPointsPerSeries"`
	QueryTimeoutSeconds    int      `json:"queryTimeoutSeconds"`
	ReadyWaitSeconds       int      `json:"readyWaitSeconds"`
	StartupGraceSeconds    int      `json:"startupGraceSeconds"`
	StopTimeoutSeconds     int      `json:"stopTimeoutSeconds"`
	RestartBackoffSeconds  int      `json:"restartBackoffSeconds"`
	KeepRunning            bool     `json:"keepRunning"`
	LogFileMB              int      `json:"logFileMB"`
	TailBuffer             int      `json:"tailBuffer"`
	ExtraLogsArgs          []string `json:"extraLogsArgs"`
	ExtraMetricsArgs       []string `json:"extraMetricsArgs"`
	// Traces (P2): VictoriaTraces.
	Traces              bool     `json:"traces"`
	TracesRetentionDays int      `json:"tracesRetentionDays"`
	TracesDiskShare     float64  `json:"tracesDiskShare"`
	TracesPort          int      `json:"tracesPort"`
	TracesVersion       string   `json:"tracesVersion"`
	TracesSha256        string   `json:"tracesSha256"`
	MaxTraceSpans       int      `json:"maxTraceSpans"`
	ExtraTracesArgs     []string `json:"extraTracesArgs"`
}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "VictoriaLogs + VictoriaMetrics",
  "properties": {
    "mode": {"type": "string", "enum": ["standard", "light"], "default": "standard", "title": "Memory mode",
      "description": "Light caps each store's caches at a fixed size (lightMemoryMB) and limits concurrent queries, for 1-2 GB servers.", "x-ui": {"group": "Resources", "order": 1, "widget": "radio"}},
    "logsRetentionDays": {"type": "integer", "default": 90, "minimum": 1, "maximum": 36500, "title": "Keep logs for", "x-ui": {"group": "Retention", "order": 2, "unit": "days"}},
    "metricsRetentionDays": {"type": "integer", "default": 90, "minimum": 1, "maximum": 36500, "title": "Keep metrics for", "x-ui": {"group": "Retention", "order": 3, "unit": "days"}},
    "maxDiskPercent": {"type": "number", "default": 10, "minimum": 0, "maximum": 100, "title": "Disk cap",
      "description": "Share of the data disk telemetry may use. Logs are dropped (oldest first) to stay under it; metrics only expire by age. 0: no cap.", "x-ui": {"group": "Retention", "order": 4, "unit": "%"}},
    "memoryPercent": {"type": "integer", "default": 25, "minimum": 1, "maximum": 100, "title": "Cache memory (standard mode)",
      "description": "Share of the server's memory each store may use for caches in standard mode.", "x-ui": {"group": "Resources", "order": 5, "unit": "%", "advanced": true}},
    "lightMemoryMB": {"type": "integer", "default": 64, "minimum": 16, "maximum": 65536, "title": "Cache memory (light mode)",
      "description": "Cache size per store in light mode.", "x-ui": {"group": "Resources", "order": 6, "unit": "MB", "advanced": true}},
    "logsPort": {"type": "integer", "default": 9428, "minimum": 1, "maximum": 65535, "title": "VictoriaLogs port", "description": "Bound to 127.0.0.1 only.", "x-ui": {"group": "Network", "order": 10, "advanced": true}},
    "metricsPort": {"type": "integer", "default": 8428, "minimum": 1, "maximum": 65535, "title": "VictoriaMetrics port", "description": "Bound to 127.0.0.1 only.", "x-ui": {"group": "Network", "order": 11, "advanced": true}},
    "dataDir": {"type": "string", "default": "", "title": "Data directory", "description": "Empty: the component's state directory (under the Kild data directory, /var/lib/kild/components/...).", "x-ui": {"group": "Storage", "order": 20, "advanced": true}},
    "binDir": {"type": "string", "default": "", "title": "Binary directory", "description": "Where the programs are kept, one folder per version. Empty: with Kild's other helper programs (helpers.dir). Programs an earlier version of Kild put into bin/ in the state directory are used from there.", "x-ui": {"group": "Storage", "order": 21, "advanced": true}},
    "downloadURL": {"type": "string", "default": "https://github.com/VictoriaMetrics/{repo}/releases/download/{version}/{asset}", "title": "Download address",
      "description": "Template with {repo}, {version} and {asset}; point it at a mirror for offline installs, or set helpers.mirror for everything Kild downloads. Checksums are verified either way.", "x-ui": {"group": "Install", "order": 30, "advanced": true}},
    "downloadTimeoutSeconds": {"type": "integer", "default": 600, "minimum": 10, "maximum": 86400, "title": "Download timeout", "x-ui": {"group": "Install", "order": 31, "unit": "s", "advanced": true}},
    "logsVersion": {"type": "string", "default": "v1.56.0", "title": "VictoriaLogs version", "x-ui": {"group": "Install", "order": 32, "advanced": true}},
    "metricsVersion": {"type": "string", "default": "v1.158.0", "title": "VictoriaMetrics version", "x-ui": {"group": "Install", "order": 33, "advanced": true}},
    "logsSha256": {"type": "string", "default": "", "title": "VictoriaLogs tarball sha256", "description": "Needed only for a version this Kild release does not pin.", "x-ui": {"group": "Install", "order": 34, "advanced": true}},
    "metricsSha256": {"type": "string", "default": "", "title": "VictoriaMetrics tarball sha256", "description": "Needed only for a version this Kild release does not pin.", "x-ui": {"group": "Install", "order": 35, "advanced": true}},
    "streamFields": {"type": "array", "items": {"type": "string"}, "default": ["project", "environment", "service", "deployment", "replica", "stream"], "title": "Log stream fields",
      "description": "Labels that identify a log stream in VictoriaLogs. Keep them low-cardinality (never request paths or user ids).", "x-ui": {"group": "Queries", "order": 40, "widget": "tags", "advanced": true}},
    "defaultLimit": {"type": "integer", "default": 100, "minimum": 1, "maximum": 100000, "title": "Default search page size", "x-ui": {"group": "Queries", "order": 41, "advanced": true}},
    "maxLimit": {"type": "integer", "default": 10000, "minimum": 1, "maximum": 1000000, "title": "Largest search page", "x-ui": {"group": "Queries", "order": 42, "advanced": true}},
    "maxPointsPerSeries": {"type": "integer", "default": 11000, "minimum": 10, "maximum": 1000000, "title": "Most points per series", "x-ui": {"group": "Queries", "order": 43, "advanced": true}},
    "queryTimeoutSeconds": {"type": "integer", "default": 30, "minimum": 1, "maximum": 3600, "title": "Query timeout", "x-ui": {"group": "Queries", "order": 44, "unit": "s", "advanced": true}},
    "readyWaitSeconds": {"type": "integer", "default": 10, "minimum": 0, "maximum": 600, "title": "Wait for start", "description": "How long a call waits for the stores to finish starting before it fails.", "x-ui": {"group": "Process", "order": 50, "unit": "s", "advanced": true}},
    "startupGraceSeconds": {"type": "integer", "default": 900, "minimum": 10, "maximum": 86400, "title": "Startup grace",
      "description": "How long downloading and starting may take before the component reports itself unhealthy.", "x-ui": {"group": "Process", "order": 51, "unit": "s", "advanced": true}},
    "stopTimeoutSeconds": {"type": "integer", "default": 30, "minimum": 1, "maximum": 600, "title": "Stop timeout", "description": "How long a store gets to shut down cleanly before it is killed.", "x-ui": {"group": "Process", "order": 52, "unit": "s", "advanced": true}},
    "restartBackoffSeconds": {"type": "integer", "default": 30, "minimum": 1, "maximum": 3600, "title": "Restart backoff cap", "x-ui": {"group": "Process", "order": 53, "unit": "s", "advanced": true}},
    "keepRunning": {"type": "boolean", "default": false, "title": "Keep stores running when stopped",
      "description": "Leave VictoriaLogs and VictoriaMetrics running when this component stops; they are adopted when it starts again.", "x-ui": {"group": "Process", "order": 54, "advanced": true}},
    "logFileMB": {"type": "integer", "default": 10, "minimum": 1, "maximum": 10000, "title": "Store log file size", "description": "Each store's own output file is emptied at start past this size.", "x-ui": {"group": "Process", "order": 55, "unit": "MB", "advanced": true}},
    "tailBuffer": {"type": "integer", "default": 1024, "minimum": 16, "maximum": 1000000, "title": "Live tail buffer", "description": "Records queued per live tail; a slower reader misses records rather than slowing ingestion.", "x-ui": {"group": "Queries", "order": 45, "advanced": true}},
    "extraLogsArgs": {"type": "array", "items": {"type": "string"}, "default": [], "title": "Extra VictoriaLogs flags", "x-ui": {"group": "Process", "order": 56, "widget": "tags", "advanced": true}},
    "extraMetricsArgs": {"type": "array", "items": {"type": "string"}, "default": [], "title": "Extra VictoriaMetrics flags", "x-ui": {"group": "Process", "order": 57, "widget": "tags", "advanced": true}},
    "traces": {"type": "boolean", "default": true, "title": "Store traces",
      "description": "Run VictoriaTraces for OpenTelemetry traces. Off saves its memory on small servers; trace views then say traces are off.", "x-ui": {"group": "Traces", "order": 60}},
    "tracesRetentionDays": {"type": "integer", "default": 90, "minimum": 1, "maximum": 36500, "title": "Keep traces for", "x-ui": {"group": "Retention", "order": 3, "unit": "days"}},
    "tracesDiskShare": {"type": "number", "default": 20, "minimum": 1, "maximum": 90, "title": "Traces' share of the disk cap",
      "description": "Part of the disk cap reserved for traces (oldest days dropped first past it); logs get what metrics and traces leave.", "x-ui": {"group": "Retention", "order": 5, "unit": "%", "advanced": true}},
    "tracesPort": {"type": "integer", "default": 10428, "minimum": 1, "maximum": 65535, "title": "VictoriaTraces port", "description": "Bound to 127.0.0.1 only.", "x-ui": {"group": "Network", "order": 12, "advanced": true}},
    "tracesVersion": {"type": "string", "default": "v0.13.0", "title": "VictoriaTraces version", "x-ui": {"group": "Install", "order": 36, "advanced": true}},
    "tracesSha256": {"type": "string", "default": "", "title": "VictoriaTraces tarball sha256", "description": "Needed only for a version this Kild release does not pin.", "x-ui": {"group": "Install", "order": 37, "advanced": true}},
    "maxTraceSpans": {"type": "integer", "default": 10000, "minimum": 100, "maximum": 1000000, "title": "Most spans read per trace query",
      "description": "Bounds GetTrace and SearchTraces so one huge trace cannot exhaust memory.", "x-ui": {"group": "Queries", "order": 46, "advanced": true}},
    "extraTracesArgs": {"type": "array", "items": {"type": "string"}, "default": [], "title": "Extra VictoriaTraces flags", "x-ui": {"group": "Process", "order": 58, "widget": "tags", "advanced": true}}
  }
}`)

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	s := &store{env: env, tails: map[chan *telemetryv1.LogRecord]*query.Filter{}, ready: make(chan struct{}), tracesReady: make(chan struct{})}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "telemetry", Version: "0.1.0", DisplayName: "VictoriaLogs + VictoriaMetrics", Icon: "chart",
			Description:    "Kild's default telemetry store: VictoriaLogs and VictoriaMetrics, downloaded and run on this server. Small, fast, and kept within a disk cap.",
			DocsURL:        "https://docs.victoriametrics.com/victorialogs/",
			Contracts:      map[string][]string{"telemetry": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1,
			Provides: []string{"logs", "metrics"},
		},
		Validate:  validate,
		Configure: s.configure,
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(telemetryv1connect.NewTelemetryServiceHandler(s, opts...))
		},
		Health: s.health,
		Close:  s.close,
	}, nil
}

func validate(_ context.Context, raw json.RawMessage, binding bool) *componentv1.Diagnostics {
	d := &componentv1.Diagnostics{}
	if binding {
		return d
	}
	var c Config
	if json.Unmarshal(raw, &c) == nil && c.LogsPort != 0 && c.LogsPort == c.MetricsPort {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/metricsPort", Code: "conflict", Message: "VictoriaLogs and VictoriaMetrics need different ports."})
	}
	if c.Traces && c.TracesPort != 0 && (c.TracesPort == c.LogsPort || c.TracesPort == c.MetricsPort) {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/tracesPort", Code: "conflict", Message: "VictoriaTraces needs a port of its own (not the logs or metrics port)."})
	}
	if why := platformError(helpers.Default(), &c); why != "" {
		d.Warnings = append(d.Warnings, &componentv1.FieldError{Path: "", Code: "platform", Message: why})
	}
	return d
}

// supervisors maps a data directory to the store supervising it in this
// process, so an in-process restart takes the children over instead of
// fighting the old supervisor for them.
var supervisors sync.Map // dataDir → *store

type store struct {
	telemetryv1connect.UnimplementedTelemetryServiceHandler
	env *sdk.Env
	cfg sdk.Config[Config]

	dataDir     string
	logs, mets  *child
	traces      *child // nil when traces are off
	inst        *installer
	cancel      context.CancelFunc
	ready       chan struct{} // logs and metrics serve
	tracesReady chan struct{} // VictoriaTraces serves (never closed when traces are off)
	started     time.Time
	failed      atomic.Value // string: a setup error that retrying will not fix soon

	seq          atomic.Uint64 // sub-millisecond tie breaker for stored times
	dirtyLogs    atomic.Bool
	dirtyMetrics atomic.Bool
	dirtyTraces  atomic.Bool

	mu    sync.Mutex
	tails map[chan *telemetryv1.LogRecord]*query.Filter
	stop  sync.Once
}

func (s *store) configure(_ context.Context, raw json.RawMessage) error {
	c, err := s.cfg.Set(raw)
	if err != nil {
		return err
	}
	if why := platformError(helpers.Default(), c); why != "" {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New(why))
	}
	if s.cancel != nil {
		return nil // not live-reloadable: the host restarts the component for a new config
	}
	s.dataDir = c.DataDir
	if s.dataDir == "" {
		if s.env.StateDir == "" {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("no data directory: set dataDir (the host gave this component no state directory)"))
		}
		s.dataDir = s.env.StateDir
	}
	binDir := c.BinDir
	if binDir == "" {
		binDir = filepath.Join(s.dataDir, "bin")
	}
	for _, d := range []string{s.dataDir, binDir} {
		if d == binDir && c.BinDir == "" {
			continue // only looked at: core/helpers keeps the programs
		}
		if err := os.MkdirAll(d, 0o750); err != nil {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("create %s: %w (check the directory's owner and free space, or set dataDir/binDir)", d, err))
		}
	}
	s.inst = &installer{m: helpers.Default(), dir: binDir, ownDir: c.BinDir != "", urlTmpl: c.DownloadURL, timeout: time.Duration(c.DownloadTimeoutSeconds) * time.Second, log: s.env.Logger}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel, s.started = cancel, time.Now()
	if old, ok := supervisors.Swap(s.dataDir, s); ok && old.(*store) != s {
		old.(*store).release()
	}
	go s.boot(ctx, c)
	return nil
}

// release stops supervising without stopping the processes (another store took over).
func (s *store) release() {
	s.stop.Do(func() {
		if s.cancel != nil {
			s.cancel()
		}
	})
}

// boot downloads what is missing and starts (or adopts) both stores.
func (s *store) boot(ctx context.Context, c *Config) {
	logs, metrics, traces := programs(c)
	var metricsBin, tracesBin string
	logsBin, err := s.inst.ensure(ctx, logs)
	if err == nil {
		metricsBin, err = s.inst.ensure(ctx, metrics)
	}
	if err == nil && c.Traces {
		tracesBin, err = s.inst.ensure(ctx, traces)
	}
	if err == nil {
		s.inst.progress.Store("")
		s.startChildren(ctx, c, logsBin, metricsBin, tracesBin)
		return
	}
	if ctx.Err() == nil {
		s.failed.Store(err.Error())
		s.env.Logger.Error("o/victoria could not install its stores", "err", err)
	}
}

func (s *store) startChildren(ctx context.Context, c *Config, logsBin, metricsBin, tracesBin string) {
	logsDir, metricsDir, tracesDir := filepath.Join(s.dataDir, "logs"), filepath.Join(s.dataDir, "metrics"), filepath.Join(s.dataDir, "traces")
	var memFlags []string
	var env []string
	if c.Mode == "light" {
		memFlags = []string{fmt.Sprintf("-memory.allowedBytes=%dMiB", c.LightMemoryMB), "-search.maxConcurrentRequests=2"}
		env = []string{"GOGC=50"} // trade a little CPU for a smaller heap on small hosts
	} else {
		memFlags = []string{fmt.Sprintf("-memory.allowedPercent=%d", c.MemoryPercent)}
	}
	logsArgs := append([]string{
		fmt.Sprintf("-httpListenAddr=127.0.0.1:%d", c.LogsPort), "-storageDataPath=" + logsDir,
		fmt.Sprintf("-retentionPeriod=%dd", c.LogsRetentionDays), "-loggerLevel=WARN",
	}, memFlags...)
	tracesArgs := append([]string{
		fmt.Sprintf("-httpListenAddr=127.0.0.1:%d", c.TracesPort), "-storageDataPath=" + tracesDir,
		fmt.Sprintf("-retentionPeriod=%dd", c.TracesRetentionDays), "-loggerLevel=WARN",
	}, memFlags...)
	// D18: one cap for all telemetry. VictoriaMetrics has no size limit, so
	// traces get their share and logs what the cap leaves after metrics and
	// traces, measured at each start.
	if total := diskTotal(s.dataDir); total > 0 && c.MaxDiskPercent > 0 {
		capBytes := uint64(float64(total) * c.MaxDiskPercent / 100)
		used := dirSize(metricsDir)
		if tracesBin != "" {
			tracesCap := max(uint64(float64(capBytes)*c.TracesDiskShare/100), 128<<20)
			tracesArgs = append(tracesArgs, fmt.Sprintf("-retention.maxDiskSpaceUsageBytes=%d", tracesCap))
			used += tracesCap
		}
		logsCap := uint64(256 << 20) // floor: logs must keep working when metrics alone exceed the cap
		if capBytes > used+logsCap {
			logsCap = capBytes - used
		}
		logsArgs = append(logsArgs, fmt.Sprintf("-retention.maxDiskSpaceUsageBytes=%d", logsCap))
	}
	metricsArgs := append([]string{
		fmt.Sprintf("-httpListenAddr=127.0.0.1:%d", c.MetricsPort), "-storageDataPath=" + metricsDir,
		fmt.Sprintf("-retentionPeriod=%dd", c.MetricsRetentionDays), "-loggerLevel=WARN",
		"-search.latencyOffset=0s", // points are queryable as soon as they are flushed
	}, memFlags...)
	mk := func(name, bin string, port int, args []string) *child {
		return &child{name: name, bin: bin, args: args, env: env, addr: fmt.Sprintf("127.0.0.1:%d", port),
			pidFile: filepath.Join(s.dataDir, name+".pid"), logFile: filepath.Join(s.dataDir, name+".log"), logMax: int64(c.LogFileMB) << 20,
			log: s.env.Logger, stopWait: time.Duration(c.StopTimeoutSeconds) * time.Second, backoffMax: time.Duration(c.RestartBackoffSeconds) * time.Second}
	}
	s.mu.Lock()
	s.logs = mk("victoria-logs", logsBin, c.LogsPort, append(logsArgs, c.ExtraLogsArgs...))
	s.mets = mk("victoria-metrics", metricsBin, c.MetricsPort, append(metricsArgs, c.ExtraMetricsArgs...))
	if tracesBin != "" {
		s.traces = mk("victoria-traces", tracesBin, c.TracesPort, append(tracesArgs, c.ExtraTracesArgs...))
	}
	logs, mets, traces := s.logs, s.mets, s.traces
	s.mu.Unlock()
	lr, mr := make(chan struct{}), make(chan struct{})
	go logs.run(ctx, lr)
	go mets.run(ctx, mr)
	// Traces are not waited for: a VictoriaTraces that cannot start (its port
	// taken, say) must not hold back logs and metrics. Trace calls check it.
	if traces != nil {
		go traces.run(ctx, s.tracesReady)
	}
	for _, ch := range []chan struct{}{lr, mr} {
		select {
		case <-ctx.Done():
			return
		case <-ch:
		}
	}
	close(s.ready)
	s.env.Logger.Info("o/victoria is serving", "logs", logs.addr, "metrics", mets.addr, "traces", traces != nil, "data", s.dataDir)
}

func (s *store) close() {
	if cur, ok := supervisors.Load(s.dataDir); ok && cur.(*store) == s {
		supervisors.Delete(s.dataDir)
	} else if ok {
		return // a newer store supervises these processes
	}
	s.release()
	all := s.children()
	if len(all) == 0 || s.cfg.Get().KeepRunning {
		return
	}
	var wg sync.WaitGroup
	for _, c := range all {
		wg.Add(1)
		go func() { defer wg.Done(); c.stop() }()
	}
	wg.Wait()
}

// state says why the store cannot serve yet ("" = ready).
func (s *store) state() string {
	select {
	case <-s.ready:
		return ""
	default:
	}
	if f, _ := s.failed.Load().(string); f != "" {
		return f
	}
	if s.inst != nil {
		if p, _ := s.inst.progress.Load().(string); p != "" {
			return p
		}
	}
	for _, c := range s.children() {
		if c.status() != "" {
			return c.status()
		}
	}
	return "starting VictoriaLogs, VictoriaMetrics and VictoriaTraces"
}

func (s *store) health(ctx context.Context) error {
	// A store that failed to start is reported first: its port may answer
	// /health for another program. Traces are left out: a failing health check
	// restarts the component, which takes logs and metrics down and cannot
	// free a port; trace calls report why VictoriaTraces is down instead.
	s.mu.Lock()
	core := []*child{s.logs, s.mets}
	s.mu.Unlock()
	if core[0] == nil {
		core = nil // not started yet
	}
	failing := ""
	for _, c := range core {
		if why := c.status(); why != "" {
			failing = c.name + ": " + why
			break
		}
	}
	if why := s.state(); why != "" {
		if f, _ := s.failed.Load().(string); f == "" && failing == "" && time.Since(s.started) < slowhost.Stretch(nil, time.Duration(s.cfg.Get().StartupGraceSeconds)*time.Second) {
			return nil // still downloading or starting: calls wait (readyWaitSeconds)
		}
		return errors.New(firstNonEmpty(failing, why))
	}
	if failing != "" {
		return errors.New(failing)
	}
	for _, c := range core {
		if err := c.healthy(ctx); err != nil {
			return fmt.Errorf("%s is not answering on %s: %w", c.name, c.addr, err)
		}
	}
	return nil
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// waitReady blocks until the stores serve, readyWaitSeconds pass, or ctx ends.
func (s *store) waitReady(ctx context.Context) error {
	select {
	case <-s.ready:
		return nil
	default:
	}
	t := time.NewTimer(time.Duration(s.cfg.Get().ReadyWaitSeconds) * time.Second)
	defer t.Stop()
	select {
	case <-s.ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("o/victoria is not ready: %s", s.state()))
	}
}

// ---- HTTP to the stores ----

func (s *store) do(ctx context.Context, method, addr, path string, form url.Values, body io.Reader, ctype string) (*http.Response, error) {
	u := "http://" + addr + path
	if form != nil && method == http.MethodGet {
		u += "?" + form.Encode()
	}
	if form != nil && method == http.MethodPost && body == nil {
		body, ctype = strings.NewReader(form.Encode()), "application/x-www-form-urlencoded"
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("%s: %w", addr, err))
	}
	if res.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		_ = res.Body.Close() // error path
		code := connect.CodeInternal
		if res.StatusCode == http.StatusBadRequest {
			code = connect.CodeInvalidArgument
		}
		return nil, connect.NewError(code, fmt.Errorf("%s%s answered %s: %s", addr, path, res.Status, strings.TrimSpace(string(b))))
	}
	return res, nil
}

func (s *store) queryCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, time.Duration(s.cfg.Get().QueryTimeoutSeconds)*time.Second)
}

// flush makes recently ingested data searchable (both stores buffer it in
// memory for a few seconds otherwise). Only called when something was ingested.
func (s *store) flush(ctx context.Context, c *child, dirty *atomic.Bool) error {
	if !dirty.Swap(false) {
		return nil
	}
	res, err := s.do(ctx, http.MethodPost, c.addr, "/internal/force_flush", nil, nil, "")
	if err != nil {
		dirty.Store(true)
		return err
	}
	_ = res.Body.Close() // empty answer
	return nil
}

// ---- service ----

func (s *store) GetCapabilities(context.Context, *connect.Request[telemetryv1.GetCapabilitiesRequest]) (*connect.Response[telemetryv1.GetCapabilitiesResponse], error) {
	c := s.cfg.Get()
	days := max(c.LogsRetentionDays, c.MetricsRetentionDays)
	return connect.NewResponse(&telemetryv1.GetCapabilitiesResponse{Capabilities: &telemetryv1.Capabilities{
		Logs: true, Metrics: true, Traces: c.Traces, MaxRetentionMs: int64(days) * 24 * 3600 * 1000,
		LogsRetentionMs: int64(c.LogsRetentionDays) * 24 * 3600 * 1000, MetricsRetentionMs: int64(c.MetricsRetentionDays) * 24 * 3600 * 1000,
	}}), nil
}

func (s *store) Validate(_ context.Context, req *connect.Request[telemetryv1.ValidateRequest]) (*connect.Response[telemetryv1.ValidateResponse], error) {
	d := &componentv1.Diagnostics{}
	if _, err := query.Parse(req.Msg.Query); err != nil {
		var se *query.SyntaxError
		if errors.As(err, &se) {
			d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/" + strconv.Itoa(se.Offset), Code: "syntax", Message: se.Msg})
		}
	}
	return connect.NewResponse(&telemetryv1.ValidateResponse{Diagnostics: d}), nil
}

func badQuery(err error) error {
	return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("query %w", err))
}

func (s *store) Ingest(ctx context.Context, req *connect.Request[telemetryv1.IngestRequest]) (*connect.Response[telemetryv1.IngestResponse], error) {
	if len(req.Msg.Otlp) > 0 {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("raw OTLP is not accepted by o/victoria yet; send logs and metrics records"))
	}
	if err := s.waitReady(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := s.queryCtx(ctx)
	defer cancel()
	res := &telemetryv1.IngestResponse{}
	now := time.Now().UnixMilli()
	var lb bytes.Buffer
	var accepted []*telemetryv1.LogRecord
	for _, r := range req.Msg.Logs {
		if r.Body == "" && len(r.Attributes) == 0 {
			res.Rejected++
			continue
		}
		if r.TimeMs == 0 {
			r.TimeMs = now
		}
		if r.Level == "" {
			r.Level = "info"
		}
		// A unique nanosecond time per record keeps the keyset cursor exact
		// when many records share a millisecond.
		fields := map[string]any{"_time": r.TimeMs*1e6 + int64(s.seq.Add(1)%1e6), "_msg": r.Body, "level": r.Level}
		if r.TraceId != "" {
			fields["trace_id"] = r.TraceId
		}
		for k, v := range r.Labels {
			if !strings.HasPrefix(k, "_") && k != "level" && k != "trace_id" {
				fields[k] = v
			}
		}
		for k, v := range r.Attributes {
			fields[attrPrefix+k] = v
		}
		b, _ := json.Marshal(fields)
		lb.Write(b)
		lb.WriteByte('\n')
		accepted = append(accepted, r)
	}
	if len(accepted) > 0 {
		q := url.Values{"_stream_fields": {strings.Join(s.cfg.Get().StreamFields, ",")}, "_msg_field": {"_msg"}, "_time_field": {"_time"}}
		r, err := s.do(ctx, http.MethodPost, s.logs.addr, "/insert/jsonline?"+q.Encode(), nil, &lb, "application/stream+json")
		if err != nil {
			return nil, err
		}
		_ = r.Body.Close() // empty answer
		s.dirtyLogs.Store(true)
		s.fanOut(accepted)
	}
	if len(req.Msg.Spans) > 0 {
		n, rejected, err := s.ingestSpans(ctx, req.Msg.Spans)
		if err != nil {
			return nil, err
		}
		res.Accepted += uint64(n)
		res.Rejected += uint64(rejected)
	}
	var mb bytes.Buffer
	points := 0
	for _, p := range req.Msg.Metrics {
		if p.Name == "" || math.IsNaN(p.Value) || math.IsInf(p.Value, 0) {
			res.Rejected++
			continue
		}
		if p.TimeMs == 0 {
			p.TimeMs = now
		}
		metric := map[string]string{"__name__": metricName(p.Name)}
		for k, v := range p.Labels {
			if v != "" {
				metric[labelName(k)] = v
			}
		}
		b, _ := json.Marshal(map[string]any{"metric": metric, "values": []float64{p.Value}, "timestamps": []int64{p.TimeMs}})
		mb.Write(b)
		mb.WriteByte('\n')
		points++
	}
	if points > 0 {
		r, err := s.do(ctx, http.MethodPost, s.mets.addr, "/api/v1/import", nil, &mb, "application/json")
		if err != nil {
			return nil, err
		}
		_ = r.Body.Close() // empty answer
		s.dirtyMetrics.Store(true)
	}
	res.Accepted += uint64(len(accepted) + points)
	return connect.NewResponse(res), nil
}

func (s *store) fanOut(recs []*telemetryv1.LogRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range recs {
		for ch, f := range s.tails {
			if f.MatchLog(r) {
				select {
				case ch <- r:
				default: // a slow tail misses records rather than blocking ingestion
				}
			}
		}
	}
}

// stored is one record as VictoriaLogs returns it, with its exact time.
type stored struct {
	ns  int64
	rec *telemetryv1.LogRecord
}

func parseRecord(line []byte) (stored, error) {
	var m map[string]any
	if err := json.Unmarshal(line, &m); err != nil {
		return stored{}, err
	}
	str := func(v any) string {
		switch x := v.(type) {
		case string:
			return x
		case nil:
			return ""
		default:
			b, _ := json.Marshal(x)
			return string(b)
		}
	}
	t, err := time.Parse(time.RFC3339Nano, str(m["_time"]))
	if err != nil {
		return stored{}, fmt.Errorf("record time %q: %w", m["_time"], err)
	}
	r := &telemetryv1.LogRecord{TimeMs: t.UnixMilli(), Body: str(m["_msg"]), Level: str(m["level"]), TraceId: str(m["trace_id"]),
		Labels: map[string]string{}, Attributes: map[string]string{}}
	for k, v := range m {
		switch {
		case strings.HasPrefix(k, "_"), k == "level", k == "trace_id":
		case strings.HasPrefix(k, attrPrefix):
			r.Attributes[strings.TrimPrefix(k, attrPrefix)] = str(v)
		default:
			r.Labels[k] = str(v)
		}
	}
	return stored{ns: t.UnixNano(), rec: r}, nil
}

// search runs a LogsQL query and returns records in result order.
func (s *store) search(ctx context.Context, form url.Values, ascending bool) ([]stored, error) {
	if err := s.flush(ctx, s.logs, &s.dirtyLogs); err != nil {
		return nil, err
	}
	res, err := s.do(ctx, http.MethodPost, s.logs.addr, "/select/logsql/query", form, nil, "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }() // read side
	var out []stored
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 64<<10), 64<<20)
	for sc.Scan() {
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		r, err := parseRecord(sc.Bytes())
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		out = append(out, r)
	}
	if err := sc.Err(); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("reading VictoriaLogs' answer: %w", err))
	}
	sort.SliceStable(out, func(i, j int) bool {
		if ascending {
			return out[i].ns < out[j].ns
		}
		return out[i].ns > out[j].ns
	})
	return out, nil
}

func rfc(ns int64) string { return time.Unix(0, ns).UTC().Format(time.RFC3339Nano) }

func (s *store) SearchLogs(ctx context.Context, req *connect.Request[telemetryv1.SearchLogsRequest]) (*connect.Response[telemetryv1.SearchLogsResponse], error) {
	f, err := query.Parse(req.Msg.Query)
	if err != nil {
		return nil, badQuery(err)
	}
	cur, err := query.ParseCursor(req.Msg.Cursor)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if err := s.waitReady(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := s.queryCtx(ctx)
	defer cancel()
	c := s.cfg.Get()
	limit := int(req.Msg.Limit)
	if limit <= 0 {
		limit = c.DefaultLimit
	}
	limit = min(limit, c.MaxLimit)
	start, end := req.Msg.StartMs*1e6, req.Msg.EndMs*1e6
	if req.Msg.EndMs == 0 {
		end = time.Now().Add(time.Second).UnixNano()
	}
	// Keyset: continue from the cursor's time, skipping the records at that
	// exact time already returned (end is exclusive, start inclusive).
	if cur.N > 0 {
		if req.Msg.Ascending {
			start = max(start, cur.TimeNs)
		} else {
			end = min(end, cur.TimeNs+1)
		}
	}
	form := url.Values{"query": {logsQL(f)}, "limit": {strconv.Itoa(limit + 1)}, "end": {rfc(end)}}
	if start > 0 {
		form.Set("start", rfc(start))
	}
	if cur.N > 0 {
		form.Set("offset", strconv.Itoa(cur.N))
	}
	if req.Msg.Ascending {
		form.Set("sort_direction", "asc")
	}
	recs, err := s.search(ctx, form, req.Msg.Ascending)
	if err != nil {
		return nil, err
	}
	out := &telemetryv1.SearchLogsResponse{}
	if len(recs) > limit {
		recs = recs[:limit]
		times := make([]int64, len(recs))
		for i, r := range recs {
			times[i] = r.ns
		}
		out.NextCursor = cur.Next(times).String()
	}
	for _, r := range recs {
		out.Records = append(out.Records, r.rec)
	}
	return connect.NewResponse(out), nil
}

func (s *store) TailLogs(ctx context.Context, req *connect.Request[telemetryv1.TailLogsRequest], stream *connect.ServerStream[telemetryv1.TailLogsResponse]) error {
	f, err := query.Parse(req.Msg.Query)
	if err != nil {
		return badQuery(err)
	}
	if err := s.waitReady(ctx); err != nil {
		return err
	}
	ch := make(chan *telemetryv1.LogRecord, s.cfg.Get().TailBuffer)
	s.mu.Lock()
	s.tails[ch] = f // before the backfill read, so no record falls between
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.tails, ch)
		s.mu.Unlock()
	}()
	seen := map[*telemetryv1.LogRecord]bool{}
	var lastMs int64
	lastBodies := map[string]bool{}
	if n := req.Msg.Backfill; n > 0 {
		qctx, cancel := s.queryCtx(ctx)
		recs, err := s.search(qctx, url.Values{"query": {logsQL(f)}, "limit": {strconv.Itoa(int(n))}, "end": {rfc(time.Now().Add(time.Second).UnixNano())}}, true)
		cancel()
		if err != nil {
			return err
		}
		if len(recs) > 0 {
			batch := make([]*telemetryv1.LogRecord, len(recs))
			for i, r := range recs {
				batch[i] = r.rec
			}
			lastMs = batch[len(batch)-1].TimeMs
			for _, r := range batch {
				if r.TimeMs == lastMs {
					lastBodies[r.Body] = true
				}
			}
			if err := stream.Send(&telemetryv1.TailLogsResponse{Records: batch}); err != nil {
				return err
			}
		}
	}
	// Records queued while the backfill ran may also be in it.
	fresh := func(r *telemetryv1.LogRecord) bool {
		if seen[r] || r.TimeMs < lastMs || (r.TimeMs == lastMs && lastBodies[r.Body]) {
			return false
		}
		seen[r] = true
		return true
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case r := <-ch:
			var batch []*telemetryv1.LogRecord
			if fresh(r) {
				batch = append(batch, r)
			}
			for len(ch) > 0 {
				if r := <-ch; fresh(r) {
					batch = append(batch, r)
				}
			}
			if len(batch) == 0 {
				continue
			}
			clear(seen) // only the backfill overlap needs remembering
			lastMs = 0
			if err := stream.Send(&telemetryv1.TailLogsResponse{Records: batch}); err != nil {
				return err
			}
		}
	}
}

func (s *store) QueryMetrics(ctx context.Context, req *connect.Request[telemetryv1.QueryMetricsRequest]) (*connect.Response[telemetryv1.QueryMetricsResponse], error) {
	f, err := query.Parse(req.Msg.Query)
	if err != nil {
		return nil, badQuery(err)
	}
	sel, err := metricsQL(f)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	start, end, step := req.Msg.StartMs, req.Msg.EndMs, req.Msg.StepMs
	if end == 0 {
		end = time.Now().UnixMilli()
	}
	if end <= start {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("end must be after start"))
	}
	if step <= 0 {
		step = max(1, (end-start)/300)
	}
	if n := (end - start) / step; n > int64(s.cfg.Get().MaxPointsPerSeries) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%d points per series; raise step so there are at most %d (setting maxPointsPerSeries)", n, s.cfg.Get().MaxPointsPerSeries))
	}
	q, err := metricsExpr(sel, req.Msg, step)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if err := s.waitReady(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := s.queryCtx(ctx)
	defer cancel()
	if err := s.flush(ctx, s.mets, &s.dirtyMetrics); err != nil {
		return nil, err
	}
	sec := func(ms int64) string { return strconv.FormatFloat(float64(ms)/1000, 'f', 3, 64) }
	form := url.Values{"query": {q}, "start": {sec(start)}, "end": {sec(end)}, "step": {sec(step) + "s"}, "nocache": {"1"}}
	res, err := s.do(ctx, http.MethodPost, s.mets.addr, "/api/v1/query_range", form, nil, "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }() // read side
	var body struct {
		Data struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Values [][2]any          `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("reading VictoriaMetrics' answer: %w", err))
	}
	out := &telemetryv1.QueryMetricsResponse{Native: q}
	byName := map[string]string{} // sanitized group label → the name asked for
	for _, b := range req.Msg.By {
		byName[labelName(b)] = b
	}
	for _, r := range body.Data.Result {
		sr := &telemetryv1.Series{Name: r.Metric["__name__"], Labels: map[string]string{}}
		for k, v := range r.Metric {
			if n, ok := byName[k]; ok {
				k = n
			}
			if k != "__name__" {
				sr.Labels[k] = v
			}
		}
		if sr.Name == "" {
			sr.Name, _ = f.Metric()
		}
		for _, v := range r.Values {
			ts, _ := v[0].(float64)
			vs, _ := v[1].(string)
			val, err := strconv.ParseFloat(vs, 64)
			if err != nil {
				continue
			}
			sr.Points = append(sr.Points, &telemetryv1.Point{TimeMs: int64(math.Round(ts * 1000)), Value: val})
		}
		out.Series = append(out.Series, sr)
	}
	return connect.NewResponse(out), nil
}

func (s *store) Usage(ctx context.Context, _ *connect.Request[telemetryv1.UsageRequest]) (*connect.Response[telemetryv1.UsageResponse], error) {
	if err := s.waitReady(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := s.queryCtx(ctx)
	defer cancel()
	c := s.cfg.Get()
	out := &telemetryv1.UsageResponse{
		BytesUsed:   dirSize(filepath.Join(s.dataDir, "logs")) + dirSize(filepath.Join(s.dataDir, "metrics")) + dirSize(filepath.Join(s.dataDir, "traces")),
		RetentionMs: int64(c.LogsRetentionDays) * 24 * 3600 * 1000,
	}
	if err := s.flush(ctx, s.logs, &s.dirtyLogs); err != nil {
		return nil, err
	}
	form := url.Values{"query": {"* | stats count() as rows, min(_time) as oldest"}, "start": {rfc(time.Now().Add(-time.Duration(out.RetentionMs+86_400_000) * time.Millisecond).UnixNano())}}
	res, err := s.do(ctx, http.MethodPost, s.logs.addr, "/select/logsql/query", form, nil, "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }() // read side
	var row struct{ Rows, Oldest string }
	if err := json.NewDecoder(res.Body).Decode(&row); err != nil && !errors.Is(err, io.EOF) {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("reading VictoriaLogs' usage: %w", err))
	}
	out.Records, _ = strconv.ParseUint(row.Rows, 10, 64)
	if t, err := time.Parse(time.RFC3339Nano, row.Oldest); err == nil && out.Records > 0 {
		out.OldestRecordMs = t.UnixMilli()
	}
	return connect.NewResponse(out), nil
}

// dirSize sums the sizes of the files under dir (0 if it does not exist).
func dirSize(dir string) uint64 {
	var n uint64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // files vanish while the stores merge parts
		}
		if d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				n += uint64(info.Size())
			}
		}
		return nil
	})
	return n
}

package api

// A sandbox's metrics (D90): its workload's CPU, memory, network, disk I/O
// and processes, collected like a service's (core/telemetry maps the
// sandbox's labels). Live samples ride env.<id>.metrics with the sandbox id as
// resource id; this endpoint is the history (E2B's GET /sandboxes/{id}/metrics).

import (
	"context"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
)

// SandboxMetrics is a sandbox's metric history.
type SandboxMetrics struct {
	T        []int64   `json:"t" doc:"Sample times, ms since epoch (120 over the range)."`
	CPU      []float64 `json:"cpu" doc:"Cores in use."`
	Mem      []uint64  `json:"mem" doc:"Memory in use, bytes."`
	Rx       []uint64  `json:"rx" doc:"Network bytes/s received."`
	Tx       []uint64  `json:"tx" doc:"Network bytes/s sent."`
	IORead   []uint64  `json:"ioRead" doc:"Disk bytes/s read."`
	IOWrite  []uint64  `json:"ioWrite" doc:"Disk bytes/s written."`
	Pids     []uint32  `json:"pids" doc:"Processes and threads."`
	MemLimit uint64    `json:"memLimit" doc:"Its memory limit, bytes (0: not reported yet)."`
	Live     bool      `json:"live" doc:"It reported stats within telemetry.live.max_age."`
	Reason   string    `json:"reason,omitempty" doc:"Why there is no history, and what to do."`
}

func (s *Server) registerSandboxMetrics() {
	type in struct {
		ID    string `path:"id"`
		Range string `query:"range" default:"5m" enum:"1m,5m,10m,30m,1h" doc:"How far back."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "sandbox-metrics", Method: http.MethodGet, Path: "/v1/sandboxes/{id}/metrics", Tags: []string{"Sandboxes"},
		Summary:     "Metric history of a sandbox",
		Description: "CPU, memory, network, disk I/O and processes, 120 points over the range, from the telemetry store. Live samples arrive every telemetry.collect.stats_interval on env.<id>.metrics (resource id: the sandbox id)."},
		func(ctx context.Context, in *in) (*struct{ Body SandboxMetrics }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			sb, _, _, err := s.sandboxAccess(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			span, err := time.ParseDuration(in.Range)
			if err != nil {
				span = 5 * time.Minute
			}
			out := SandboxMetrics{T: []int64{}, CPU: []float64{}, Mem: []uint64{}, Rx: []uint64{}, Tx: []uint64{}, IORead: []uint64{}, IOWrite: []uint64{}, Pids: []uint32{}}
			now := time.Now()
			m, real, live := s.liveSample(sb.ID, now)
			out.Live, out.MemLimit = live, m.MemLimit
			if out.MemLimit == 0 {
				out.MemLimit = uint64(sb.MemoryBytes) //nolint:gosec // sizes are positive
			}
			const points = 120
			t, v, ok := s.storedSeries(ctx, sb.ID, span, points, "cpu", "memory", "net_rx_bps", "net_tx_bps", "io_read_bps", "io_write_bps", "pids")
			switch {
			case ok:
				out.T, out.CPU = t, v["cpu"]
				for i := range t {
					out.Mem = append(out.Mem, uint64(v["memory"][i]))
					out.Rx = append(out.Rx, uint64(v["net_rx_bps"][i]))
					out.Tx = append(out.Tx, uint64(v["net_tx_bps"][i]))
					out.IORead = append(out.IORead, uint64(v["io_read_bps"][i]))
					out.IOWrite = append(out.IOWrite, uint64(v["io_write_bps"][i]))
					out.Pids = append(out.Pids, uint32(v["pids"][i]))
				}
			case !real:
				out.Reason = "It has not reported stats since the server started. A running sandbox reports within telemetry.collect.discover_interval; a paused one reports nothing until it is resumed."
			default:
				out.Reason = "No telemetry store (o/*) answered, so there is no history: only live samples are shown. Add one in Settings → Components, or check telemetry.instance."
			}
			return &struct{ Body SandboxMetrics }{out}, nil
		})
}

package api

// A sandbox's metrics (D90): its workload's CPU, memory, network, disk I/O
// and processes, collected like a service's (core/telemetry maps the
// sandbox's labels). Live samples ride env.<id>.metrics with the sandbox id as
// resource id; this endpoint is the history (E2B's GET /sandboxes/{id}/metrics).

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/sandbox"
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
	Pids     []uint32  `json:"pids" doc:"Processes and threads (gVisor: the host threads of its sandbox kernel, not the processes inside)."`
	MemLimit uint64    `json:"memLimit" doc:"Its memory limit, bytes (0: not reported yet)."`
	Live     bool      `json:"live" doc:"It reported stats within telemetry.live.max_age."`
	Reason   string    `json:"reason,omitempty" doc:"Why there is no history, and what to do; commands to run are in backticks."`
}

func (s *Server) registerSandboxMetrics() {
	type in struct {
		ID    string `path:"id"`
		Range string `query:"range" default:"5m" enum:"1m,5m,10m,30m,1h" doc:"How far back."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "sandbox-metrics", Method: http.MethodGet, Path: "/v1/sandboxes/{id}/metrics", Tags: []string{"Sandboxes"},
		Summary:     "Metric history of a sandbox",
		Description: "CPU, memory, network, disk I/O and processes (on gVisor: the sandbox kernel's host threads), 120 points over the range, from the telemetry store (also for a paused sandbox, after a server restart). Live samples arrive every telemetry.collect.stats_interval on env.<id>.metrics (resource id: the sandbox id)."},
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
			// The store, not the in-memory live state: after a server restart a paused sandbox keeps its chart.
			t, v, ok := s.querySeries(ctx, sb.ID, span, points, "cpu", "memory", "net_rx_bps", "net_tx_bps", "io_read_bps", "io_write_bps", "pids")
			switch {
			case ok && (real || slices.ContainsFunc(v["memory"], func(x float64) bool { return x > 0 })): // a sample always has memory in use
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
				out.Reason = noStatsReason(sb)
			default:
				out.Reason = "No telemetry store (o/*) answered, so there is no history: only live samples are shown. Add one in Settings → Components, or check telemetry.instance."
			}
			return &struct{ Body SandboxMetrics }{out}, nil
		})
}

// noStatsReason says why a sandbox has neither live stats nor stored history in
// the range, by its state, and what to do; commands are in backticks (the UI
// gives each a copy button).
func noStatsReason(sb *sandbox.Sandbox) string {
	switch sb.State {
	case sandbox.StatePaused, sandbox.StatePausing:
		return "It is paused: nothing runs, so it reports no stats, and none were stored in this range. Resume it and readings start within telemetry.collect.stats_interval."
	case sandbox.StateStopped, sandbox.StateFailed:
		return "It has " + sb.State + ": its workload no longer runs, so it reports no stats, and none were stored in this range. Create another sandbox to measure one."
	case sandbox.StateCreating, sandbox.StateResuming:
		return "It is starting: its first reading arrives within telemetry.collect.discover_interval once it runs."
	}
	why := fmt.Sprintf("It is running on %s, but %s has sent no stats since the server started, so there is nothing to chart. ", sb.Backend, sb.Backend)
	if node, name, ok := deploy.ParseAgentID(sb.Backend); ok && node != "" {
		return why + "It runs on another node; check on Settings, Nodes that it is connected. On that machine, see that the agent lists " + name + " as serving: `sudo kild agent status`."
	} else if ok {
		return why + "The kild agent runs that backend; check that it lists " + sb.Backend + " as serving: `sudo kild agent status`. Its log says why it sends nothing: `sudo journalctl -u kild-agent -n 200`. The server logs each failed stats stream: `sudo journalctl -u kild -n 200`."
	}
	return why + "Check " + sb.Backend + " in Settings → Components (its state and log). The server logs each failed stats stream: `sudo journalctl -u kild -n 200`."
}

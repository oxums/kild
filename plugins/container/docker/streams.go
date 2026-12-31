package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/sdk/go/cutoff"
)

const logBatch = 500

// ---- Logs: GET /containers/{id}/logs ----

// lineSplitter turns stream chunks into timestamped entries (timestamps=1
// prefixes every line with RFC 3339 time and a space).
type lineSplitter struct {
	carry map[containerv1.LogStream][]byte
	out   []*containerv1.LogEntry
}

func (s *lineSplitter) add(st containerv1.LogStream, p []byte) {
	buf := append(s.carry[st], p...)
	for {
		i := bytes.IndexByte(buf, '\n')
		if i < 0 {
			break
		}
		s.line(st, buf[:i])
		buf = buf[i+1:]
	}
	s.carry[st] = append([]byte(nil), buf...)
}

func (s *lineSplitter) line(st containerv1.LogStream, l []byte) {
	text := strings.TrimSuffix(string(l), "\r")
	e := &containerv1.LogEntry{Stream: st, Text: text, TimeMs: time.Now().UnixMilli()}
	if ts, rest, ok := strings.Cut(text, " "); ok {
		if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			e.TimeMs, e.Text = t.UnixMilli(), rest
		}
	}
	s.out = append(s.out, e)
}

func (s *lineSplitter) flush() {
	for st, buf := range s.carry {
		if len(buf) > 0 {
			s.line(st, buf)
		}
		delete(s.carry, st)
	}
}

func (b *backend) Logs(ctx context.Context, req *connect.Request[containerv1.LogsRequest], stream *connect.ServerStream[containerv1.LogsResponse]) error {
	h, m := req.Msg.Handle, req.Msg
	b.mu.Lock()
	var sys []*containerv1.LogEntry
	for _, e := range b.sysLogs[h] {
		if e.TimeMs >= m.SinceMs {
			sys = append(sys, e)
		}
	}
	b.mu.Unlock()
	send := func(entries []*containerv1.LogEntry) error {
		for len(entries) > 0 {
			n := min(len(entries), logBatch)
			if err := stream.Send(&containerv1.LogsResponse{Entries: entries[:n]}); err != nil {
				return err
			}
			entries = entries[n:]
		}
		return nil
	}
	w, err := b.describe(ctx, h)
	if err != nil {
		if b.opWorkload(h) != nil { // pulling or failed before a container existed
			return send(sys)
		}
		return notFound(h, err)
	}
	cl, _ := b.conn()
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "timestamps": {"1"}, "tail": {"all"}}
	if m.TailLines > 0 {
		q.Set("tail", strconv.Itoa(int(m.TailLines)))
	}
	if m.SinceMs > 0 {
		q.Set("since", fmt.Sprintf("%d.%09d", m.SinceMs/1000, (m.SinceMs%1000)*1_000_000))
	}
	if m.Follow {
		q.Set("follow", "1")
	}
	res, err := cl.send(ctx, cl.stream, "GET", "/containers/"+url.PathEscape(h)+"/logs", q, nil, nil)
	if err != nil {
		return notFound(h, err)
	}
	defer func() { _ = res.Body.Close() }()
	sp := &lineSplitter{carry: map[containerv1.LogStream][]byte{}}
	if m.Follow {
		if err := send(sys); err != nil {
			return err
		}
	}
	chunk := func(st containerv1.LogStream, p []byte) error {
		sp.add(st, p)
		if m.Follow || len(sp.out) >= logBatch { // following: deliver as it arrives
			if err := send(sp.out); err != nil {
				return err
			}
			sp.out = nil
		}
		return nil
	}
	if w.Spec.GetProcess().GetTty() {
		buf := make([]byte, 32<<10)
		for {
			n, rerr := res.Body.Read(buf)
			if n > 0 {
				if err := chunk(containerv1.LogStream_LOG_STREAM_STDOUT, buf[:n]); err != nil {
					return err
				}
			}
			if rerr != nil {
				break
			}
		}
	} else {
		err = demux(res.Body, func(s byte, p []byte) error {
			st := containerv1.LogStream_LOG_STREAM_STDOUT
			if s == 2 {
				st = containerv1.LogStream_LOG_STREAM_STDERR
			}
			return chunk(st, p)
		})
		if err != nil && ctx.Err() == nil {
			return err
		}
	}
	sp.flush()
	out := sp.out
	if !m.Follow {
		out = append(sys, out...)
		sort.SliceStable(out, func(i, j int) bool { return out[i].TimeMs < out[j].TimeMs })
	}
	return send(out)
}

// ---- Stats: GET /containers/{id}/stats?stream=false ----

type statsDoc struct {
	Read      string `json:"read"`
	PidsStats struct {
		Current uint64 `json:"current"`
	} `json:"pids_stats"`
	CPUStats struct {
		CPUUsage struct {
			TotalUsage uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
		ThrottlingData struct {
			ThrottledTime uint64 `json:"throttled_time"`
		} `json:"throttling_data"`
	} `json:"cpu_stats"`
	MemoryStats struct {
		Usage uint64            `json:"usage"`
		Limit uint64            `json:"limit"`
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
	Networks map[string]struct {
		RxBytes uint64 `json:"rx_bytes"`
		TxBytes uint64 `json:"tx_bytes"`
	} `json:"networks"`
	BlkioStats struct {
		IOServiceBytesRecursive []struct {
			Op    string `json:"op"`
			Value uint64 `json:"value"`
		} `json:"io_service_bytes_recursive"`
	} `json:"blkio_stats"`
}

// counters are the cumulative values rates are computed from.
type counters struct {
	t                     time.Time
	cpuNs, rx, tx, rd, wr uint64
}

func (d statsDoc) counters(now time.Time) counters {
	c := counters{t: now, cpuNs: d.CPUStats.CPUUsage.TotalUsage}
	if t, err := time.Parse(time.RFC3339Nano, d.Read); err == nil && t.Year() > 2000 {
		c.t = t
	}
	for _, n := range d.Networks {
		c.rx += n.RxBytes
		c.tx += n.TxBytes
	}
	for _, e := range d.BlkioStats.IOServiceBytesRecursive {
		switch strings.ToLower(e.Op) {
		case "read":
			c.rd += e.Value
		case "write":
			c.wr += e.Value
		}
	}
	return c
}

func rate(a, b uint64, dt float64) uint64 {
	if b < a || dt <= 0 {
		return 0
	}
	return uint64(float64(b-a) / dt)
}

// memoryKinds tells its own memory, which a stop frees, from files, which the
// kernel takes back by itself (D418). Docker passes cgroup v2's memory.stat on; with v1 there is none.
func (d statsDoc) memoryKinds(s *containerv1.WorkloadStats) {
	m := d.MemoryStats.Stats
	anon, ok := m["anon"]
	if !ok {
		return
	}
	anon += m["shmem"]
	s.MemoryAnonBytes, s.MemoryFileBytes = &anon, m["file"]-min(m["shmem"], m["file"])
}

// memoryUsed is what `docker stats` shows: usage minus reclaimable page cache.
func (d statsDoc) memoryUsed() uint64 {
	u := d.MemoryStats.Usage
	for _, k := range []string{"inactive_file", "total_inactive_file"} {
		if v, ok := d.MemoryStats.Stats[k]; ok && v < u {
			return u - v
		}
	}
	return u
}

func (b *backend) Stats(ctx context.Context, req *connect.Request[containerv1.StatsRequest], stream *connect.ServerStream[containerv1.StatsResponse]) error {
	cl, err := b.conn()
	if err != nil {
		return err
	}
	prev := map[string]counters{} // per stream, so two streams never skew each other's rates
	sample := func() *containerv1.StatsResponse {
		out := &containerv1.StatsResponse{TimeMs: time.Now().UnixMilli()}
		handles := req.Msg.Handles
		if len(handles) == 0 {
			q := b.managedFilter(map[string][]string{"status": {"running"}})
			var list []struct {
				Names []string `json:"Names"`
			}
			_ = cl.do(ctx, "GET", "/containers/json", q, nil, &list)
			for _, c := range list {
				if len(c.Names) > 0 {
					handles = append(handles, strings.TrimPrefix(c.Names[0], "/"))
				}
			}
		}
		seen := map[string]bool{}
		for _, h := range handles {
			var d statsDoc
			if err := cl.do(ctx, "GET", "/containers/"+url.PathEscape(h)+"/stats", url.Values{"stream": {"false"}, "one-shot": {"true"}}, nil, &d); err != nil {
				continue
			}
			if d.MemoryStats.Usage == 0 && d.PidsStats.Current == 0 {
				continue // not running
			}
			s := &containerv1.WorkloadStats{Handle: h, MemoryBytes: d.memoryUsed(), MemoryLimitBytes: d.MemoryStats.Limit,
				Pids: uint32(d.PidsStats.Current), CpuThrottledUs: d.CPUStats.ThrottlingData.ThrottledTime / 1000} //nolint:gosec // pid counts fit
			d.memoryKinds(s)
			cur := d.counters(time.Now())
			if p, had := prev[h]; had {
				if dt := cur.t.Sub(p.t).Seconds(); dt > 0 {
					if cur.cpuNs >= p.cpuNs {
						s.Cpu = float64(cur.cpuNs-p.cpuNs) / 1e9 / dt
					}
					s.NetRxBps, s.NetTxBps = rate(p.rx, cur.rx, dt), rate(p.tx, cur.tx, dt)
					s.IoReadBps, s.IoWriteBps = rate(p.rd, cur.rd, dt), rate(p.wr, cur.wr, dt)
				}
			}
			prev[h], seen[h] = cur, true
			out.Stats = append(out.Stats, s)
		}
		for h := range prev {
			if !seen[h] {
				delete(prev, h)
			}
		}
		return out
	}
	minGap := time.Duration(max(100, b.cfg.Get().MinStatsMs)) * time.Millisecond
	if req.Msg.IntervalMs == 0 {
		// One sample: measure twice a short moment apart so CPU and IO rates are real.
		sample()
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(minGap):
		}
		return stream.Send(sample())
	}
	if err := stream.Send(sample()); err != nil {
		return err
	}
	t := time.NewTicker(max(time.Duration(req.Msg.IntervalMs)*time.Millisecond, minGap))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-b.ctx.Done():
			return nil
		case <-t.C:
			if err := stream.Send(sample()); err != nil {
				return err
			}
		}
	}
}

// ---- Exec: POST /containers/{id}/exec, then a hijacked /exec/{id}/start ----

func (b *backend) Exec(ctx context.Context, stream *connect.BidiStream[containerv1.ExecRequest, containerv1.ExecResponse]) error {
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	start := first.GetStart()
	if start == nil || len(start.Command) == 0 {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("the first Exec message must be a start with a command"))
	}
	w, err := b.describe(ctx, start.Handle)
	if err != nil {
		return notFound(start.Handle, err)
	}
	if w.State != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("workload %s is not running", start.Handle))
	}
	var env []string
	vars, mark := cutoff.Mark(start.Env, start.Tty)
	for _, k := range sortedKeys(vars) {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("bad variable name %q", k))
		}
		env = append(env, k+"="+vars[k])
	}
	cl, _ := b.conn()
	var created struct {
		ID string `json:"Id"`
	}
	err = cl.do(ctx, "POST", "/containers/"+url.PathEscape(start.Handle)+"/exec", nil, map[string]any{
		"AttachStdin": true, "AttachStdout": true, "AttachStderr": true, "Tty": start.Tty, "Cmd": start.Command, "Env": env}, &created)
	if err != nil {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("exec in %s: %w", start.Handle, err))
	}
	conn, br, err := cl.hijack(ctx, "/exec/"+created.ID+"/start", map[string]any{"Detach": false, "Tty": start.Tty})
	if err != nil {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("start %q: %w (is it installed in the image?)", strings.Join(start.Command, " "), err))
	}
	cmd := cutoff.Guard(ctx, mark, time.Duration(b.cfg.Get().RequestTimeoutMs)*time.Millisecond, func(ctx context.Context, line string) {
		_, _, _ = b.runExec(ctx, cl, start.Handle, []string{"/bin/sh", "-c", line}, "")
	})
	defer func() { cmd.End(); _ = conn.Close() }()
	context.AfterFunc(cmd.Context, func() { _ = conn.Close() }) // which ends the loops below
	resize := func(cols, rows uint32) {
		if start.Tty && cols > 0 && rows > 0 {
			_ = cl.do(ctx, "POST", "/exec/"+created.ID+"/resize", url.Values{"h": {strconv.Itoa(int(rows))}, "w": {strconv.Itoa(int(cols))}}, nil, nil)
		}
	}
	resize(start.Cols, start.Rows)
	go cmd.Feed(stream, func(p []byte) error { _, err := conn.Write(p); return err }, func() {
		if cw, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}, resize)
	var mu sync.Mutex
	out := func(s byte, p []byte) error {
		buf := append([]byte(nil), p...)
		msg := &containerv1.ExecResponse{Msg: &containerv1.ExecResponse_Stdout{Stdout: buf}}
		if s == 2 {
			msg = &containerv1.ExecResponse{Msg: &containerv1.ExecResponse_Stderr{Stderr: buf}}
		}
		mu.Lock()
		defer mu.Unlock()
		return stream.Send(msg)
	}
	if start.Tty {
		buf := make([]byte, 32<<10)
		for {
			n, rerr := br.Read(buf)
			if n > 0 {
				if err := out(1, buf[:n]); err != nil {
					return err
				}
			}
			if rerr != nil {
				break
			}
		}
	} else if err := demux(br, out); err != nil && !errors.Is(err, io.EOF) && cmd.Context.Err() == nil {
		return err
	}
	if err := cmd.Context.Err(); err != nil { // the caller is gone
		return err
	}
	code := b.execExit(ctx, cl, created.ID)
	if code >= 0 {
		cmd.Ended()
	}
	mu.Lock()
	defer mu.Unlock()
	return stream.Send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_ExitCode{ExitCode: code}})
}

// execExit waits for the daemon to record the exit code; Podman can lag a
// moment behind the end of the output.
func (b *backend) execExit(ctx context.Context, cl *client, id string) int32 {
	deadline := time.Now().Add(time.Duration(b.cfg.Get().ExecExitWaitMs) * time.Millisecond)
	for {
		var st struct {
			Running  bool `json:"Running"`
			ExitCode int  `json:"ExitCode"`
		}
		err := cl.do(ctx, "GET", "/exec/"+id+"/json", nil, nil, &st)
		if err == nil && !st.Running {
			return int32(st.ExitCode) //nolint:gosec // exit codes fit
		}
		if (err != nil && !isStatus(err, http.StatusNotFound)) || time.Now().After(deadline) || ctx.Err() != nil {
			return -1
		}
		time.Sleep(50 * time.Millisecond)
	}
}

package kvm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/plugins/container/vmnet"
)

// How cloud-init went, what a machine uses, and Kild's own lines about it.

// ---- cloud-init ----

// initStatus is what a machine said about cloud-init on this start.
type initStatus struct {
	boot   time.Time
	at     time.Time
	asking bool
	v      *containerv1.VmCloudInit
}

// initScript reads what cloud-init leaves in the system. Its own command would
// take a second of Python for the same, and differs between versions.
const initScript = `cd /run/cloud-init 2>/dev/null || exit 0
echo ==status; cat status.json 2>/dev/null; echo
echo ==result; cat result.json 2>/dev/null; echo
echo ==disabled; ls disabled 2>/dev/null
echo ==log; tail -c 8192 /var/log/cloud-init-output.log 2>/dev/null`

const (
	initErrors  = 20   // that are shown
	initLogTail = 8192 // as in initScript
)

// cloudInit answers what is known, and asks the machine again in the
// background while that can still change.
func (b *backend) cloudInit(m *machine, in *instance) *containerv1.VmCloudInit {
	if in.StatusCode == statusFrozen {
		return nil
	}
	boot := in.LastUsedAt
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.inits[m.Handle]
	if s == nil || !s.boot.Equal(boot) {
		s = &initStatus{boot: boot}
		b.inits[m.Handle] = s
	}
	ended := s.v != nil && s.v.Status != "running"
	again := secs(b.cfg.Get().StatusCache)
	if s.v == nil { // it may have no cloud-init at all: ask less often the longer it runs
		again = max(again, time.Since(boot)/10)
	}
	if !ended && !s.asking && time.Since(s.at) >= again {
		s.asking = true
		go b.askInit(m.Handle, s)
	}
	return s.v
}

func (b *backend) askInit(handle string, s *initStatus) {
	ctx, cancel := context.WithTimeout(b.ctx, secs(b.cfg.Get().GuestTimeout))
	defer cancel()
	cl, err := b.conn()
	var v *containerv1.VmCloudInit
	if err == nil {
		var out string
		if out, _, err = cl.guest(ctx, handle, initScript); err == nil {
			v = parseInit(out)
		}
	}
	b.mu.Lock()
	s.asking, s.at = false, time.Now()
	changed := err == nil && v.GetStatus() != s.v.GetStatus()
	if err == nil {
		s.v = v
	}
	b.mu.Unlock()
	if !changed {
		return
	}
	switch v.GetStatus() {
	case "done":
		b.log(handle, "cloud-init has set the system up")
	case "error":
		b.log(handle, "cloud-init ended with errors: "+strings.Join(v.Errors, "; "))
	}
	if w, err := b.one(b.ctx, cl, handle); err == nil {
		b.tell(w, false)
	}
}

// parseInit reads initScript's output; nil: the system has no cloud-init, or it has not begun.
func parseInit(out string) *containerv1.VmCloudInit {
	part := func(name, until string) string {
		_, rest, ok := strings.Cut(out, "=="+name+"\n")
		if !ok {
			return ""
		}
		if until != "" {
			rest, _, _ = strings.Cut(rest, "\n=="+until+"\n")
		}
		return strings.TrimSpace(rest)
	}
	type stage struct {
		Errors []string `json:"errors"`
	}
	var status struct {
		V1 map[string]json.RawMessage `json:"v1"`
	}
	var result struct {
		V1 *stage `json:"v1"`
	}
	_ = json.Unmarshal([]byte(part("status", "result")), &status)
	_ = json.Unmarshal([]byte(part("result", "disabled")), &result)
	v := &containerv1.VmCloudInit{Status: "running"}
	add := func(errs []string) {
		for _, e := range errs {
			if e = vmnet.Printable(e, 1000); e != "" && len(v.Errors) < initErrors && !slices.Contains(v.Errors, e) {
				v.Errors = append(v.Errors, e)
			}
		}
	}
	for _, name := range []string{"init-local", "init", "modules-config", "modules-final"} {
		var s stage
		if json.Unmarshal(status.V1[name], &s) == nil {
			add(s.Errors)
		}
	}
	switch {
	case result.V1 != nil:
		add(result.V1.Errors)
		v.Status = "done"
		if len(v.Errors) > 0 {
			v.Status = "error"
		}
	case part("disabled", "log") == "disabled":
		v.Status = "disabled"
	case status.V1 == nil:
		return nil
	}
	if v.Status == "error" {
		_, log, _ := strings.Cut(out, "\n==log\n")
		var lines []string
		for l := range strings.Lines(log[max(0, len(log)-initLogTail):]) {
			lines = append(lines, vmnet.Printable(l, 2000))
		}
		v.LogTail = strings.TrimSpace(strings.Join(lines, "\n"))
	}
	return v
}

// ---- Stats ----

type usage struct {
	at     time.Time
	cpu    time.Duration
	rx, tx uint64
}

func (b *backend) Stats(ctx context.Context, req *connect.Request[containerv1.StatsRequest], stream *connect.ServerStream[containerv1.StatsResponse]) error {
	cl, err := b.conn()
	if err != nil {
		return err
	}
	last := map[string]usage{} // of this stream, so that two streams do not skew each other's rates
	sample := func() (*containerv1.StatsResponse, error) {
		ins, err := b.all(ctx, cl, "2")
		if err != nil {
			return nil, answer(err)
		}
		out := &containerv1.StatsResponse{TimeMs: time.Now().UnixMilli()}
		for _, in := range ins {
			m, ok := read(in)
			if !ok || !in.on() || in.State == nil || len(req.Msg.Handles) > 0 && !slices.Contains(req.Msg.Handles, m.Handle) {
				continue
			}
			s := &containerv1.WorkloadStats{Handle: m.Handle, MemoryLimitBytes: m.Memory, MemoryBytes: uint64(max(in.State.Memory.Usage, 0)), Pids: uint32(max(in.State.Processes, 0))} //nolint:gosec // process counts fit
			now := usage{at: time.Now()}
			cpu, mem, ok := b.net.Usage(in.State.Pid)
			now.cpu = cpu
			if in.State.Processes < 0 && ok { // no agent says what is used inside: what QEMU holds
				s.MemoryBytes = mem
			}
			if m.Net != nil {
				now.rx, now.tx, _ = b.net.Counters(m.Net.Netns, tapOf(m.Handle))
			}
			if p, had := last[m.Handle]; had {
				if dt := now.at.Sub(p.at).Seconds(); dt > 0 {
					if now.cpu >= p.cpu {
						s.Cpu = (now.cpu - p.cpu).Seconds() / dt
					}
					// The tap's other end is the machine's card: what one receives, the other sent.
					s.NetRxBps, s.NetTxBps = rate(p.tx, now.tx, dt), rate(p.rx, now.rx, dt)
				}
			}
			last[m.Handle] = now
			out.Stats = append(out.Stats, s)
		}
		return out, nil
	}
	gap := ms(max(100, b.cfg.Get().MinStatsMs))
	send := func() error {
		s, err := sample()
		if err != nil {
			return err
		}
		return stream.Send(s)
	}
	if req.Msg.IntervalMs == 0 { // twice, a moment apart, so that the rates are real
		if _, err := sample(); err != nil {
			return err
		}
		if !sleep(ctx, gap) {
			return nil
		}
		return send()
	}
	for every := max(ms(int(req.Msg.IntervalMs)), gap); ; {
		if err := send(); err != nil {
			return err
		}
		if !sleep(ctx, every) || b.ctx.Err() != nil {
			return nil
		}
	}
}

func rate(a, b uint64, dt float64) uint64 {
	if b < a {
		return 0
	}
	return uint64(float64(b-a) / dt)
}

// ---- Logs: Kild's own lines. What the system writes is on its console ----

type logLine struct {
	T int64  `json:"t"`
	M string `json:"m"`
}

func (b *backend) log(handle, msg string) {
	b.env.Logger.Info(msg, "machine", handle)
	p := b.logPath(handle)
	if p == "" {
		return
	}
	line, _ := json.Marshal(logLine{time.Now().UnixMilli(), vmnet.Printable(msg, 4000)})
	b.logMu.Lock()
	defer b.logMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return
	}
	if i, err := os.Stat(p); err == nil && i.Size() > int64(b.cfg.Get().LogKiB)<<10 { // keep the newer half
		if old, err := os.ReadFile(p); err == nil {
			_, half, _ := strings.Cut(string(old[len(old)/2:]), "\n")
			if os.WriteFile(p+".tmp", []byte(half), 0o600) == nil {
				_ = os.Rename(p+".tmp", p)
			}
		}
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(append(line, '\n'))
	_ = f.Close()
}

func (b *backend) readLog(handle string, since int64) []*containerv1.LogEntry {
	b.logMu.Lock()
	defer b.logMu.Unlock()
	f, err := os.Open(b.logPath(handle))
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	var out []*containerv1.LogEntry
	for r := bufio.NewReader(f); ; {
		raw, err := r.ReadBytes('\n')
		var l logLine
		if json.Unmarshal(raw, &l) == nil && l.T >= since {
			out = append(out, &containerv1.LogEntry{TimeMs: l.T, Stream: containerv1.LogStream_LOG_STREAM_SYSTEM, Text: l.M})
		}
		if errors.Is(err, io.EOF) || err != nil {
			return out
		}
	}
}

func (b *backend) Logs(ctx context.Context, req *connect.Request[containerv1.LogsRequest], stream *connect.ServerStream[containerv1.LogsResponse]) error {
	q := req.Msg
	if !handlePattern.MatchString(q.Handle) {
		return noMachine(q.Handle)
	}
	out := b.readLog(q.Handle, q.SinceMs)
	if n := int(q.TailLines); n > 0 && len(out) > n {
		out = out[len(out)-n:]
	}
	sent := 0
	if all := b.readLog(q.Handle, 0); len(all) > 0 {
		sent = len(all)
	}
	for {
		if len(out) > 0 {
			if err := stream.Send(&containerv1.LogsResponse{Entries: out}); err != nil {
				return err
			}
		}
		if !q.Follow {
			return nil
		}
		if !sleep(ctx, time.Second) || b.ctx.Err() != nil {
			return nil
		}
		all := b.readLog(q.Handle, 0)
		if len(all) < sent { // the older half was dropped
			sent = len(all)
		}
		out, sent = all[sent:], len(all)
	}
}

// ---- the guest agent ----

// noAgent is a refusal that says how to get the agent.
func noAgent() error {
	return connect.NewError(connect.CodeFailedPrecondition, errors.New("the machine's guest agent does not answer, and commands and clean snapshots go through it. It starts a few seconds after the system. "+
		"If it stays away, install it inside, on the console: the package incus-agent (Debian, Ubuntu, Fedora, Arch and Alpine have it), then restart the machine. All systems of images.linuxcontainers.org come with it"))
}

func isNoAgent(err error) bool {
	return err != nil && strings.Contains(err.Error(), "VM agent isn't currently running")
}

// maxOutput is as much of a script's output as is read: the machine decides what it writes.
const maxOutput = 256 << 10

// guest runs one of this component's own scripts in a machine.
func (c *client) guest(ctx context.Context, handle, script string) (out string, code int, _ error) {
	s, err := c.exec(ctx, handle, execBody{Command: []string{"sh", "-c", script}})
	if err != nil {
		return "", 0, err
	}
	defer s.close()
	_ = s.closeInput(ctx)
	go func() { _ = s.read(ctx, s.errs, func([]byte) error { return nil }) }()
	var b strings.Builder
	err = s.read(ctx, s.out, func(p []byte) error {
		b.Write(p[:min(len(p), maxOutput-b.Len())])
		return nil
	})
	if err != nil {
		return "", 0, err
	}
	code, err = s.wait(ctx)
	return b.String(), code, err
}

// instanceURL is a call on one machine.
func (c *client) instanceURL(q url.Values, handle string, more ...string) string {
	return c.url(q, append([]string{"instances", handle}, more...)...)
}

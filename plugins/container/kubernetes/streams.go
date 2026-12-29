package kubernetes

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/client-go/transport/spdy"
	utilexec "k8s.io/client-go/util/exec"
	"k8s.io/utils/ptr"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/sdk/go/cutoff"
	"github.com/lu2000luk/kild/sdk/go/portfwd"
)

const (
	logBatch  = 500
	logLine   = 1 << 20
	pipeIdle  = time.Minute
	chunkSize = 32 << 10
)

func (l *live) runningPod(handle string) (*corev1.Pod, error) {
	j, w, err := l.job(handle)
	if err != nil {
		return nil, err
	}
	p := pick(podsOf(j, w))
	if p == nil || appStatus(p) == nil || appStatus(p).State.Running == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the workload %s is not running", handle))
	}
	return p, nil
}

// ---- Exec ----

func fallback(err error) bool {
	return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
}

// exec runs a command in a pod's container, over a WebSocket, or SPDY where the cluster has no such thing yet.
func (k *cluster) remote(ctx context.Context, p *corev1.Pod, o *corev1.PodExecOptions, s remotecommand.StreamOptions) error {
	o.Container = container
	u := k.long.CoreV1().RESTClient().Post().Resource("pods").Namespace(p.Namespace).Name(p.Name).SubResource("exec").VersionedParams(o, scheme.ParameterCodec).URL()
	ws, err := remotecommand.NewWebSocketExecutor(k.conn.rest, http.MethodGet, u.String())
	if err != nil {
		return err
	}
	sp, err := remotecommand.NewSPDYExecutor(k.conn.rest, http.MethodPost, u)
	if err != nil {
		return err
	}
	e, err := remotecommand.NewFallbackExecutor(ws, sp, fallback)
	if err != nil {
		return err
	}
	return e.StreamWithContext(ctx, s)
}

// run runs a line of shell and returns what it printed.
func (k *cluster) run(ctx context.Context, p *corev1.Pod, line string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(max(1, k.cfg.InsideSecs))*time.Second)
	defer cancel()
	var out, errs bytes.Buffer
	err := k.exec(ctx, p, &corev1.PodExecOptions{Command: []string{"/bin/sh", "-c", line}, Stdout: true, Stderr: true}, remotecommand.StreamOptions{Stdout: &out, Stderr: &errs})
	if err != nil {
		return errs.String(), errors.New(k.conn.clean(err.Error()))
	}
	return out.String(), nil
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// withEnv puts variables around a command. The command of an exec is part of
// the request's address, which clusters write into their audit log, so values go
// through the input instead: a shell reads exactly that many bytes, and then
// becomes the command. A terminal has no quiet input, so there they are in the
// command; the core passes only TERM and the like.
func withEnv(cmd []string, env map[string]string, tty bool) (out []string, first []byte, err error) {
	if len(env) == 0 {
		return cmd, nil, nil
	}
	var b strings.Builder
	head := []string{"env"}
	for _, k := range keys(env) {
		if !envName.MatchString(k) {
			return nil, nil, fmt.Errorf("%q is not a variable name", k)
		}
		head = append(head, k+"="+env[k])
		b.WriteString("export " + k + "='" + strings.ReplaceAll(env[k], "'", `'\''`) + "'\n")
	}
	if tty {
		return append(head, cmd...), nil, nil
	}
	return append([]string{"/bin/sh", "-c", `n=$1; shift; eval "$(dd bs=1 count="$n" 2>/dev/null)"; exec "$@"`, "kild", strconv.Itoa(b.Len())}, cmd...), []byte(b.String()), nil
}

type sizes chan *remotecommand.TerminalSize

func (s sizes) Next() *remotecommand.TerminalSize { return <-s }

type writer func([]byte) error

func (w writer) Write(p []byte) (int, error) {
	if err := w(bytes.Clone(p)); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (b *backend) Exec(ctx context.Context, stream *connect.BidiStream[containerv1.ExecRequest, containerv1.ExecResponse]) error {
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	st := first.GetStart()
	if st == nil || len(st.Command) == 0 {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("the first message must be start, with a command"))
	}
	l, err := b.live()
	if err != nil {
		return err
	}
	pod, err := l.runningPod(st.Handle)
	if err != nil {
		return err
	}
	env, mark := cutoff.Mark(st.Env, st.Tty)
	if len(st.Env) == 0 && !slices.Contains([]string{"sh", "bash", "ash", "dash"}, path.Base(st.Command[0])) {
		env = nil // withEnv needs a shell, and so does ending the command: the image may have none
	}
	cmd, head, err := withEnv(st.Command, env, st.Tty)
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	run := cutoff.Guard(ctx, mark, time.Duration(max(1, l.cfg.InsideSecs))*time.Second, func(ctx context.Context, line string) { _, _ = l.run(ctx, pod, line) })
	ctx = run.Context
	in, feed := io.Pipe()
	defer func() { run.End(); _ = in.Close() }()
	size := make(sizes, 1)
	go func() {
		defer close(size)
		if len(head) > 0 {
			if _, err := feed.Write(head); err != nil {
				return
			}
		}
		if st.Tty && st.Cols > 0 && st.Rows > 0 {
			size <- &remotecommand.TerminalSize{Width: uint16(st.Cols), Height: uint16(st.Rows)} //nolint:gosec // a terminal's size
		}
		run.Feed(stream, func(p []byte) error { _, err := feed.Write(p); return err }, func() { _ = feed.Close() }, func(cols, rows uint32) {
			if !st.Tty {
				return
			}
			select {
			case size <- &remotecommand.TerminalSize{Width: uint16(cols), Height: uint16(rows)}: //nolint:gosec // a terminal's size
			case <-ctx.Done():
			}
		})
	}()
	var mu sync.Mutex
	send := func(r *containerv1.ExecResponse) error {
		mu.Lock()
		defer mu.Unlock()
		err := stream.Send(r)
		if err != nil {
			run.End() // the connection to the command ends with the first output that nobody takes
		}
		return err
	}
	o := remotecommand.StreamOptions{Stdin: in, Tty: st.Tty,
		Stdout: writer(func(p []byte) error {
			return send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_Stdout{Stdout: p}})
		})}
	if st.Tty {
		o.TerminalSizeQueue = size
	} else {
		o.Stderr = writer(func(p []byte) error {
			return send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_Stderr{Stderr: p}})
		})
	}
	err = l.exec(ctx, pod, &corev1.PodExecOptions{Command: cmd, Stdin: true, Stdout: true, Stderr: !st.Tty, TTY: st.Tty}, o)
	var code utilexec.CodeExitError
	switch {
	case err == nil:
	case errors.As(err, &code):
	case done(ctx):
		return connect.NewError(connect.CodeCanceled, ctx.Err())
	case strings.Contains(err.Error(), "executable file not found"), strings.Contains(err.Error(), "no such file or directory"):
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the image has no %s: %s", cmd[0], clip(l.conn.clean(err.Error()), 300)))
	default:
		return l.fail("run a command in the workload", err)
	}
	run.Ended()
	return send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_ExitCode{ExitCode: int32(code.Code)}}) //nolint:gosec // an exit code
}

// ---- PortForward ----

// pipe is one connection to a pod that carries many streams, so that a request
// does not cost a new connection through the cluster's API.
type pipe struct {
	conn  httpstream.Connection
	mu    sync.Mutex
	next  int
	users int
	bad   bool // no new streams
}

func (p *pipe) close() { _ = p.conn.Close() }

func (k *cluster) dial(p *corev1.Pod) (httpstream.Connection, error) {
	u := k.long.CoreV1().RESTClient().Post().Resource("pods").Namespace(p.Namespace).Name(p.Name).SubResource("portforward").URL()
	ws, err := portforward.NewSPDYOverWebsocketDialer(u, k.conn.rest)
	if err != nil {
		return nil, err
	}
	rt, up, err := spdy.RoundTripperFor(k.conn.rest)
	if err != nil {
		return nil, err
	}
	conn, _, err := portforward.NewFallbackDialer(ws, spdy.NewDialer(up, &http.Client{Transport: rt}, http.MethodPost, u), fallback).Dial(portforward.PortForwardProtocolV1Name)
	return conn, err
}

func (b *backend) pipe(l *live, pod *corev1.Pod) (*pipe, error) {
	key := string(pod.UID)
	b.mu.Lock()
	p := b.pipes[key]
	b.mu.Unlock()
	if p != nil {
		p.mu.Lock()
		ok := !p.bad
		select {
		case <-p.conn.CloseChan():
			ok = false
		default:
		}
		if ok {
			p.users++
		}
		p.mu.Unlock()
		if ok {
			return p, nil
		}
	}
	conn, err := l.dial(pod)
	if err != nil {
		return nil, l.fail("connect to the workload", err)
	}
	p = &pipe{conn: conn, users: 1}
	b.mu.Lock()
	old := b.pipes[key]
	b.pipes[key] = p
	b.mu.Unlock()
	if old != nil { // another call was quicker, or the old one is no longer good: it ends with its streams
		b.retire(old)
	}
	return p, nil
}

func (b *backend) retire(p *pipe) {
	p.mu.Lock()
	p.bad = true
	last := p.users == 0
	p.mu.Unlock()
	if last {
		p.close()
	}
}

func (b *backend) release(key string, p *pipe) {
	p.mu.Lock()
	p.users--
	idle, bad := p.users == 0, p.bad
	p.mu.Unlock()
	switch {
	case idle && bad:
		p.close()
	case idle:
		time.AfterFunc(pipeIdle, func() {
			p.mu.Lock()
			end := p.users == 0
			p.bad = p.bad || end
			p.mu.Unlock()
			if end {
				p.close()
				b.mu.Lock()
				if b.pipes[key] == p {
					delete(b.pipes, key)
				}
				b.mu.Unlock()
			}
		})
	}
}

// tunnel is one stream of a pipe as the connection it stands for.
type tunnel struct {
	net.Conn // never used: portfwd.Pipe only reads, writes and closes
	data     httpstream.Stream
	once     sync.Once
	end      func()
}

func (t *tunnel) Read(p []byte) (int, error)  { return t.data.Read(p) }
func (t *tunnel) Write(p []byte) (int, error) { return t.data.Write(p) }
func (t *tunnel) CloseWrite() error           { return t.data.Close() }
func (t *tunnel) Close() error                { t.once.Do(t.end); return nil }

func (b *backend) PortForward(ctx context.Context, stream *connect.BidiStream[containerv1.PortForwardRequest, containerv1.PortForwardResponse]) error {
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	st := first.GetStart()
	switch {
	case st == nil || st.UnixPath == "" && (st.Port == 0 || st.Port > 65535):
		return connect.NewError(connect.CodeInvalidArgument, errors.New("the first message must be start, with a port"))
	case st.Listen || st.UnixPath != "":
		return connect.NewError(connect.CodeUnimplemented, errors.New("a cluster forwards TCP ports only"))
	case st.Host != "" && st.Host != "localhost" && !loopback(st.Host):
		return connect.NewError(connect.CodeUnimplemented, errors.New("a cluster forwards only to the workload's own loopback"))
	}
	l, err := b.live()
	if err != nil {
		return err
	}
	pod, err := l.runningPod(st.Handle)
	if err != nil {
		return err
	}
	p, err := b.pipe(l, pod)
	if err != nil {
		return err
	}
	defer b.release(string(pod.UID), p)
	p.mu.Lock()
	p.next++
	id := p.next
	p.mu.Unlock()
	h := http.Header{}
	h.Set(corev1.PortHeader, strconv.Itoa(int(st.Port)))
	h.Set(corev1.PortForwardRequestIDHeader, strconv.Itoa(id))
	h.Set(corev1.StreamType, corev1.StreamTypeError)
	errs, err := p.conn.CreateStream(h)
	if err != nil {
		b.retire(p)
		return l.fail("connect to the workload", err)
	}
	_ = errs.Close() // only read
	h.Set(corev1.StreamType, corev1.StreamTypeData)
	data, err := p.conn.CreateStream(h)
	if err != nil {
		p.conn.RemoveStreams(errs)
		b.retire(p)
		return l.fail("connect to the workload", err)
	}
	refused := make(chan string, 1)
	go func() {
		// The cluster says "connected" to nobody; a port nobody listens on is told here, after which the runtime may end the whole connection.
		msg, _ := io.ReadAll(io.LimitReader(errs, 4<<10))
		if len(msg) > 0 {
			b.retire(p)
		}
		refused <- strings.TrimSpace(string(msg))
	}()
	if err := portfwd.Pipe(ctx, &tunnel{data: data, end: func() {
		_ = data.Reset()
		p.conn.RemoveStreams(data, errs)
	}}, stream); err != nil {
		return err
	}
	select { // the workload's side has ended. The runtime tells why before it ends it
	case msg := <-refused:
		if msg != "" {
			return connect.NewError(connect.CodeUnavailable, errors.New(msg))
		}
	case <-ctx.Done():
	case <-time.After(time.Second):
	}
	return nil
}

// ---- Logs ----

func (b *backend) Logs(ctx context.Context, req *connect.Request[containerv1.LogsRequest], stream *connect.ServerStream[containerv1.LogsResponse]) error {
	l, err := b.live()
	if err != nil {
		return err
	}
	m := req.Msg
	since, tail := m.SinceMs, m.TailLines
	var read types.UID // the pod whose output was sent to its end
	said, seen := "", false
	for {
		j, w, err := l.job(m.Handle)
		if err != nil {
			if seen { // followed until it was deleted
				return nil
			}
			return err
		}
		x := l.workload(j, w)
		p := pick(podsOf(j, w))
		if p != nil && p.UID != read && appStatus(p) != nil && (appStatus(p).State.Running != nil || appStatus(p).State.Terminated != nil) {
			seen = true
			if since, err = l.tail(ctx, p, m.Follow, tail, since, stream); err != nil {
				return err
			}
			// What comes next is read from where this ended: the next pod, or this one again when only the connection ended.
			if tail = 0; appStatus(p).State.Terminated != nil {
				read = p.UID
			}
		} else if x.Message != "" && x.Message != said && !seen {
			said = x.Message
			if err := stream.Send(&containerv1.LogsResponse{Entries: []*containerv1.LogEntry{{TimeMs: time.Now().UnixMilli(), Stream: containerv1.LogStream_LOG_STREAM_SYSTEM, Text: said}}}); err != nil {
				return err
			}
		}
		if !m.Follow || done(ctx) || x.State == exited || x.State == failed {
			return nil
		}
		sleep(ctx, 500*time.Millisecond)
	}
}

// tail sends one pod's output, and returns the time after its last line.
func (l *live) tail(ctx context.Context, p *corev1.Pod, follow bool, lines uint32, since int64, stream *connect.ServerStream[containerv1.LogsResponse]) (int64, error) {
	o, from := &corev1.PodLogOptions{Container: container, Follow: follow, Timestamps: true}, since
	if lines > 0 {
		o.TailLines = ptr.To(int64(lines))
	}
	if since > 0 {
		o.SinceTime = ptr.To(metav1.NewTime(time.UnixMilli(since)))
	}
	rc, err := l.long.CoreV1().Pods(p.Namespace).GetLogs(p.Name, o).Stream(ctx)
	if err != nil {
		return since, l.fail("read the logs", err)
	}
	defer func() { _ = rc.Close() }()
	got := make(chan *containerv1.LogEntry, logBatch)
	go func() {
		defer close(got)
		r := bufio.NewReaderSize(rc, chunkSize)
		for {
			line, err := readLine(r)
			if line != "" || err == nil {
				select {
				case got <- entry(line):
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	for e := range got { // whatever is there goes out together
		batch := []*containerv1.LogEntry{e}
	more:
		for len(batch) < logBatch {
			select {
			case e, ok := <-got:
				if !ok {
					break more
				}
				batch = append(batch, e)
			default:
				break more
			}
		}
		// The cluster counts since in whole seconds, so lines of that second come again.
		batch = slices.DeleteFunc(batch, func(e *containerv1.LogEntry) bool { return e.TimeMs < from })
		if len(batch) == 0 {
			continue
		}
		since = batch[len(batch)-1].TimeMs + 1
		if err := stream.Send(&containerv1.LogsResponse{Entries: batch}); err != nil {
			return since, err
		}
	}
	return since, nil
}

// readLine reads a line; one longer than logLine is cut into several.
func readLine(r *bufio.Reader) (string, error) {
	var b []byte
	for {
		part, err := r.ReadSlice('\n')
		b = append(b, part...)
		if errors.Is(err, bufio.ErrBufferFull) && len(b) < logLine {
			continue
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			err = nil
		}
		return strings.TrimRight(string(b), "\r\n"), err
	}
}

// entry splits the time off a line. The cluster mixes the output and the errors of a container, so all of it is output.
func entry(line string) *containerv1.LogEntry {
	e := &containerv1.LogEntry{TimeMs: time.Now().UnixMilli(), Stream: containerv1.LogStream_LOG_STREAM_STDOUT, Text: line}
	if at, rest, _ := strings.Cut(line, " "); at != "" {
		if t, err := time.Parse(time.RFC3339Nano, at); err == nil {
			e.TimeMs, e.Text = t.UnixMilli(), rest
		}
	}
	e.Text = strings.ToValidUTF8(e.Text, "\uFFFD") // a message with other bytes cannot be sent
	return e
}

// ---- Stats ----

type measured struct {
	at            time.Time
	s             *containerv1.WorkloadStats
	cpuUs, rx, tx uint64
}

// podUsage is the metrics API's answer for one pod.
type podUsage struct {
	Metadata   metav1.ObjectMeta `json:"metadata"`
	Containers []struct {
		Name  string                       `json:"name"`
		Usage map[string]resource.Quantity `json:"usage"`
	} `json:"containers"`
}

func (k *cluster) usage(ctx context.Context, ns string) map[string]podUsage {
	raw, err := k.raw(ctx, "/apis/metrics.k8s.io/v1beta1/namespaces/"+ns+"/pods")
	if err != nil {
		return nil // no metrics server
	}
	var doc struct {
		Items []podUsage `json:"items"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	out := map[string]podUsage{}
	for _, p := range doc.Items {
		out[p.Metadata.Name] = p
	}
	return out
}

const measure = `cd /sys/fs/cgroup 2>/dev/null && for f in memory.current pids.current cpu.stat memory.events; do echo "@$f"; cat $f 2>/dev/null; done; echo "@net"; cat /proc/net/dev 2>/dev/null; true`

// inside reads what measure printed.
func inside(out string) (m measured, ok bool) {
	m.s = &containerv1.WorkloadStats{}
	part := ""
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		if name, is := strings.CutPrefix(line, "@"); is {
			part = name
			continue
		}
		f := strings.Fields(strings.Replace(line, ":", " ", 1))
		if len(f) == 0 {
			continue
		}
		num := func(i int) uint64 {
			if i >= len(f) {
				return 0
			}
			n, _ := strconv.ParseUint(f[i], 10, 64)
			return n
		}
		switch {
		case part == "memory.current":
			m.s.MemoryBytes, ok = num(0), true
		case part == "pids.current":
			m.s.Pids = uint32(min(num(0), 1<<31)) //nolint:gosec // capped
		case part == "cpu.stat" && f[0] == "usage_usec":
			m.cpuUs = num(1)
		case part == "cpu.stat" && f[0] == "throttled_usec":
			m.s.CpuThrottledUs = num(1)
		case part == "memory.events" && f[0] == "oom_kill":
			m.s.OomKills = num(1)
		case part == "net" && f[0] != "lo" && len(f) > 9:
			m.rx += num(1)
			m.tx += num(9)
		}
	}
	return m, ok
}

func (b *backend) sample(ctx context.Context, l *live, want []string) []*containerv1.WorkloadStats {
	keep := time.Duration(max(1, l.cfg.StatsSeconds)) * time.Second
	l.mu.Lock()
	spaces := maps.Clone(l.watch)
	l.mu.Unlock()
	var out []*containerv1.WorkloadStats
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for ns, w := range spaces {
		var use map[string]podUsage
		asked := false
		for _, j := range l.mineIn(ns, w) {
			h := handleOf(ns, j.Name)
			p := pick(podsOf(j, w))
			if len(want) > 0 && !slices.Contains(want, h) || p == nil || appStatus(p) == nil || appStatus(p).State.Running == nil {
				continue
			}
			b.mu.Lock()
			old := b.stats[h]
			b.mu.Unlock()
			if old != nil && time.Since(old.at) < keep {
				mu.Lock()
				out = append(out, old.s)
				mu.Unlock()
				continue
			}
			if !asked {
				use, asked = l.usage(ctx, ns), true
			}
			limit := uint64(max(0, p.Spec.Containers[0].Resources.Limits.Memory().Value())) //nolint:gosec // checked
			keepIt := func(m measured) {
				m.at, m.s.Handle, m.s.MemoryLimitBytes = time.Now(), h, limit
				b.mu.Lock()
				b.stats[h] = &m
				b.mu.Unlock()
				mu.Lock()
				out = append(out, m.s)
				mu.Unlock()
			}
			if u, ok := use[p.Name]; ok {
				m := measured{s: &containerv1.WorkloadStats{}}
				for _, c := range u.Containers {
					cpu, mem := c.Usage["cpu"], c.Usage["memory"]
					m.s.Cpu += cpu.AsApproximateFloat64()
					m.s.MemoryBytes += uint64(max(0, mem.Value())) //nolint:gosec // checked
				}
				keepIt(m)
				continue
			}
			wg.Go(func() { // no metrics server, or it does not know the pod yet
				slots <- struct{}{}
				defer func() { <-slots }()
				text, err := l.run(ctx, p, measure)
				m, ok := inside(text)
				if err != nil || !ok {
					return
				}
				if old != nil && m.cpuUs >= old.cpuUs && old.cpuUs > 0 {
					if d := time.Since(old.at).Seconds(); d > 0 {
						m.s.Cpu = float64(m.cpuUs-old.cpuUs) / 1e6 / d
						m.s.NetRxBps = uint64(float64(m.rx-min(old.rx, m.rx)) / d)
						m.s.NetTxBps = uint64(float64(m.tx-min(old.tx, m.tx)) / d)
					}
				}
				keepIt(m)
			})
		}
	}
	wg.Wait()
	b.mu.Lock()
	for h, m := range b.stats {
		if time.Since(m.at) > 10*keep {
			delete(b.stats, h)
		}
	}
	b.mu.Unlock()
	return out
}

func (b *backend) Stats(ctx context.Context, req *connect.Request[containerv1.StatsRequest], stream *connect.ServerStream[containerv1.StatsResponse]) error {
	for {
		l, err := b.live()
		if err != nil {
			return err
		}
		if err := l.settled(ctx); err != nil {
			return err
		}
		if err := stream.Send(&containerv1.StatsResponse{TimeMs: time.Now().UnixMilli(), Stats: b.sample(ctx, l, req.Msg.Handles)}); err != nil {
			return err
		}
		if req.Msg.IntervalMs == 0 || done(ctx) {
			return nil
		}
		sleep(ctx, time.Duration(max(100, req.Msg.IntervalMs))*time.Millisecond)
	}
}

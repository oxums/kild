package container

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	"connectrpc.com/connect"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/errdefs"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Log files, one directory per workload:
//
//	output.log, output.log.1 … output.log.N   written by the logging driver (stdout "o", stderr "e")
//	system.log, system.log.1 …               written by c/container (pulled, started, stopping)
//
// Each line is one JSON object: {"t": unix ms, "s": "o"|"e"|"s", "m": text}.
const (
	outputLog    = "output.log"
	systemLog    = "system.log"
	driverConfig = "driver.json"
	maxLineBytes = 256 << 10 // longer lines are split
	logBatch     = 500
)

type logLine struct {
	T int64  `json:"t"`
	S string `json:"s"`
	M string `json:"m"`
}

type driverCfg struct {
	MaxBytes int64 `json:"maxBytes"`
	Files    int   `json:"files"`
}

func writeDriverConfig(dir string, c Config) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, _ := json.Marshal(driverCfg{MaxBytes: int64(c.LogMaxMiB * (1 << 20)), Files: c.LogFiles})
	return os.WriteFile(filepath.Join(dir, driverConfig), data, 0o600)
}

func readDriverConfig(dir string) driverCfg {
	c := driverCfg{MaxBytes: 20 << 20, Files: 5}
	if data, err := os.ReadFile(filepath.Join(dir, driverConfig)); err == nil {
		_ = json.Unmarshal(data, &c)
	}
	c.MaxBytes = max(c.MaxBytes, 64<<10)
	c.Files = max(c.Files, 1)
	return c
}

// rotator appends JSON lines to a file and rotates it by size.
type rotator struct {
	mu    sync.Mutex
	path  string
	cfg   driverCfg
	f     *os.File
	size  int64
	clock func() time.Time
}

func openRotator(path string, cfg driverCfg) (*rotator, error) {
	r := &rotator{path: path, cfg: cfg, clock: time.Now}
	return r, r.open()
}

func (r *rotator) open() error {
	f, err := os.OpenFile(r.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	r.f, r.size = f, st.Size()
	return nil
}

func (r *rotator) write(stream, text string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	line, _ := json.Marshal(logLine{T: r.clock().UnixMilli(), S: stream, M: text})
	line = append(line, '\n')
	if r.size+int64(len(line)) > r.cfg.MaxBytes && r.size > 0 {
		if err := r.rotate(); err != nil {
			return err
		}
	}
	n, err := r.f.Write(line)
	r.size += int64(n)
	return err
}

func (r *rotator) rotate() error {
	_ = r.f.Close()
	for i := r.cfg.Files - 1; i >= 1; i-- {
		_ = os.Rename(r.path+"."+strconv.Itoa(i), r.path+"."+strconv.Itoa(i+1))
	}
	_ = os.Remove(r.path + "." + strconv.Itoa(r.cfg.Files))
	if r.cfg.Files > 0 {
		_ = os.Rename(r.path, r.path+".1")
	}
	return r.open()
}

func (r *rotator) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	_ = r.f.Close()
}

// copyLines writes each line of src to r as stream s; long lines are split.
func copyLines(src io.Reader, r *rotator, s string) error {
	br := bufio.NewReaderSize(src, 64<<10)
	var buf []byte
	for {
		chunk, err := br.ReadSlice('\n')
		buf = append(buf, chunk...)
		if len(buf) >= maxLineBytes || err == nil || (errors.Is(err, io.EOF) && len(buf) > 0) {
			text := string(bytes.TrimRight(buf, "\r\n"))
			buf = buf[:0]
			if werr := r.write(s, text); werr != nil {
				return werr
			}
		}
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// driverMain is the logging driver: it copies the workload's stdout and stderr
// into rotated files in dir until both close.
func driverMain(ctx context.Context, dir string, stdout, stderr io.Reader, ready func() error) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	r, err := openRotator(filepath.Join(dir, outputLog), readDriverConfig(dir))
	if err != nil {
		return err
	}
	defer r.close()
	if err := ready(); err != nil {
		return err
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for s, src := range map[string]io.Reader{"o": stdout, "e": stderr} {
		if src == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- copyLines(src, r, s)
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done(): // SIGTERM from the shim: keep what was written
	}
	close(errs)
	for err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// sysLog appends a backend message to a workload's system log.
func (b *backend) sysLog(handle, text string) {
	dir := filepath.Join(b.env.StateDir, "logs", handle)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	c := b.cfg.Get()
	r, err := openRotator(filepath.Join(dir, systemLog), driverCfg{MaxBytes: max(64<<10, int64(c.LogMaxMiB*(1<<20))/4), Files: 1})
	if err != nil {
		return
	}
	_ = r.write("s", text)
	r.close()
}

// ---- reading ----

// tailer follows one log file across rotations.
type tailer struct {
	path    string
	f       *os.File
	r       *bufio.Reader
	partial []byte
}

func (t *tailer) open() {
	if f, err := os.Open(t.path); err == nil {
		t.f, t.r = f, bufio.NewReaderSize(f, 64<<10)
	}
}

// read returns the complete lines available now. A rotated file is read to
// its end before switching to the new one.
func (t *tailer) read() []logLine {
	if t.f == nil {
		t.open()
		if t.f == nil {
			return nil
		}
	}
	out := t.drain()
	cur, err1 := os.Stat(t.path)
	old, err2 := t.f.Stat()
	if err1 == nil && err2 == nil && !os.SameFile(cur, old) {
		out = append(out, t.drain()...)
		_ = t.f.Close()
		t.f, t.partial = nil, nil
		t.open()
		if t.f != nil {
			out = append(out, t.drain()...)
		}
	}
	return out
}

func (t *tailer) drain() []logLine {
	var out []logLine
	for {
		chunk, err := t.r.ReadBytes('\n')
		t.partial = append(t.partial, chunk...)
		if err != nil {
			return out // keep a partial line for the next read
		}
		var l logLine
		if json.Unmarshal(t.partial, &l) == nil {
			out = append(out, l)
		}
		t.partial = t.partial[:0]
	}
}

func (t *tailer) close() {
	if t.f != nil {
		_ = t.f.Close()
	}
}

func readWhole(path string) []logLine {
	t := &tailer{path: path}
	defer t.close()
	return t.read()
}

func toEntry(l logLine) *containerv1.LogEntry {
	s := containerv1.LogStream_LOG_STREAM_STDOUT
	switch l.S {
	case "e":
		s = containerv1.LogStream_LOG_STREAM_STDERR
	case "s":
		s = containerv1.LogStream_LOG_STREAM_SYSTEM
	}
	return &containerv1.LogEntry{TimeMs: l.T, Stream: s, Text: l.M}
}

func sendLines(stream *connect.ServerStream[containerv1.LogsResponse], lines []logLine, since int64) error {
	var batch []*containerv1.LogEntry
	for _, l := range lines {
		if l.T < since {
			continue
		}
		batch = append(batch, toEntry(l))
		if len(batch) == logBatch {
			if err := stream.Send(&containerv1.LogsResponse{Entries: batch}); err != nil {
				return err
			}
			batch = nil
		}
	}
	if len(batch) > 0 {
		return stream.Send(&containerv1.LogsResponse{Entries: batch})
	}
	return nil
}

func (b *backend) logDir(ctx context.Context, handle string) (string, containerd.Container, error) {
	cl, err := b.conn()
	if err != nil {
		return "", nil, err
	}
	ctr, err := b.load(ctx, cl, handle)
	if errdefs.IsNotFound(err) {
		if b.opWorkload(handle) != nil {
			return filepath.Join(b.env.StateDir, "logs", handle), nil, nil
		}
		return "", nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no workload %q", handle))
	}
	if err != nil {
		return "", nil, connect.NewError(connect.CodeInternal, err)
	}
	labels, _ := ctr.Labels(ctx)
	d := labels[labelLogDir]
	if d == "" {
		d = filepath.Join(b.env.StateDir, "logs", handle)
	}
	return d, ctr, nil
}

func (b *backend) Logs(ctx context.Context, req *connect.Request[containerv1.LogsRequest], stream *connect.ServerStream[containerv1.LogsResponse]) error {
	d, _, err := b.logDir(ctx, req.Msg.Handle)
	if err != nil {
		return err
	}
	c := b.cfg.Get()
	var history []logLine
	for _, base := range []string{outputLog, systemLog} {
		for i := c.LogFiles; i >= 1; i-- {
			history = append(history, readWhole(filepath.Join(d, base+"."+strconv.Itoa(i)))...)
		}
	}
	out, sys := &tailer{path: filepath.Join(d, outputLog)}, &tailer{path: filepath.Join(d, systemLog)}
	defer out.close()
	defer sys.close()
	history = append(append(history, out.read()...), sys.read()...)
	sort.SliceStable(history, func(i, j int) bool { return history[i].T < history[j].T })
	since := req.Msg.SinceMs
	if n := int(req.Msg.TailLines); n > 0 {
		kept := history[:0:0]
		for _, l := range history {
			if l.T >= since {
				kept = append(kept, l)
			}
		}
		history = kept[max(0, len(kept)-n):]
	}
	if err := sendLines(stream, history, since); err != nil || !req.Msg.Follow {
		return err
	}
	poll := time.Duration(max(20, c.LogPollMs)) * time.Millisecond
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-b.ctx.Done():
			return nil
		case <-time.After(poll):
		}
		lines := append(out.read(), sys.read()...)
		sort.SliceStable(lines, func(i, j int) bool { return lines[i].T < lines[j].T })
		if err := sendLines(stream, lines, since); err != nil {
			return err
		}
		if !b.alive(ctx, req.Msg.Handle) {
			lines := append(out.read(), sys.read()...) // the last words after exit
			return sendLines(stream, lines, since)
		}
	}
}

// alive reports whether a workload exists and is pulling, starting or running.
func (b *backend) alive(ctx context.Context, handle string) bool {
	if w := b.opWorkload(handle); w != nil {
		return w.State != containerv1.WorkloadState_WORKLOAD_STATE_FAILED
	}
	_, t, err := b.task(ctx, handle)
	if err != nil || t == nil {
		return false
	}
	st, err := t.Status(ctx)
	return err == nil && st.Status != containerd.Stopped
}

package isolate

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

// ring keeps a function's latest output lines, numbered.
type ring struct {
	mu    sync.Mutex
	lines []*functionv1.LogLine
	max   int
	next  uint64
}

func newRing(n int) *ring { return &ring{max: n} }

const maxLine = 16 << 10

// read splits r into lines until EOF (the process's stdout or stderr).
func (r *ring) read(rd io.Reader, level, fid string) {
	if rd == nil {
		return
	}
	sc := bufio.NewScanner(rd)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		r.add(level, sc.Text(), fid)
	}
}

func (r *ring) add(level, text, fid string) {
	t, text := untag(text)
	if t.Level != "" {
		level = t.Level
	}
	text = strings.TrimRight(stripANSI(text), "\r")
	if len(text) > maxLine {
		text = text[:maxLine] + "…"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.next++
	r.lines = append(r.lines, &functionv1.LogLine{Seq: r.next, TimeMs: time.Now().UnixMilli(), Level: level, Text: text, FunctionId: fid,
		TraceId: t.Trace, SpanId: t.Span, Attrs: t.Attrs})
	if len(r.lines) > r.max {
		r.lines = r.lines[len(r.lines)-r.max:]
	}
}

func (r *ring) seq() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.next
}

func (r *ring) since(after uint64, limit int) []*functionv1.LogLine {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*functionv1.LogLine
	for _, l := range r.lines {
		if l.Seq > after {
			out = append(out, l)
			if len(out) == limit {
				break
			}
		}
	}
	return out
}

// tail is the last n lines on one line, for error messages.
func (r *ring) tail(n int) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	from := max(len(r.lines)-n, 0)
	var parts []string
	for _, l := range r.lines[from:] {
		parts = append(parts, l.Text)
	}
	if len(parts) == 0 {
		return "(nothing)"
	}
	return strings.Join(parts, " | ")
}

// tag is what the bootstrap's telemetry prelude (telemetry.ts) puts before a
// console or kild.log line: "\x1e" + JSON + "\x1f", then one space.
type tag struct {
	Level string            `json:"l"`
	Trace string            `json:"t"`
	Span  string            `json:"s"`
	Attrs map[string]string `json:"a"`
}

var levels = map[string]bool{"debug": true, "info": true, "warn": true, "error": true}

// untag takes a line's tag out of it; a line without a valid one comes back as is.
func untag(line string) (tag, string) {
	if !strings.HasPrefix(line, "\x1e") {
		return tag{}, line
	}
	end := strings.IndexByte(line, 0x1f)
	var t tag
	if end < 0 || json.Unmarshal([]byte(line[1:end]), &t) != nil {
		return tag{}, line
	}
	if !levels[t.Level] {
		t.Level = ""
	}
	if !isHex(t.Trace, 32) || !isHex(t.Span, 16) {
		t.Trace, t.Span = "", ""
	}
	return t, strings.TrimPrefix(line[end+1:], " ")
}

func isHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// stripANSI removes terminal colour codes (Deno colours its errors).
func stripANSI(s string) string {
	if !strings.Contains(s, "\x1b[") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && (s[j] < 0x40 || s[j] > 0x7e) {
				j++
			}
			i = j
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func protoJSON(m proto.Message) ([]byte, error) { return protojson.Marshal(m) }

func protoUnJSON(b []byte, m proto.Message) error {
	return protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(b, m)
}

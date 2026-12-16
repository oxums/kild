package isolate

import (
	"bufio"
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
	text = strings.TrimRight(stripANSI(text), "\r")
	if len(text) > maxLine {
		text = text[:maxLine] + "…"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.next++
	r.lines = append(r.lines, &functionv1.LogLine{Seq: r.next, TimeMs: time.Now().UnixMilli(), Level: level, Text: text, FunctionId: fid})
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

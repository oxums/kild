package wasm

import (
	"context"
	"sync"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

// ring keeps a function's latest output lines, numbered, and which call
// printed each.
type ring struct {
	mu    sync.Mutex
	lines []entry
	next  uint64
	more  chan struct{} // closed when a line arrives
}

type entry struct {
	*functionv1.LogLine
	invocation string
}

func newRing() *ring { return &ring{more: make(chan struct{})} }

func (r *ring) add(l *functionv1.LogLine, invocation string, keep int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.next++
	l.Seq = r.next
	r.lines = append(r.lines, entry{l, invocation})
	if over := len(r.lines) - keep; over > 0 {
		r.lines = r.lines[over:]
	}
	close(r.more)
	r.more = make(chan struct{})
}

// since is up to limit lines after seq.
func (r *ring) since(seq uint64, limit int) []*functionv1.LogLine {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*functionv1.LogLine
	for _, l := range r.lines {
		if l.Seq > seq && len(out) < limit {
			out = append(out, l.LogLine)
		}
	}
	return out
}

// call is what one call printed: at once when want lines of it are there,
// otherwise when ctx ends.
func (r *ring) call(ctx context.Context, invocation string, want int) []*functionv1.LogLine {
	for {
		r.mu.Lock()
		var out []*functionv1.LogLine
		for _, l := range r.lines {
			if l.invocation == invocation {
				out = append(out, l.LogLine)
			}
		}
		more := r.more
		r.mu.Unlock()
		if len(out) >= want {
			return out
		}
		select {
		case <-more:
		case <-ctx.Done():
			return out
		}
	}
}

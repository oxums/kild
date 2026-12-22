package compat_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/compat"
	"github.com/lu2000luk/kild/core/compat/internal/compattest"
)

// TestLogLinesAreCounted: equal requests become one line with a count.
func TestLogLinesAreCounted(t *testing.T) {
	r, _ := loaded(t)
	cache, jobs := r.Resource("res_kv"), r.Resource("res_q")
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for range 250 {
				r.Compat.Record(compat.Request{Resource: cache, KeyID: "k", Op: "GET", Result: compat.ResultOK, In: 10, Out: 5, Took: time.Duration(i+1) * time.Millisecond, Client: "10.0.0.1"})
			}
		})
	}
	wg.Wait()
	r.Advance(time.Second) // lines are written in the order of their last request
	r.Compat.Record(compat.Request{Resource: cache, KeyID: "k", Op: "GET", Result: compat.ResultError, Client: "10.0.0.1"})
	r.Advance(time.Second)
	r.Compat.Record(compat.Request{Resource: jobs, KeyID: "q", Op: "SendMessage", Result: compat.ResultOK, In: 1, Client: "10.0.0.1"})
	r.Compat.FlushLog()
	lines := r.Lines()
	if len(lines) != 3 {
		t.Fatalf("%d lines, want 3: %+v", len(lines), lines)
	}
	l := lines[0]
	if l.Count != 2000 || l.In != 20_000 || l.Out != 10_000 || l.Took != 8*time.Millisecond || l.Gate != "redis" || l.Key != "k" {
		t.Errorf("the counted line: %+v", l)
	}
	if got := l.Text(); got != "GET x2000 ok 8.0ms 20000B in 10000B out" {
		t.Errorf("text %q", got)
	}
	if lines[2].Gate != "sqs" || lines[2].Count != 1 {
		t.Errorf("the queue's line: %+v", lines[2])
	}
	r.Compat.FlushLog()
	if len(r.Lines()) != 3 {
		t.Error("a line was written twice")
	}
}

// TestLogLinesAreBounded: many different lines are written early instead of kept.
func TestLogLinesAreBounded(t *testing.T) {
	r, _ := loaded(t)
	res := r.Resource("res_kv")
	for i := range compat.AggMax + 5 {
		r.Compat.Record(compat.Request{Resource: res, Op: "GET", Result: compat.ResultOK, Client: fmt.Sprint(i)})
	}
	if n := len(r.Lines()); n != compat.AggMax {
		t.Errorf("%d lines written early, want %d", n, compat.AggMax)
	}
}

func TestSamples(t *testing.T) {
	r, _ := loaded(t)
	r.Set(compat.SetPoints.Key, 10)
	res := r.Resource("res_kv")
	r.Compat.Clients(res.ID, 2)
	r.Compat.Clients(res.ID, -1)
	for i := range 15 {
		for range 10 * (i + 1) {
			r.Compat.Record(compat.Request{Resource: res, Op: "GET", Result: compat.ResultOK, In: 100})
		}
		r.Compat.Record(compat.Request{Resource: res, Op: "LPUSH", Result: compat.ResultRefused, Unknown: true})
		r.Compat.Record(compat.Request{Resource: res, Op: "INCR", Result: compat.ResultError})
		r.Advance(10 * time.Second)
		r.Compat.Sample()
	}
	points, clients, refused := r.Compat.Traffic(res.ID)
	if len(points) != 10 || clients != 1 {
		t.Fatalf("%d points and %d clients, want 10 and 1", len(points), clients)
	}
	near := func(got, want float64) bool { return got > want*0.95 && got <= want*1.001 } // the clock runs on a little
	last := points[9]
	if !near(last.Requests, 15.2) || !near(last.Refused, 0.1) || !near(last.Errors, 0.1) || !near(last.BytesIn, 1500) || last.Clients != 1 {
		t.Errorf("the last sample: %+v", last)
	}
	if len(refused) != 1 || refused[0].Name != "LPUSH" || refused[0].Count != 15 {
		t.Errorf("refused: %+v", refused)
	}
	if p, c, f := r.Compat.Traffic("res_none"); p == nil || f == nil || c != 0 {
		t.Error("no traffic yet should be empty lists, not null")
	}
}

// TestRefusedNamesAreBounded: a client that makes names up fills no memory, and cannot write control characters into the page.
func TestRefusedNamesAreBounded(t *testing.T) {
	r, _ := loaded(t)
	res := r.Resource("res_kv")
	r.Compat.Record(compat.Request{Resource: res, Op: "A\r\n\x1b[31m" + strings.Repeat("x", 100), Result: compat.ResultRefused, Unknown: true})
	for i := range 1000 {
		r.Compat.Record(compat.Request{Resource: res, Op: fmt.Sprint("CMD", i), Result: compat.ResultRefused, Unknown: true})
	}
	_, _, refused := r.Compat.Traffic(res.ID)
	if len(refused) != compat.RefusedMax {
		t.Errorf("%d names kept, want %d", len(refused), compat.RefusedMax)
	}
	for _, u := range refused {
		if len(u.Name) > 40 || strings.ContainsFunc(u.Name, func(c rune) bool { return c <= ' ' || c > '~' }) {
			t.Errorf("name %q", u.Name)
		}
	}
	compattest.Has(t, "the made up name", refused[0].Name+refused[1].Name, "A???[31mxxx")
}

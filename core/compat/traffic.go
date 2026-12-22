package compat

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
)

// Traffic through a connection string: totals per resource, sampled into
// rates for the Metrics tab, and access log lines (gate=redis or gate=sqs)
// that count equal requests, as a busy cache runs thousands a second.

// Results of a command or request.
const (
	ResultOK      = "ok"
	ResultError   = "error"   // the store or the command's arguments
	ResultRefused = "refused" // not supported, not allowed, or over a limit
)

// Request is one Redis command or SQS request a front answered.
type Request struct {
	Resource *Resource
	KeyID    string
	Op       string // GET, SendMessage
	Result   string
	Unknown  bool // Op is not supported: counted by name
	In, Out  int
	Took     time.Duration
	Client   string
}

// Line is an access log line: Count equal requests.
type Line struct {
	At             time.Time
	Gate           string
	Op, Key        string
	Result, Client string
	Count          int
	In, Out        int64
	Took           time.Duration // the slowest
}

// Text is the line as a person reads it.
func (l Line) Text() string {
	n := ""
	if l.Count > 1 {
		n = " x" + strconv.Itoa(l.Count)
	}
	return fmt.Sprintf("%s%s %s %.1fms %dB in %dB out", l.Op, n, l.Result, float64(l.Took.Microseconds())/1000, l.In, l.Out)
}

// Point is one traffic sample, rates per second over the interval before it.
type Point struct {
	At       time.Time `json:"at"`
	Requests float64   `json:"requests" doc:"Redis commands or SQS requests a second."`
	Refused  float64   `json:"refused" doc:"Of those, refused a second: unsupported, not allowed or over a limit."`
	Errors   float64   `json:"errors" doc:"Of those, failed a second."`
	BytesIn  float64   `json:"bytesIn"`
	BytesOut float64   `json:"bytesOut"`
	Clients  int       `json:"clients" doc:"Open Redis connections."`
}

// Refused is an unsupported command or action an app tried.
type Refused struct {
	Name  string    `json:"name"`
	Count int64     `json:"count"`
	Last  time.Time `json:"last"`
}

const (
	refusedMax = 100    // unsupported names kept per resource
	aggMax     = 10_000 // access log lines waiting: past it they are written early
)

type totals struct{ requests, refused, errors, in, out int64 }

type traffic struct {
	totals
	clients int
	prev    totals
	prevAt  time.Time
	points  []Point
	unknown map[string]*Refused
}

type aggKey struct{ res, gate, op, key, result, client string }

type aggVal struct {
	count   int
	in, out int64
	took    time.Duration
	at      time.Time
}

func (s *Service) trafficOf(id string) *traffic {
	t := s.stats[id]
	if t == nil {
		t = &traffic{prevAt: s.o.Now(), unknown: map[string]*Refused{}}
		s.stats[id] = t
	}
	return t
}

// gate names a kind's front in the access log.
func gate(k domain.ResourceKind) string {
	if k == domain.KindQueue {
		return "sqs"
	}
	return "redis"
}

// opName keeps what a client sent as a command name short and printable.
func opName(s string) string {
	s = strings.Map(func(r rune) rune {
		if r <= ' ' || r > '~' {
			return '?'
		}
		return r
	}, s)
	if len(s) > 40 {
		s = s[:40]
	}
	return s
}

// Record counts a request.
func (s *Service) Record(r Request) {
	now := s.o.Now()
	op := opName(r.Op)
	s.mu.Lock()
	t := s.trafficOf(r.Resource.ID)
	t.requests++
	t.in += int64(r.In)
	t.out += int64(r.Out)
	switch r.Result {
	case ResultRefused:
		t.refused++
	case ResultError:
		t.errors++
	}
	if r.Unknown {
		u := t.unknown[op]
		if u == nil && len(t.unknown) < refusedMax {
			u = &Refused{Name: op}
			t.unknown[op] = u
		}
		if u != nil {
			u.Count, u.Last = u.Count+1, now.UTC()
		}
	}
	k := aggKey{r.Resource.ID, gate(r.Resource.Kind), op, r.KeyID, r.Result, r.Client}
	a := s.agg[k]
	if a == nil {
		a = &aggVal{}
		s.agg[k] = a
	}
	a.count++
	a.in, a.out, a.took, a.at = a.in+int64(r.In), a.out+int64(r.Out), max(a.took, r.Took), now
	full := len(s.agg) >= aggMax
	s.mu.Unlock()
	if full {
		s.flushLog()
	}
}

// Clients changes a resource's count of open connections by d.
func (s *Service) Clients(resID string, d int) {
	s.mu.Lock()
	s.trafficOf(resID).clients += d
	s.mu.Unlock()
}

func (s *Service) flushLog() {
	s.mu.Lock()
	agg := s.agg
	s.agg = map[aggKey]*aggVal{}
	s.mu.Unlock()
	if s.o.Line == nil {
		return
	}
	keys := make([]aggKey, 0, len(agg))
	for k := range agg {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b aggKey) int { return agg[a].at.Compare(agg[b].at) })
	for _, k := range keys {
		a := agg[k]
		s.o.Line(k.res, Line{At: a.at, Gate: k.gate, Op: k.op, Key: k.key, Result: k.result, Client: k.client, Count: a.count, In: a.in, Out: a.out, Took: a.took})
	}
}

// Sample turns the counters of resources of a kind into one more point each.
func (s *Service) Sample() {
	now := s.o.Now()
	size := SetPoints.Get(s.cfg, config.Instance)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.stats {
		secs := now.Sub(t.prevAt).Seconds()
		if secs <= 0 {
			continue
		}
		rate := func(a, b int64) float64 { return float64(a-b) / secs }
		t.points = append(t.points, Point{At: now.UTC(), Requests: rate(t.requests, t.prev.requests), Refused: rate(t.refused, t.prev.refused), Errors: rate(t.errors, t.prev.errors),
			BytesIn: rate(t.in, t.prev.in), BytesOut: rate(t.out, t.prev.out), Clients: t.clients})
		if n := len(t.points) - size; n > 0 {
			t.points = slices.Delete(t.points, 0, n)
		}
		t.prev, t.prevAt = t.totals, now
	}
}

// Traffic is a resource's samples, oldest first, its open connections and
// the unsupported commands or actions apps tried, most tried first.
func (s *Service) Traffic(resID string) (points []Point, clients int, refused []Refused) {
	s.mu.Lock()
	defer s.mu.Unlock()
	points, refused = []Point{}, []Refused{}
	t := s.stats[resID]
	if t == nil {
		return points, 0, refused
	}
	for _, u := range t.unknown {
		refused = append(refused, *u)
	}
	slices.SortFunc(refused, func(a, b Refused) int { return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Name, b.Name)) })
	return append(points, t.points...), t.clients, refused
}

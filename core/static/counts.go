package static

// Request counts (D307). kild static-serve counts each live site's requests,
// by status class, in atomic counters: a request does one atomic map load
// (the map is copied on write, only when a site is seen for the first time)
// and two atomic adds, with no lock and no allocation (the status recorder is
// pooled). The core reads the counters from StatsPath (with the stop token)
// and turns them into rates and stored counters (Collector). Preview requests
// (D308) are counted apart, at Preview+class (D310): the site's own numbers
// stay its real traffic, and preview traffic is a series of its own.

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// StatsPath answers the request counts (token only).
const StatsPath = "/.kild-static/stats"

// Status classes of Counts.
const (
	ClassAll = iota // every request
	Class2xx        // 1xx and 2xx
	Class3xx
	Class4xx
	Class5xx
	classes
)

// Preview starts the preview requests' classes in Counts: Preview+ClassAll…
const Preview = classes

// Counts are one site's requests since kild static-serve started, by class:
// the live deployment's at ClassAll…, its previews' at Preview+ClassAll….
type Counts [2 * classes]uint64

type siteCount struct{ n [2 * classes]atomic.Uint64 }

// add counts one request; preview: it went to a deployment's preview.
func (c *siteCount) add(status int, preview bool) {
	o := 0
	if preview {
		o = Preview
	}
	c.n[o+ClassAll].Add(1)
	switch {
	case status >= 500:
		c.n[o+Class5xx].Add(1)
	case status >= 400:
		c.n[o+Class4xx].Add(1)
	case status >= 300:
		c.n[o+Class3xx].Add(1)
	default:
		c.n[o+Class2xx].Add(1)
	}
}

// counters are kild static-serve's per-site counts.
type counters struct {
	mu      sync.Mutex // a site's first request only
	m       atomic.Pointer[map[string]*siteCount]
	boot    string
	started time.Time
	once    sync.Once
}

func (c *counters) init() {
	c.once.Do(func() {
		b := make([]byte, 8)
		_, _ = rand.Read(b) // crypto/rand never fails on supported platforms
		c.boot, c.started = hex.EncodeToString(b), time.Now()
	})
}

// site is site's counter, made on first use.
func (c *counters) site(site string) *siteCount {
	if m := c.m.Load(); m != nil {
		if s := (*m)[site]; s != nil {
			return s
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	old := c.m.Load()
	var n int
	if old != nil {
		if s := (*old)[site]; s != nil {
			return s
		}
		n = len(*old)
	}
	// shortcut: copy on write is O(sites) per new site; fine for thousands of sites, use a sharded map past that.
	m := make(map[string]*siteCount, n+1)
	if old != nil {
		for k, v := range *old {
			m[k] = v
		}
	}
	s := &siteCount{}
	m[site] = s
	c.m.Store(&m)
	return s
}

// write answers the counts as text: "boot <id> <started unix ms>", then one
// line per site with requests: "<env>/<res> <all> <2xx> <3xx> <4xx> <5xx>",
// then the same five for its previews (an older kild static-serve wrote the
// first five only; ParseStats reads both).
func (c *counters) write(w io.Writer) error {
	c.init()
	bw := bufio.NewWriter(w)
	_, _ = fmt.Fprintf(bw, "boot %s %d\n", c.boot, c.started.UnixMilli())
	if m := c.m.Load(); m != nil {
		for k, s := range *m {
			_, _ = bw.WriteString(k)
			for i := range s.n {
				_, _ = fmt.Fprintf(bw, " %d", s.n[i].Load())
			}
			_ = bw.WriteByte('\n')
		}
	}
	return bw.Flush()
}

// Stats is what StatsPath answers.
type Stats struct {
	Boot    string // changes when kild static-serve restarts (its counts start again)
	Started time.Time
	Sites   map[string]Counts // "<env>/<res>"
}

// ParseStats reads a StatsPath answer.
func ParseStats(r io.Reader) (Stats, error) {
	st := Stats{Sites: map[string]Counts{}}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 4096), 1<<16)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		switch {
		case len(f) == 3 && f[0] == "boot":
			ms, err := strconv.ParseInt(f[2], 10, 64)
			if err != nil {
				return st, fmt.Errorf("bad boot line %q", sc.Text())
			}
			st.Boot, st.Started = f[1], time.UnixMilli(ms)
		case len(f) == 1+classes || len(f) == 1+2*classes: // an older kild static-serve: no preview counts
			var c Counts
			for i := range f[1:] {
				v, err := strconv.ParseUint(f[i+1], 10, 64)
				if err != nil {
					return st, fmt.Errorf("bad count line %q", sc.Text())
				}
				c[i] = v
			}
			st.Sites[f[0]] = c
		case len(f) == 0:
		default:
			return st, fmt.Errorf("bad line %q", sc.Text())
		}
	}
	if err := sc.Err(); err != nil {
		return st, err
	}
	if st.Boot == "" {
		return st, errors.New("no boot line")
	}
	return st, nil
}

// statusWriter records the status a handler answers. It keeps the
// connection's ReadFrom (sendfile) and is pooled, so counting allocates nothing.
type statusWriter struct {
	http.ResponseWriter
	status int
}

var statusPool = sync.Pool{New: func() any { return new(statusWriter) }}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 && code >= 200 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) ReadFrom(r io.Reader) (int64, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return io.Copy(w.ResponseWriter, r) // the connection's own ReadFrom: sendfile where it can
}

// Unwrap lets http.ResponseController reach the connection.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Package runs keeps a builder's builds: one goroutine per build id, any
// number of attached streams (each replays the build's events from the start
// and follows it), Cancel, and finished results kept on disk so a caller can
// reattach after it or the component restarted (builder.v1 Build semantics).
package runs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

// Options tune a Manager. Zero values pick the defaults noted.
type Options struct {
	Dir         string        // where finished results are kept; empty: memory only
	Keep        time.Duration // how long finished results are kept (default 24h)
	DetachGrace time.Duration // a build nobody watches is cancelled after this (default 2m)
}

// Func runs one build. It sends events with emit and returns the result or an
// error (a *connect.Error carries its code to callers).
type Func func(ctx context.Context, emit func(*builderv1.BuildResponse)) (*builderv1.BuildResult, error)

// Manager owns the builds of one component instance.
type Manager struct {
	o      Options
	mu     sync.Mutex
	runs   map[string]*run
	closed bool
}

type run struct {
	events   []*builderv1.BuildResponse
	wake     chan struct{} // closed and replaced on every change
	done     bool
	err      error
	cancel   context.CancelCauseFunc
	watchers int
	idle     *time.Timer
}

var errCancelled = errors.New("cancelled")

// ErrCutOff is why a build's context ended when nobody asked for that: the
// builder stops, or nobody watched the build. Whoever wants it again gets a new one.
var ErrCutOff = errors.New("cut off")

// New makes a Manager and drops expired results from Dir.
func New(o Options) *Manager {
	if o.Keep <= 0 {
		o.Keep = 24 * time.Hour
	}
	if o.DetachGrace <= 0 {
		o.DetachGrace = 2 * time.Minute
	}
	m := &Manager{o: o, runs: map[string]*run{}}
	m.sweep()
	return m
}

var safeID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// Tune changes the retention and the unwatched-build grace (a live config change).
func (m *Manager) Tune(keep, grace time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if keep > 0 {
		m.o.Keep = keep
	}
	if grace > 0 {
		m.o.DetachGrace = grace
	}
}

// Build serves one Build call: it starts the build unless it is running or
// finished, then streams its events to send until it ends.
func (m *Manager) Build(ctx context.Context, id string, f Func, send func(*builderv1.BuildResponse) error) error {
	if !safeID.MatchString(id) {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("build_id %q must be 1–128 letters, digits, '.', '_' or '-'", id))
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return connect.NewError(connect.CodeUnavailable, errors.New("the builder is shutting down; retry the build"))
	}
	r, ok := m.runs[id]
	if !ok {
		if res, err, found := m.load(id); found {
			m.mu.Unlock()
			if err != nil {
				return err
			}
			return send(&builderv1.BuildResponse{TimeMs: time.Now().UnixMilli(), Event: &builderv1.BuildResponse_Result{Result: res}})
		}
		r = &run{wake: make(chan struct{})}
		bctx, cancel := context.WithCancelCause(context.Background())
		r.cancel = cancel
		m.runs[id] = r
		go m.exec(bctx, id, r, f)
	}
	r.watchers++
	if r.idle != nil {
		r.idle.Stop()
		r.idle = nil
	}
	m.mu.Unlock()
	defer m.detach(id, r)
	return m.follow(ctx, r, send)
}

func (m *Manager) follow(ctx context.Context, r *run, send func(*builderv1.BuildResponse) error) error {
	next := 0
	for {
		m.mu.Lock()
		evs, done, err, wake := r.events[next:], r.done, r.err, r.wake
		next = len(r.events)
		m.mu.Unlock()
		for _, ev := range evs {
			if e := send(ev); e != nil {
				return e
			}
		}
		if done {
			return err
		}
		select {
		case <-ctx.Done():
			return connect.NewError(connect.CodeCanceled, ctx.Err())
		case <-wake:
		}
	}
}

// detach drops a watcher; a build left without any is cancelled after the grace.
func (m *Manager) detach(id string, r *run) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r.watchers--
	if r.watchers > 0 || r.done {
		return
	}
	grace := m.o.DetachGrace
	r.idle = time.AfterFunc(grace, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if r.watchers == 0 && !r.done {
			r.cancel(fmt.Errorf("%w: nobody watched it for %s", ErrCutOff, grace))
		}
	})
}

func (m *Manager) exec(ctx context.Context, id string, r *run, f Func) {
	emit := func(ev *builderv1.BuildResponse) {
		if ev.TimeMs == 0 {
			ev.TimeMs = time.Now().UnixMilli()
		}
		m.mu.Lock()
		r.events = append(r.events, ev)
		close(r.wake)
		r.wake = make(chan struct{})
		m.mu.Unlock()
	}
	res, err := func() (res *builderv1.BuildResult, err error) {
		defer func() {
			if p := recover(); p != nil {
				err = connect.NewError(connect.CodeInternal, fmt.Errorf("builder panic: %v", p))
			}
		}()
		return f(ctx, emit)
	}()
	if ctx.Err() != nil {
		if cause := context.Cause(ctx); errors.Is(cause, ErrCutOff) {
			err = connect.NewError(connect.CodeUnavailable, fmt.Errorf("build %s was %w", id, cause))
		} else {
			err = connect.NewError(connect.CodeCanceled, fmt.Errorf("build %s cancelled: %w", id, cause))
		}
	}
	if err == nil && res == nil {
		err = connect.NewError(connect.CodeInternal, errors.New("the builder returned no result"))
	}
	if err == nil {
		emit(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Result{Result: res}})
	}
	again := connect.CodeOf(err) == connect.CodeUnavailable // no answer to keep: the next call with this id tries anew
	if !again {
		m.save(id, res, err)
	}
	m.mu.Lock()
	if r.done, r.err = true, err; again {
		delete(m.runs, id)
	}
	close(r.wake)
	r.wake = make(chan struct{})
	r.cancel(nil)
	m.mu.Unlock()
	// Keep the finished run in memory briefly so late attachers replay its events.
	time.AfterFunc(time.Minute, func() {
		m.mu.Lock()
		if m.runs[id] == r {
			delete(m.runs, id)
		}
		m.mu.Unlock()
	})
}

// Cancel stops a running build. False: nothing was running under id.
func (m *Manager) Cancel(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.runs[id]
	if !ok || r.done {
		return false
	}
	r.cancel(fmt.Errorf("%w by request", errCancelled))
	return true
}

// Running counts builds in flight.
func (m *Manager) Running() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, r := range m.runs {
		if !r.done {
			n++
		}
	}
	return n
}

// Close cancels every build and refuses new ones.
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	for _, r := range m.runs {
		if !r.done {
			r.cancel(fmt.Errorf("%w: the builder is shutting down", ErrCutOff))
		}
	}
}

type stored struct {
	Result   json.RawMessage `json:"result,omitempty"`
	Code     string          `json:"code,omitempty"`
	Message  string          `json:"message,omitempty"`
	Finished time.Time       `json:"finished"`
}

func (m *Manager) path(id string) string { return filepath.Join(m.o.Dir, id+".json") }

func (m *Manager) save(id string, res *builderv1.BuildResult, err error) {
	if m.o.Dir == "" {
		return
	}
	s := stored{Finished: time.Now()}
	if err != nil {
		s.Code, s.Message = connect.CodeOf(err).String(), err.Error()
		if ce := new(connect.Error); errors.As(err, &ce) {
			s.Message = ce.Message()
		}
	} else if s.Result, err = protojson.Marshal(res); err != nil {
		return
	}
	b, _ := json.Marshal(s)
	if os.MkdirAll(m.o.Dir, 0o750) != nil {
		return
	}
	tmp := m.path(id) + ".tmp"
	if os.WriteFile(tmp, b, 0o640) == nil {
		_ = os.Rename(tmp, m.path(id)) // best effort: a lost result only means a rebuild
	}
}

// load reads a finished build. Callers hold m.mu.
func (m *Manager) load(id string) (*builderv1.BuildResult, error, bool) {
	if m.o.Dir == "" {
		return nil, nil, false
	}
	b, err := os.ReadFile(m.path(id))
	if err != nil {
		return nil, nil, false
	}
	var s stored
	if json.Unmarshal(b, &s) != nil || time.Since(s.Finished) > m.o.Keep {
		return nil, nil, false
	}
	if s.Code != "" {
		var code connect.Code
		if code.UnmarshalText([]byte(s.Code)) != nil {
			code = connect.CodeUnknown
		}
		return nil, connect.NewError(code, errors.New(s.Message)), true
	}
	res := &builderv1.BuildResult{}
	if protojson.Unmarshal(s.Result, res) != nil {
		return nil, nil, false
	}
	return res, nil, true
}

func (m *Manager) sweep() {
	if m.o.Dir == "" {
		return
	}
	ents, _ := os.ReadDir(m.o.Dir)
	for _, e := range ents {
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > m.o.Keep {
			_ = os.Remove(filepath.Join(m.o.Dir, e.Name())) // expired; failure only wastes a little disk
		}
	}
}

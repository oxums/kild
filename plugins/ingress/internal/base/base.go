// Package base is the part of kild.ingress.v1 every new ingress component
// shares (n/cf, n/ts, n/nginx, n/traefik, n/envoy): the versioned route
// table kept in the state directory, stale-generation handling, leaving out
// invalid routes while serving the rest (D78), GetStatus and WatchStatus, and
// the access-log backlog with followers. A component supplies a Driver that
// makes a table live and reports each route's status.
package base

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/tracectx"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/gen/kild/ingress/v1/ingressv1connect"
	"github.com/lu2000luk/kild/plugins/internal/state"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// Driver is what a component adds.
type Driver interface {
	Capabilities() *ingressv1.Capabilities
	// Check validates a table; errors point at fields by JSON pointer
	// (/httpRoutes/3/hosts/0). Routes with errors are left out.
	Check(s *ingressv1.RouteSnapshot) *componentv1.Diagnostics
	// Apply makes a (valid) table live. An error is reported on every route
	// and returned to the core, which sends the table again later.
	Apply(ctx context.Context, s *ingressv1.RouteSnapshot) error
	// Status is one route's status; Base fills RouteId and the error states.
	Status(rt *ingressv1.HttpRoute) *ingressv1.RouteStatus
}

// ExposureStatuser is implemented by exposures (n/cf, n/ts) that report
// their own state (D126): GetStatus carries it in GetStatusResponse.exposure.
type ExposureStatuser interface {
	ExposureStatus() *ingressv1.ExposureStatus
}

// Options tune Base; zero values take the defaults.
type Options struct {
	StatusEvery time.Duration // WatchStatus polling, default 1s
	Backlog     int           // access-log entries kept, default 1000
	BatchEvery  time.Duration // access-log batching, default 200ms
}

// Base implements IngressService around a Driver.
type Base struct {
	ingressv1connect.UnimplementedIngressServiceHandler
	env  *sdk.Env
	drv  Driver
	opts func() Options

	mu       sync.Mutex
	snapshot *ingressv1.RouteSnapshot
	rejected map[string]string
	applyErr error

	tracing atomic.Pointer[map[string]float64] // routes with tracing → their sample ratio

	logMu     sync.Mutex
	backlog   []*ingressv1.AccessLogEntry
	followers map[chan *ingressv1.AccessLogEntry]map[string]bool

	stop     chan struct{}
	stopOnce sync.Once
}

// New loads the saved table. Call Restore once the component is configured.
func New(env *sdk.Env, drv Driver, opts func() Options) (*Base, error) {
	b := &Base{env: env, drv: drv, opts: opts, snapshot: &ingressv1.RouteSnapshot{}, rejected: map[string]string{},
		followers: map[chan *ingressv1.AccessLogEntry]map[string]bool{}, stop: make(chan struct{})}
	if b.opts == nil {
		b.opts = func() Options { return Options{} }
	}
	return b, b.load()
}

func (b *Base) options() Options {
	o := b.opts()
	if o.StatusEvery <= 0 {
		o.StatusEvery = time.Second
	}
	if o.Backlog == 0 {
		o.Backlog = 1000
	}
	if o.BatchEvery <= 0 {
		o.BatchEvery = 200 * time.Millisecond
	}
	return o
}

// Close ends the streams.
func (b *Base) Close() { b.stopOnce.Do(func() { close(b.stop) }) }

// Snapshot is the live table (do not modify it).
func (b *Base) Snapshot() *ingressv1.RouteSnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.snapshot
}

// Restore applies the saved table again (after a restart or a config change).
func (b *Base) Restore(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.setTracing()
	b.applyErr = b.drv.Apply(ctx, b.snapshot)
	return b.applyErr
}

// Err is the last apply failure, if any.
func (b *Base) Err() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.applyErr
}

// SetError records a failure found after Apply (a process that died, an API
// that stopped answering); nil clears it.
func (b *Base) SetError(err error) {
	b.mu.Lock()
	b.applyErr = err
	b.mu.Unlock()
}

func (b *Base) statePath() string {
	if b.env.StateDir == "" {
		return ""
	}
	return filepath.Join(b.env.StateDir, "routes.json")
}

func (b *Base) load() error {
	path := b.statePath()
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := protojson.Unmarshal(data, b.snapshot); err != nil {
		return fmt.Errorf("the saved route table %s is damaged (%w): delete it, and the core sends the routes again within a minute", path, err)
	}
	return nil
}

func (b *Base) save() error {
	path := b.statePath()
	if path == "" {
		return nil
	}
	data, _ := protojson.Marshal(b.snapshot)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("save the route table: %w (is the disk full or read-only?)", err)
	}
	return state.Rename(tmp, path)
}

var label = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidHost reports whether h is a hostname, with an optional leading "*." label.
func ValidHost(h string) bool {
	h = strings.ToLower(h)
	if h == "" || len(h) > 253 {
		return false
	}
	for i, l := range strings.Split(h, ".") {
		if l == "*" && i == 0 {
			continue
		}
		if !label.MatchString(l) {
			return false
		}
	}
	return true
}

// CheckCommon adds the checks every ingress makes: ids, hosts, path prefixes.
func CheckCommon(s *ingressv1.RouteSnapshot, d *componentv1.Diagnostics) {
	bad := func(path, code, msg string) {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: path, Code: code, Message: msg})
	}
	ids := map[string]bool{}
	for i, rt := range s.GetHttpRoutes() {
		p := fmt.Sprintf("/httpRoutes/%d", i)
		switch {
		case rt.Id == "":
			bad(p+"/id", "required", "route id is required")
		case ids[rt.Id]:
			bad(p+"/id", "duplicate", "route id "+rt.Id+" is used twice")
		}
		ids[rt.Id] = true
		if len(rt.Hosts) == 0 {
			bad(p+"/hosts", "required", "a route needs at least one host")
		}
		for j, h := range rt.Hosts {
			hp := fmt.Sprintf("%s/hosts/%d", p, j)
			switch {
			case strings.Contains(h, "*") && !strings.HasPrefix(h, "*.") || strings.Count(h, "*") > 1:
				bad(hp, "wildcard", "a wildcard must be the whole leftmost label, like *.example.com")
			case !ValidHost(h):
				bad(hp, "hostname", fmt.Sprintf("%q is not a valid hostname", h))
			}
		}
		if rt.PathPrefix != "" && !strings.HasPrefix(rt.PathPrefix, "/") {
			bad(p+"/pathPrefix", "format", "a path prefix starts with /")
		}
	}
}

// prune drops the routes the driver finds wrong, so the rest is served (D78).
func (b *Base) prune(s *ingressv1.RouteSnapshot) (*ingressv1.RouteSnapshot, map[string]string) {
	d := b.drv.Check(s)
	if len(d.GetErrors()) == 0 {
		return s, map[string]string{}
	}
	bad := map[string]map[int]string{"httpRoutes": {}, "l4Routes": {}}
	for _, e := range d.Errors {
		parts := strings.SplitN(strings.TrimPrefix(e.Path, "/"), "/", 3)
		if len(parts) < 2 || bad[parts[0]] == nil {
			continue
		}
		if i, err := strconv.Atoi(parts[1]); err == nil {
			if _, seen := bad[parts[0]][i]; !seen {
				bad[parts[0]][i] = e.Message
			}
		}
	}
	out := proto.Clone(s).(*ingressv1.RouteSnapshot)
	why := map[string]string{}
	name := func(list string, i int, id string) string {
		if id != "" {
			return id
		}
		return fmt.Sprintf("%s[%d]", list, i)
	}
	out.HttpRoutes = out.HttpRoutes[:0]
	for i, rt := range s.HttpRoutes {
		if msg, ok := bad["httpRoutes"][i]; ok {
			why[name("httpRoutes", i, rt.Id)] = "not served: " + msg
			continue
		}
		out.HttpRoutes = append(out.HttpRoutes, proto.Clone(rt).(*ingressv1.HttpRoute))
	}
	out.L4Routes = out.L4Routes[:0]
	for i, rt := range s.L4Routes {
		if msg, ok := bad["l4Routes"][i]; ok {
			why[name("l4Routes", i, rt.Id)] = "not listening: " + msg
			continue
		}
		out.L4Routes = append(out.L4Routes, proto.Clone(rt).(*ingressv1.L4Route))
	}
	return out, why
}

// statuses computes every route's status. Callers hold b.mu.
func (b *Base) statuses() []*ingressv1.RouteStatus {
	var out []*ingressv1.RouteStatus
	for _, rt := range b.snapshot.HttpRoutes {
		st := b.drv.Status(rt)
		if st == nil {
			st = &ingressv1.RouteStatus{State: ingressv1.RouteState_ROUTE_STATE_PENDING}
		}
		st.RouteId = rt.Id
		if b.applyErr != nil {
			st.State, st.Message = ingressv1.RouteState_ROUTE_STATE_ERROR, b.applyErr.Error()
		}
		out = append(out, st)
	}
	for _, rt := range b.snapshot.L4Routes {
		if rt.ResourceId == "" { // only the name of a port the router serves (core/deploy nameRawPorts)
			continue
		}
		out = append(out, &ingressv1.RouteStatus{RouteId: rt.Id, State: ingressv1.RouteState_ROUTE_STATE_ERROR,
			Message: "this ingress does not proxy TCP or UDP ports: publish the port through the router (n/caddy)"})
	}
	ids := make([]string, 0, len(b.rejected))
	for id := range b.rejected {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		out = append(out, &ingressv1.RouteStatus{RouteId: id, State: ingressv1.RouteState_ROUTE_STATE_ERROR, Message: b.rejected[id]})
	}
	return out
}

func (b *Base) GetCapabilities(context.Context, *connect.Request[ingressv1.GetCapabilitiesRequest]) (*connect.Response[ingressv1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&ingressv1.GetCapabilitiesResponse{Capabilities: b.drv.Capabilities()}), nil
}

func (b *Base) Validate(_ context.Context, req *connect.Request[ingressv1.ValidateRequest]) (*connect.Response[ingressv1.ValidateResponse], error) {
	return connect.NewResponse(&ingressv1.ValidateResponse{Diagnostics: b.drv.Check(req.Msg.Snapshot)}), nil
}

func (b *Base) ApplyRoutes(ctx context.Context, req *connect.Request[ingressv1.ApplyRoutesRequest]) (*connect.Response[ingressv1.ApplyRoutesResponse], error) {
	s := req.Msg.Snapshot
	if s == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("snapshot is required"))
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if s.Generation < b.snapshot.Generation { // stale: a newer table is already live
		return connect.NewResponse(&ingressv1.ApplyRoutesResponse{AppliedGeneration: b.snapshot.Generation, Statuses: b.statuses()}), nil
	}
	s, rejected := b.prune(s)
	for id, why := range rejected {
		if b.rejected[id] != why {
			b.env.Logger.Warn("route left out", "route", id, "why", why)
		}
	}
	b.snapshot, b.rejected = proto.Clone(s).(*ingressv1.RouteSnapshot), rejected
	b.setTracing()
	b.applyErr = b.drv.Apply(ctx, b.snapshot)
	if err := b.save(); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if b.applyErr != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, b.applyErr)
	}
	b.env.Logger.Info("routes applied", "generation", s.Generation, "http", len(s.HttpRoutes), "left out", len(rejected))
	return connect.NewResponse(&ingressv1.ApplyRoutesResponse{AppliedGeneration: s.Generation, Statuses: b.statuses()}), nil
}

func (b *Base) GetStatus(context.Context, *connect.Request[ingressv1.GetStatusRequest]) (*connect.Response[ingressv1.GetStatusResponse], error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	res := &ingressv1.GetStatusResponse{AppliedGeneration: b.snapshot.Generation, Statuses: b.statuses()}
	if x, ok := b.drv.(ExposureStatuser); ok {
		res.Exposure = x.ExposureStatus()
	}
	return connect.NewResponse(res), nil
}

func (b *Base) WatchStatus(ctx context.Context, _ *connect.Request[ingressv1.WatchStatusRequest], stream *connect.ServerStream[ingressv1.WatchStatusResponse]) error {
	var last *ingressv1.WatchStatusResponse
	for {
		b.mu.Lock()
		cur := &ingressv1.WatchStatusResponse{AppliedGeneration: b.snapshot.Generation, Statuses: b.statuses()}
		b.mu.Unlock()
		if last == nil || !proto.Equal(cur, last) {
			if err := stream.Send(cur); err != nil {
				return err
			}
			last = cur
		}
		select {
		case <-ctx.Done():
			return nil
		case <-b.stop:
			return nil
		case <-time.After(b.options().StatusEvery):
		}
	}
}

// setTracing notes the table's routes with tracing for the log readers, which never take mu.
func (b *Base) setTracing() {
	m := map[string]float64{}
	for _, rt := range b.snapshot.HttpRoutes {
		if rt.Tracing != nil {
			m[rt.Id] = rt.Tracing.SampleRatio
		}
	}
	b.tracing.Store(&m)
}

// trace gives the entry a span when its route has tracing (D462). These routers
// cannot hand the app a span per request, so it stands alone in the entry's trace.
func (b *Base) trace(e *ingressv1.AccessLogEntry) {
	m := b.tracing.Load()
	if m == nil || e.SpanId != "" {
		return
	}
	ratio, on := (*m)[e.RouteId]
	if !on {
		return
	}
	// The request id is the trace id when it can be one (nginx's $request_id).
	if s, ok := tracectx.Begin("00-"+strings.ReplaceAll(e.TraceId, "-", "")+"-0000000000000001-01", ratio); ok {
		e.TraceId, e.SpanId = s.TraceID, s.SpanID
		if e.StartUs == 0 { // the parser had no better: its time is the start of the request
			e.StartUs, e.DurationUs = e.TimeMs*1000, int64(e.DurationMs)*1000
		}
	}
}

// Record keeps an access-log entry and hands it to followers.
func (b *Base) Record(e *ingressv1.AccessLogEntry) {
	b.trace(e)
	keep := b.options().Backlog
	b.logMu.Lock()
	defer b.logMu.Unlock()
	if keep > 0 {
		b.backlog = append(b.backlog, e)
		if over := len(b.backlog) - keep; over > 0 {
			b.backlog = append(b.backlog[:0:0], b.backlog[over:]...)
		}
	}
	for ch, ids := range b.followers {
		if len(ids) > 0 && !ids[e.RouteId] {
			continue
		}
		select {
		case ch <- e:
		default: // a follower that cannot keep up misses entries rather than slowing requests
		}
	}
}

func (b *Base) AccessLogs(ctx context.Context, req *connect.Request[ingressv1.AccessLogsRequest], stream *connect.ServerStream[ingressv1.AccessLogsResponse]) error {
	ids := map[string]bool{}
	for _, id := range req.Msg.RouteIds {
		ids[id] = true
	}
	ch := make(chan *ingressv1.AccessLogEntry, 1024)
	b.logMu.Lock()
	var first []*ingressv1.AccessLogEntry
	for _, e := range b.backlog {
		if len(ids) == 0 || ids[e.RouteId] {
			first = append(first, e)
		}
	}
	if req.Msg.Follow {
		b.followers[ch] = ids
	}
	b.logMu.Unlock()
	defer func() {
		b.logMu.Lock()
		delete(b.followers, ch)
		b.logMu.Unlock()
	}()
	if len(first) > 0 {
		if err := stream.Send(&ingressv1.AccessLogsResponse{Entries: first}); err != nil {
			return err
		}
	}
	if !req.Msg.Follow {
		return nil
	}
	batch := b.options().BatchEvery
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-b.stop:
			return nil
		case e := <-ch:
			entries := []*ingressv1.AccessLogEntry{e}
			deadline := time.After(batch)
		gather:
			for {
				select {
				case e := <-ch:
					entries = append(entries, e)
				case <-deadline:
					break gather
				case <-ctx.Done():
					return nil
				}
			}
			if err := stream.Send(&ingressv1.AccessLogsResponse{Entries: entries}); err != nil {
				return err
			}
		}
	}
}

// HostUnder reports whether host is suffix or below it (case-insensitive).
func HostUnder(host, suffix string) bool {
	host, suffix = strings.ToLower(strings.TrimSuffix(host, ".")), strings.ToLower(strings.Trim(suffix, "."))
	return suffix != "" && (host == suffix || strings.HasSuffix(host, "."+suffix))
}

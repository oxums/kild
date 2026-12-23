package wasm

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/gen/kild/function/v1/functionv1connect"
	"github.com/lu2000luk/kild/plugins/function/internal/manifest"
	"github.com/lu2000luk/kild/plugins/function/wasm/presets"
)

type service struct {
	functionv1connect.UnimplementedFunctionServiceHandler
	r *Runner
}

// version is what the configured binary says it is, asked once per binary.
func (r *Runner) version(name string) (string, error) {
	bin, err := statBinary(name)
	if err != nil {
		return "", err
	}
	r.verMu.Lock()
	defer r.verMu.Unlock()
	if !r.verOf.same(bin) {
		is, err := askVersion(bin.path)
		if err != nil { // not kept: a server that was short of time or memory may do better next time
			return "", err
		}
		r.verIs, r.verOf = is, bin
	}
	return r.verIs, nil
}

var wasiPackages = []string{"wasi:cli", "wasi:clocks", "wasi:filesystem", "wasi:http", "wasi:io", "wasi:random", "wasi:sockets"}

// Of other packages, exactly these versions.
var exactly = []string{"wasi:config@0.2.0-rc.1", "wasi:config@0.2.0-draft-2024-09-27",
	"fermyon:spin/key-value@2.0.0", "fermyon:spin/postgres@2.0.0", "fermyon:spin/rdbms-types@2.0.0", "fermyon:spin/variables@2.0.0"}

func (s *service) GetCapabilities(context.Context, *connect.Request[functionv1.GetCapabilitiesRequest]) (*connect.Response[functionv1.GetCapabilitiesResponse], error) {
	cfg := s.r.settings()
	c := &functionv1.Capabilities{
		Tier:           functionv1.Tier_TIER_ISOLATE,
		Triggers:       []functionv1.Trigger{functionv1.Trigger_TRIGGER_HTTP, functionv1.Trigger_TRIGGER_SCHEDULE, functionv1.Trigger_TRIGGER_QUEUE},
		MaxTimeoutMs:   cfg.MaxTimeoutMs,
		MaxMemoryBytes: cfg.MemoryBytes,
		MaxBundleBytes: cfg.MaxArtifactBytes,
		Concurrency:    "instance: a fresh one for every call, or a warm one where a function asks for it",
		Isolation:      "WebAssembly sandbox per call; all functions of a server share one process, so Wasmtime is the only wall between projects",
		Permissions:    true, Languages: []string{"wasm"}, Presets: presets.IDs(), Interfaces: []string{"wasi-http@0.2", "kild-function@0.1"},
		Artifacts: true, HttpStream: true, EgressPolicy: true, Available: true,
		Fuel: true, WarmReuse: true, DataApi: true, MaxWaitMs: cfg.PoolWaitMs,
	}
	// What tools/f-wasm/src/engine.rs links; TestImportsMatchTheRunner compares them.
	for _, p := range wasiPackages {
		c.Imports = append(c.Imports, p+"@0.2")
	}
	c.Imports = append(c.Imports, exactly...)
	if cfg.Wasi03 {
		c.Interfaces = append(c.Interfaces, "wasi-http@0.3")
		for _, p := range wasiPackages {
			if p != "wasi:io" { // part of the component model itself since 0.3
				c.Imports = append(c.Imports, p+"@0.3")
			}
		}
	}
	v, err := s.r.version(cfg.Binary)
	if err == nil {
		c.Runtimes = []string{v}
		s.r.mu.Lock()
		if p := s.r.cur; p == nil {
			err = s.r.startErr
		} else {
			if p.gvisor {
				c.Isolation = "WebAssembly sandbox per call; all functions of a server share one process, which runs inside gVisor"
			}
			if len(p.targets) == 2 {
				c.CompiledTarget, c.CompiledFuelTarget = p.targets[0], p.targets[1]
				if cfg.FuelDefault > 0 { // then every function counts it
					c.CompiledTarget = p.targets[1]
				}
			}
		}
		s.r.mu.Unlock()
	}
	if err != nil {
		c.Available, c.UnavailableReason = false, err.Error()
	}
	return connect.NewResponse(&functionv1.GetCapabilitiesResponse{Capabilities: c}), nil
}

func (s *service) validate(m *functionv1.Manifest) *manifest.Diag {
	cfg := s.r.settings()
	d := manifest.Common(m, false, 0)
	if len(d.D.Errors) > 0 {
		return d
	}
	if len(m.Files) > 0 {
		d.Error("/files", "wrong_runner", "this runner takes a compiled WebAssembly component, not source files: pick the Deno, workerd or source runner for this function (Settings → Runner), or upload its .wasm file")
	}
	if field, code, err := checkArtifact(m.Artifact, cfg.MaxArtifactBytes); err != nil {
		d.Error(field, code, "%s", err)
	}
	l := m.GetLimits()
	if t := l.GetTimeoutMs(); t > cfg.MaxTimeoutMs {
		d.Error("/limits/timeoutMs", "too_large", "%d ms is over this runner's limit of %d ms: lower it, or raise maxTimeoutMs in the runner's settings", t, cfg.MaxTimeoutMs)
	}
	if b := l.GetMemoryBytes(); b > cfg.MemoryBytes {
		d.Error("/limits/memoryBytes", "too_large", "%d MiB is over this runner's limit of %d MiB: lower it (limits.memoryMb), or raise memoryBytes in the runner's settings", b>>20, cfg.MemoryBytes>>20)
	}
	for i, c := range m.GetEgress().GetAllowCidrs() {
		if _, err := prefix(c); err != nil {
			d.Error(fmt.Sprintf("/egress/allowCidrs/%d", i), "invalid", "%s", err)
		}
	}
	for i, h := range m.GetEgress().GetAllowDomains() {
		if domain(h) == "" {
			d.Error(fmt.Sprintf("/egress/allowDomains/%d", i), "invalid", "the host name is empty: write one like api.example.com or *.example.com, or remove it")
		}
	}
	if len(m.EgressAllow) > 0 { // ignoring it would open what the project closed
		d.Error("/egressAllow", "unsupported", "this runner takes the project's egress policy in egress, not in egressAllow: update Kild's server, which sends the wrong one")
	}
	if p := m.GetPermissions(); len(p.GetRead())+len(p.GetWrite()) > 0 {
		d.Warn("/permissions", "ignored", "WebAssembly functions have no file system: read and write permissions are ignored")
	}
	if _, err := s.r.version(cfg.Binary); err != nil {
		d.Warn("", "unavailable", "%s", err)
	}
	return d
}

func (s *service) Validate(_ context.Context, req *connect.Request[functionv1.ValidateRequest]) (*connect.Response[functionv1.ValidateResponse], error) {
	return connect.NewResponse(&functionv1.ValidateResponse{Diagnostics: s.validate(req.Msg.Manifest).D}), nil
}

var errNotReady = connect.NewError(connect.CodeUnavailable, errors.New("the runner has no settings yet: wait until the component is started"))

func (s *service) PutArtifact(_ context.Context, st *connect.ClientStream[functionv1.PutArtifactRequest]) (*connect.Response[functionv1.PutArtifactResponse], error) {
	invalid := func(err error) error { return connect.NewError(connect.CodeInvalidArgument, err) }
	arts := s.r.store()
	if arts == nil {
		return nil, errNotReady
	}
	var art *functionv1.Artifact
	if st.Receive() {
		art = st.Msg().GetArtifact()
	} else if err := st.Err(); err != nil {
		return nil, err
	}
	if art == nil {
		return nil, invalid(errors.New("an upload's first message must name the artifact"))
	}
	most := s.r.settings().MaxArtifactBytes
	if art.MediaType == compiledType { // checked when it is loaded: here it is a file
		most = s.r.settings().CacheBytes
	}
	if field, _, err := checkFile(art, most); err != nil {
		return nil, invalid(fmt.Errorf("%s: %w", field, err))
	}
	err := arts.put(art, func() ([]byte, error) {
		if !st.Receive() {
			if err := st.Err(); err != nil {
				return nil, err
			}
			return nil, io.EOF
		}
		c, ok := st.Msg().Msg.(*functionv1.PutArtifactRequest_Chunk)
		if !ok {
			return nil, errUpload{errors.New("an upload names its artifact once, then sends only chunks")}
		}
		return c.Chunk, nil
	})
	var theirs errUpload
	var ce *connect.Error
	switch {
	case err == nil:
		return connect.NewResponse(&functionv1.PutArtifactResponse{}), nil
	case errors.As(err, &theirs):
		return nil, invalid(err)
	case errors.As(err, &ce):
		return nil, err
	}
	return nil, connect.NewError(connect.CodeInternal, err)
}

func (s *service) Deploy(ctx context.Context, req *connect.Request[functionv1.DeployRequest]) (*connect.Response[functionv1.DeployResponse], error) {
	if err := s.validate(req.Msg.Manifest).Err(); err != nil {
		return nil, err
	}
	if s.r.store() == nil {
		return nil, errNotReady
	}
	if c := req.Msg.Manifest.Artifact.Compiled; c != nil {
		if err := checkCompiled(c, s.r.settings()); err != nil {
			s.r.log.Warn("compiled code for a function is not usable, so it is compiled here", "function", req.Msg.Manifest.FunctionId, "err", err)
			req.Msg.Manifest.Artifact.Compiled = nil
		} else if s.r.arts.has(req.Msg.Manifest.Artifact) && !s.r.arts.has(blob(c)) {
			return connect.NewResponse(&functionv1.DeployResponse{MissingCompiled: true}), nil
		}
	}
	d, err := s.r.deploy(ctx, req.Msg.Manifest)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&functionv1.DeployResponse{Deployment: d, MissingArtifact: d == nil}), nil
}

// deploy loads m in place of what serves now. nil without an error: its
// component must be uploaded first.
func (r *Runner) deploy(ctx context.Context, m *functionv1.Manifest) (*functionv1.Deployment, error) {
	id, code := m.FunctionId, codeOf(m)
	limit := ms(r.settings().CompileTimeoutMs)
	late := func() error {
		if ctx.Err() != nil && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return connect.NewError(connect.CodeCanceled, ctx.Err())
		}
		return connect.NewError(connect.CodeDeadlineExceeded, fmt.Errorf("the component was not compiled and loaded within %s: big components take long the first time, and what is compiled is kept, so deploy it again; or raise compileTimeoutMs (or compileJobs, when many deploy at once) in the runner's settings", limit))
	}
	wctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	unlock, err := r.lockFn(wctx, id)
	if err != nil {
		return nil, late()
	}
	mine, alone := true, false // the lock, and the one for deploys that must be alone
	defer func() {
		if mine {
			unlock()
		}
	}()
	if !r.arts.has(m.Artifact) {
		return nil, nil
	}
	for {
		p, err := r.process(wctx)
		if err != nil {
			if wctx.Err() != nil {
				return nil, late()
			}
			return nil, err
		}
		r.tell(p, r.settings())
		r.mu.Lock()
		s, h := r.spec(m)
		if f := r.fns[id]; f != nil {
			if f.bad == code {
				r.mu.Unlock()
				return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New(quarantined))
			}
			if r.cur == p && p.loaded[id] == h {
				d := r.view(f)
				r.mu.Unlock()
				return d, nil
			}
		}
		r.mu.Unlock()

		answer := make(chan error, 1)
		go func() { answer <- p.call(r.ctx, command{Op: "deploy", Function: s}, id) }()
		select {
		case err = <-answer:
		case <-wctx.Done():
			mine = false
			go func() { defer unlock(); r.undo(p, id, code, <-answer) }()
			return nil, late()
		}
		r.spoiled(p, id, m)
		var why refused
		switch {
		case errors.As(err, &why):
			if !r.arts.intact(m.Artifact.Digest) { // the disk's fault, not the component's
				r.arts.drop(m.Artifact.Digest)
				return nil, nil
			}
			return nil, connect.NewError(connect.CodeFailedPrecondition, why)
		case errors.Is(err, errGone) && slices.Equal(p.lost, []string{id}):
			r.quarantine(m, code)
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New(quarantined))
		case errors.Is(err, errGone):
			// It stopped before it had this one, or while it loaded several: try
			// again, one at a time ("" is no function's id), to know whose fault it is.
			if !alone {
				free, err := r.lockFn(wctx, "")
				if err != nil {
					return nil, late()
				}
				defer free()
				alone = true
			}
			continue
		case err != nil:
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("the runner is shutting down: deploy again in a moment (%w)", err))
		}
		if f := r.commit(p, m, h); f != nil {
			r.save(f)
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.view(f), nil
		} // p was replaced meanwhile: load it on the new one too
	}
}

// commit makes m the function's version if p still takes the calls.
func (r *Runner) commit(p *proc, m *functionv1.Manifest, hash string) *fn {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur != p {
		return nil
	}
	f := &fn{m: m, at: time.Now(), logs: newRing()}
	if old := r.fns[m.FunctionId]; old != nil {
		f.logs = old.logs
	}
	r.fns[m.FunctionId] = f
	p.loaded[m.FunctionId] = hash
	delete(p.failed, m.FunctionId)
	r.changed()
	return f
}

// undo puts back what is deployed after a deploy nobody waited for: it was
// reported as failed, so its version must not serve.
func (r *Runner) undo(p *proc, id, code string, err error) {
	r.mu.Lock()
	f := r.fns[id]
	again := false
	if err == nil {
		delete(p.loaded, id) // it runs something else now
		again = f != nil && r.wants(p, f)
	}
	r.mu.Unlock()
	switch {
	case errors.Is(err, errGone):
		if f != nil && codeOf(f.m) != code {
			r.mu.Lock()
			f.bad = code
			r.mu.Unlock()
			r.save(f)
		}
	case again:
		r.wake()
	case err == nil:
		_ = r.unload(p, id)
	}
}

// quarantine remembers that m's code stopped the process. A version that
// served before goes on.
func (r *Runner) quarantine(m *functionv1.Manifest, code string) {
	r.mu.Lock()
	f := r.fns[m.FunctionId]
	if f == nil {
		f = &fn{m: m, at: time.Now(), logs: newRing()}
		r.fns[m.FunctionId] = f
	}
	f.bad = code
	r.changed()
	r.mu.Unlock()
	r.save(f)
}

// view is a function's state. r.mu is held.
func (r *Runner) view(f *fn) *functionv1.Deployment {
	id := f.m.FunctionId
	d := &functionv1.Deployment{FunctionId: id, Version: f.m.Version, DeployedAtMs: f.at.UnixMilli(), State: "starting", EgressDevice: f.m.GetEgress().GetDevice()}
	if f.m.Artifact.GetNative() {
		d.NativeDigest = f.m.Artifact.Digest
	}
	if r.cur != nil {
		d.Runtime = r.cur.version
		d.TokenEndsAtMs = r.cur.access[id].Ends
		r.cur.mu.Lock()
		d.Exports = r.cur.exports[id]
		r.cur.mu.Unlock()
	}
	switch {
	case r.cur != nil && r.cur.loaded[id] != "":
		d.State = "running"
	case f.bad == codeOf(f.m):
		d.State, d.Message = "failed", quarantined
	case r.cur != nil && r.cur.failed[id].why != "":
		d.State, d.Message = "failed", r.cur.failed[id].why
	case r.cur == nil && r.startErr != nil:
		d.State, d.Message = "failed", "the function runner does not run: "+r.startErr.Error()
	default:
		d.Message = "the runner process is starting and loads this function"
	}
	return d
}

func (s *service) Invoke(ctx context.Context, req *connect.Request[functionv1.InvokeRequest]) (*connect.Response[functionv1.InvokeResponse], error) {
	res, err := s.r.invoke(ctx, req.Msg, rand.Text)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

// GetStreamEndpoint waits (up to startTimeoutMs) until every function is
// loaded, so that a restart is not taken for lost functions.
func (s *service) GetStreamEndpoint(ctx context.Context, _ *connect.Request[functionv1.GetStreamEndpointRequest]) (*connect.Response[functionv1.GetStreamEndpointResponse], error) {
	p, err := s.r.process(ctx)
	if err != nil {
		return nil, err
	}
	wctx, cancel := context.WithTimeout(ctx, ms(s.r.settings().StartTimeoutMs))
	defer cancel()
	_ = s.r.until(wctx, func() bool {
		if s.r.cur != nil {
			p = s.r.cur
		}
		return !p.loadedAt.IsZero()
	})
	return connect.NewResponse(&functionv1.GetStreamEndpointResponse{Endpoint: p.endpoint}), nil
}

func (s *service) Remove(ctx context.Context, req *connect.Request[functionv1.RemoveRequest]) (*connect.Response[functionv1.RemoveResponse], error) {
	if req.Msg.FunctionId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("/functionId: required"))
	}
	if err := s.r.remove(ctx, req.Msg.FunctionId); err != nil {
		return nil, err
	}
	return connect.NewResponse(&functionv1.RemoveResponse{}), nil
}

func (r *Runner) remove(ctx context.Context, id string) error {
	if r.store() == nil {
		return errNotReady
	}
	unlock, err := r.lockFn(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	if err := os.Remove(r.fileOf(id)); err != nil && !errors.Is(err, os.ErrNotExist) { // first: it must not come back after a restart
		return connect.NewError(connect.CodeInternal, fmt.Errorf("the function's saved settings could not be deleted, so it was not removed: %w. Make the runner's state directory writable for Kild's user and remove it again", err))
	}
	r.mu.Lock()
	delete(r.fns, id)
	delete(r.access, id)
	var on []*proc // one that is being loaded finds out itself, at the end
	if p := r.cur; p != nil && (p.loaded[id] != "" || p.failed[id].why != "") {
		on = append(on, p)
		delete(p.loaded, id)
		delete(p.failed, id)
	}
	r.changed()
	r.mu.Unlock()
	for _, p := range on {
		p.mu.Lock()
		delete(p.exports, id)
		p.mu.Unlock()
		if err := r.unload(p, id); err != nil && !errors.Is(err, errGone) {
			return err
		}
	}
	_ = r.share() // the other processes drop its token; one that does not is ended
	return nil
}

func (s *service) List(context.Context, *connect.Request[functionv1.ListRequest]) (*connect.Response[functionv1.ListResponse], error) {
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	res := &functionv1.ListResponse{}
	for _, f := range s.r.fns {
		res.Deployments = append(res.Deployments, s.r.view(f))
	}
	slices.SortFunc(res.Deployments, func(a, b *functionv1.Deployment) int { return strings.Compare(a.FunctionId, b.FunctionId) })
	return connect.NewResponse(res), nil
}

// defaultLogs is how many lines Logs returns when the caller names no number.
const defaultLogs = 500

func (s *service) Logs(ctx context.Context, req *connect.Request[functionv1.LogsRequest]) (*connect.Response[functionv1.LogsResponse], error) {
	in := req.Msg
	s.r.mu.Lock()
	f, cfg := s.r.fns[in.FunctionId], s.r.cfg
	s.r.mu.Unlock()
	if f == nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("function %s is not deployed on this runner", in.FunctionId))
	}
	limit := int(min(in.Limit, math.MaxInt32))
	if in.InvocationId != "" {
		// limit is how many lines the call printed when the caller knows it
		// (Usage.log_lines): then there is nothing to wait for once they are here.
		want := limit
		if want == 0 {
			want = math.MaxInt
		}
		wctx, cancel := context.WithTimeout(ctx, ms(cfg.LogSettleMs))
		defer cancel()
		lines := f.logs.call(wctx, in.InvocationId, want)
		if limit > 0 && len(lines) > limit {
			lines = lines[:limit]
		}
		return connect.NewResponse(&functionv1.LogsResponse{Lines: lines}), nil
	}
	if limit == 0 {
		limit = defaultLogs
	}
	lines, next := f.logs.since(in.AfterSeq, limit), in.AfterSeq
	if len(lines) > 0 {
		next = lines[len(lines)-1].Seq
	}
	return connect.NewResponse(&functionv1.LogsResponse{Lines: lines, NextSeq: next}), nil
}

package api

// The function editor's development copy on process runners (D122,
// core/functions/devproc.go): Test on f/source or f/oci builds and starts a
// temporary deployment of the working copy (the resource <id>-dev), the
// client follows it here, then tests it with test-function-workcopy.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"sync"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/functions"
	"github.com/lu2000luk/kild/core/store"
)

// FunctionDevCopy is the development copy of a function's working copy.
type FunctionDevCopy struct {
	functions.DevCopy
	Current bool `json:"current" doc:"It runs your current working copy (with the current variables): tests reach this code once state is ready. False: start it again (POST)."`
}

// FunctionDevLogLine is one line of a development copy's log, for both runner tiers.
type FunctionDevLogLine struct {
	Seq    uint64 `json:"seq"`
	TimeMs int64  `json:"timeMs"`
	Level  string `json:"level,omitempty" doc:"error, warn, info or debug, when known."`
	Stream string `json:"stream,omitempty" enum:"build,stdout,stderr,system," doc:"build: its image build; stdout and stderr: what it printed; system: Kild's notes (start, health check, stop)."`
	Text   string `json:"text"`
}

// devVersions remembers the development copy version of prepared working
// copies, so the polled GET does not ask the runner to prepare each time.
var devVersions = struct {
	sync.Mutex
	m map[string]string
}{m: map[string]string{}}

func devWorkcopyKey(head *domain.Revision, wc FunctionWorkcopy) string {
	h := sha256.Sum256(mustJSON(wc.Spec))
	return wc.FunctionID + "\x00" + strconv.FormatInt(head.Number, 10) + "\x00" + hex.EncodeToString(h[:])
}

func rememberDevVersion(key, ver string) {
	devVersions.Lock()
	defer devVersions.Unlock()
	if len(devVersions.m) > 1000 {
		clear(devVersions.m)
	}
	devVersions.m[key] = ver
}

// devPrepared is the caller's working copy of function id prepared to run
// (prepareFunction), refusing fetched code and code with errors.
func (s *Server) devPrepared(ctx context.Context, p *auth.Principal, e *domain.Environment, head *domain.Revision, id string, r *domain.Resource) (*domain.Resource, string, error) {
	wc, err := s.workcopy(ctx, p, e, head, id, r)
	if err != nil {
		return nil, "", err
	}
	if wc.Spec.Fetched() {
		return nil, "", fmt.Errorf("%w: %s takes its code from its source at deploy, so it has no working copy to run: test the deployed version (POST /v1/functions/%s/test)", store.ErrInvalid, r.Name, id)
	}
	nr, chk, err := s.prepareFunction(ctx, e, head, id, r, wc.Spec, "")
	if err != nil {
		return nil, "", err
	}
	if len(chk.Errors) > 0 {
		return nil, "", checkProblem(chk)
	}
	ver := functions.DevCopyVersion(nr)
	rememberDevVersion(devWorkcopyKey(head, wc), ver)
	return nr, ver, nil
}

// devCurrent reports whether version ver runs the caller's current working copy.
func (s *Server) devCurrent(ctx context.Context, p *auth.Principal, e *domain.Environment, head *domain.Revision, id string, r *domain.Resource, ver string) bool {
	wc, err := s.workcopy(ctx, p, e, head, id, r)
	if err != nil {
		return false
	}
	devVersions.Lock()
	known, ok := devVersions.m[devWorkcopyKey(head, wc)]
	devVersions.Unlock()
	if !ok {
		if _, known, err = s.devPrepared(ctx, p, e, head, id, r); err != nil {
			return false
		}
	}
	return known == ver
}

// isolateDevCopy is the answer for an isolate runner: nothing to start.
func isolateDevCopy() FunctionDevCopy {
	return FunctionDevCopy{DevCopy: functions.DevCopy{State: functions.DevReady,
		Message: "Isolate runners (f/deno, f/workerd) start the development copy at each test: nothing to build or wait for"}, Current: true}
}

// functionDevLogs is the development copy's log after seq after: the
// runner's own (isolate) or its deployments' build and process lines (process).
func (s *Server) functionDevLogs(ctx context.Context, e *domain.Environment, head *domain.Revision, id string, r *domain.Resource, after uint64) ([]FunctionDevLogLine, uint64, error) {
	out := []FunctionDevLogLine{}
	if functions.Of(r).Tier != functions.TierIsolate {
		next := after
		for _, l := range s.logs.lines(ctx, functions.DevID(id), after, 0, nil) {
			out = append(out, FunctionDevLogLine{Seq: l.Seq, TimeMs: l.TimeMs, Level: l.Level, Stream: l.Stream, Text: l.Text})
			next = l.Seq
		}
		return out, next, nil
	}
	runner, err := s.fn.Runner(ctx, s.envChain(ctx, e), head.Document, r)
	if err != nil {
		return nil, after, err
	}
	lines, next, err := s.fn.DevLogs(ctx, runner, id, after)
	if err != nil {
		return nil, after, problem(http.StatusConflict, "runner_unreachable", "Runner not reachable", err.Error())
	}
	for _, l := range lines {
		out = append(out, FunctionDevLogLine{Seq: l.Seq, TimeMs: l.TimeMs, Level: l.Level, Stream: "stdout", Text: l.Text})
	}
	return out, next, nil
}

func (s *Server) registerFunctionDev() {
	tags := []string{"Functions"}
	type idIn struct {
		ID string `path:"id" doc:"The function's resource id."`
	}
	type devOut struct{ Body FunctionDevCopy }
	const follow = " Follow it with GET /v1/functions/{id}/workcopy/dev (state) and GET /v1/functions/{id}/workcopy/logs (build and run log); test it with POST /v1/functions/{id}/workcopy/test once state is ready."

	huma.Register(s.api, huma.Operation{OperationID: "start-function-dev-copy", Method: http.MethodPost, Path: "/v1/functions/{id}/workcopy/dev", Tags: tags,
		Summary: "Start the development copy of your working copy",
		Description: "On a process runner (f/source, f/oci) testing unsaved code needs a container of it: this builds and starts one as a temporary deployment beside the deployed function " +
			"(resource <id>-dev: no domains, schedules or queue consumers, one replica, the deployed version's variables). " +
			"Calling it again for the same code returns the copy already on its way or running (no new build); for newer code it cancels the older build and starts again. " +
			"It is removed after functions.editor.dev_idle without tests or watchers, and cancelled when not running after functions.editor.dev_start_timeout. " +
			"On an isolate runner (f/deno, f/workerd) there is nothing to start: it answers state ready." + follow},
		func(ctx context.Context, in *idIn) (*devOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, head, r, err := s.fnResource(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			nr, _, err := s.devPrepared(ctx, p, e, head, in.ID, r)
			if err != nil {
				return nil, s.fail(err)
			}
			c, err := s.fn.DevStart(ctx, e, head, in.ID, nr)
			if err != nil {
				return nil, s.fail(err)
			}
			if !c.Process {
				return &devOut{isolateDevCopy()}, nil
			}
			return &devOut{FunctionDevCopy{DevCopy: *c, Current: true}}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-function-dev-copy", Method: http.MethodGet, Path: "/v1/functions/{id}/workcopy/dev", Tags: tags,
		Summary: "The development copy of your working copy",
		Description: "Its state (none, waiting, building, starting, ready, failed, cancelled), message and whether it runs your current working copy (current). " +
			"Asking counts as watching it: functions.editor.dev_idle starts again. Live: deployment.updated and resource.status events on env.<id> for the resource <id>-dev." + follow},
		func(ctx context.Context, in *idIn) (*devOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, head, r, err := s.fnResource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if functions.Of(r).Tier == functions.TierIsolate {
				return &devOut{isolateDevCopy()}, nil
			}
			c, err := s.fn.DevStatus(ctx, e.ID, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			out := FunctionDevCopy{DevCopy: *c}
			if c.State != functions.DevNone {
				out.Current = s.devCurrent(ctx, p, e, head, in.ID, r, c.Version)
			}
			return &devOut{out}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "stop-function-dev-copy", Method: http.MethodDelete, Path: "/v1/functions/{id}/workcopy/dev", Tags: tags,
		Summary: "Stop the development copy", DefaultStatus: http.StatusOK,
		Description: "Cancels its build and stops it if it runs (the deployed function is not touched). The next start builds it again. Returns the copy now."},
		func(ctx context.Context, in *idIn) (*devOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, r, err := s.fnResource(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if functions.Of(r).Tier == functions.TierIsolate {
				return &devOut{isolateDevCopy()}, nil
			}
			by := p.User.Name
			if by == "" {
				by = p.User.Email
			}
			if err := s.fn.DevStop(ctx, e.ID, in.ID, by); err != nil {
				return nil, s.fail(err)
			}
			c, err := s.fn.DevStatus(ctx, e.ID, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &devOut{FunctionDevCopy{DevCopy: *c}}, nil
		})
}

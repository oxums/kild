// Package fake is f/fake: an isolate-tier function runner that runs no code.
// It keeps deployed manifests (in its state directory, so they survive a
// restart) and answers every call the way the shared bootstrap would route
// it: an HTTP call gets a JSON echo of the request and the deployed version;
// a schedule trigger with the right token gets 204; a queue trigger acks
// every message except those whose body has "retry": true. For dev mode, UI
// work, the parity harness and the conformance suite.
package fake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/gen/kild/function/v1/functionv1connect"
	"github.com/lu2000luk/kild/plugins/function/internal/manifest"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/sim"
)

const ID = "f/fake"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	LatencyMs int       `json:"latencyMs"`
	Chaos     sim.Chaos `json:"chaos"`
}

var instanceSchema = sim.WithChaos(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Fake functions",
  "properties": {
    "latencyMs": {"type": "integer", "default": 3, "minimum": 0, "maximum": 60000, "title": "Call latency",
      "description": "How long each pretend call takes.", "x-ui": {"group": "Simulation", "order": 1, "unit": "ms"}}
  }
}`)

type deployed struct {
	m  *functionv1.Manifest
	at time.Time
}

type runner struct {
	functionv1connect.UnimplementedFunctionServiceHandler
	env   *sdk.Env
	cfg   sdk.Config[Config]
	chaos *sim.Chaotic

	mu   sync.Mutex
	fns  map[string]*deployed
	logs map[string][]*functionv1.LogLine
	seq  uint64
}

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	r := &runner{env: env, chaos: sim.NewChaotic(env), fns: map[string]*deployed{}, logs: map[string][]*functionv1.LogLine{}}
	if err := r.load(); err != nil {
		return nil, err
	}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "function", Version: "0.1.0", DisplayName: "Fake functions", Icon: "zap",
			Description:    "Pretends to run functions: echoes requests, acks queue messages. For dev mode, UI work and tests.",
			Contracts:      map[string][]string{"function": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
		},
		Configure: func(_ context.Context, raw json.RawMessage) error {
			cfg, err := r.cfg.Set(raw)
			if err != nil {
				return err
			}
			r.chaos.Apply(cfg.Chaos)
			return nil
		},
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(functionv1connect.NewFunctionServiceHandler(r, opts...))
		},
		Health: r.chaos.Health,
		Close:  r.chaos.Stop,
	}, nil
}

func (r *runner) path() string {
	if r.env.StateDir == "" {
		return ""
	}
	return filepath.Join(r.env.StateDir, "functions.json")
}

func (r *runner) load() error {
	p := r.path()
	if p == "" {
		return nil
	}
	data, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var list []json.RawMessage
	if err := json.Unmarshal(data, &list); err != nil {
		return fmt.Errorf("read %s: %w", p, err)
	}
	for _, raw := range list {
		m := &functionv1.Manifest{}
		if protojson.Unmarshal(raw, m) == nil {
			r.fns[m.FunctionId] = &deployed{m: m, at: time.Now()}
		}
	}
	return nil
}

// save writes atomically. Callers hold r.mu.
func (r *runner) save() error {
	p := r.path()
	if p == "" {
		return nil
	}
	list := make([]json.RawMessage, 0, len(r.fns))
	for _, d := range r.fns {
		b, err := protojson.Marshal(d.m)
		if err != nil {
			return err
		}
		list = append(list, b)
	}
	data, _ := json.Marshal(list)
	if err := os.WriteFile(p+".tmp", data, 0o600); err != nil {
		return err
	}
	return os.Rename(p+".tmp", p)
}

func (r *runner) logLocked(fid, level, text string) *functionv1.LogLine {
	r.seq++
	l := &functionv1.LogLine{Seq: r.seq, TimeMs: time.Now().UnixMilli(), Level: level, Text: text, FunctionId: fid}
	ls := append(r.logs[fid], l)
	if len(ls) > 500 {
		ls = ls[len(ls)-500:]
	}
	r.logs[fid] = ls
	return l
}

func (r *runner) GetCapabilities(context.Context, *connect.Request[functionv1.GetCapabilitiesRequest]) (*connect.Response[functionv1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&functionv1.GetCapabilitiesResponse{Capabilities: &functionv1.Capabilities{
		Tier: functionv1.Tier_TIER_ISOLATE, Runtimes: []string{"fake 1"}, Available: true,
		Triggers:    []functionv1.Trigger{functionv1.Trigger_TRIGGER_HTTP, functionv1.Trigger_TRIGGER_SCHEDULE, functionv1.Trigger_TRIGGER_QUEUE},
		Concurrency: "unlimited", Isolation: "none: no code runs", Languages: []string{"typescript", "javascript"}, Permissions: true,
	}}), nil
}

func (r *runner) Validate(_ context.Context, req *connect.Request[functionv1.ValidateRequest]) (*connect.Response[functionv1.ValidateResponse], error) {
	return connect.NewResponse(&functionv1.ValidateResponse{Diagnostics: manifest.Common(req.Msg.Manifest, true, 10<<20).D}), nil
}

func (r *runner) Deploy(_ context.Context, req *connect.Request[functionv1.DeployRequest]) (*connect.Response[functionv1.DeployResponse], error) {
	m := req.Msg.Manifest
	if err := manifest.Common(m, true, 10<<20).Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.fns[m.FunctionId]
	if d == nil || d.m.Version != m.Version || m.Version == "" {
		d = &deployed{m: m, at: time.Now()}
		r.fns[m.FunctionId] = d
		r.logLocked(m.FunctionId, "info", "deployed version "+m.Version+" ("+m.Entry+")")
		if err := r.save(); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	return connect.NewResponse(&functionv1.DeployResponse{Deployment: view(d)}), nil
}

func view(d *deployed) *functionv1.Deployment {
	return &functionv1.Deployment{FunctionId: d.m.FunctionId, Version: d.m.Version, State: "running", DeployedAtMs: d.at.UnixMilli(), Runtime: "fake 1"}
}

func header(h []*functionv1.Header, name string) string {
	for _, x := range h {
		if strings.EqualFold(x.Name, name) {
			return x.Value
		}
	}
	return ""
}

func (r *runner) Invoke(ctx context.Context, req *connect.Request[functionv1.InvokeRequest]) (*connect.Response[functionv1.InvokeResponse], error) {
	start := time.Now()
	r.mu.Lock()
	d := r.fns[req.Msg.FunctionId]
	r.mu.Unlock()
	if d == nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("function %s is not deployed on this runner: deploy it first", req.Msg.FunctionId))
	}
	if ms := r.cfg.Get().LatencyMs; ms > 0 {
		select {
		case <-time.After(time.Duration(ms) * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	hr := req.Msg.GetRequest()
	res := &functionv1.InvokeResponse{Status: 200, Headers: []*functionv1.Header{{Name: "content-type", Value: "application/json"}}}
	kind, token := header(hr.GetHeaders(), "x-kild-trigger"), header(hr.GetHeaders(), "x-kild-trigger-token")
	var line string
	switch {
	case kind == "schedule" && token != "" && token == d.m.TriggerToken:
		res.Status, res.Headers, line = 204, nil, "scheduled run"
	case kind == "queue" && token != "" && token == d.m.TriggerToken:
		var batch struct {
			Queue    string `json:"queue"`
			Messages []struct {
				ID   string          `json:"id"`
				Body json.RawMessage `json:"body"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(hr.GetBody(), &batch)
		retry := []string{}
		for _, m := range batch.Messages {
			var b struct {
				Retry bool `json:"retry"`
			}
			if json.Unmarshal(m.Body, &b) == nil && b.Retry {
				retry = append(retry, m.ID)
			}
		}
		res.Body, _ = json.Marshal(map[string]any{"retry": retry})
		line = fmt.Sprintf("queue %s: %d message(s), %d to retry", batch.Queue, len(batch.Messages), len(retry))
	default:
		res.Body, _ = json.Marshal(map[string]any{"runner": ID, "functionId": d.m.FunctionId, "version": d.m.Version, "trigger": req.Msg.Trigger.String(),
			"method": hr.GetMethod(), "path": hr.GetPath(), "query": hr.GetQuery(), "body": string(hr.GetBody())})
		line = hr.GetMethod() + " " + hr.GetPath()
	}
	r.mu.Lock()
	res.Logs = []*functionv1.LogLine{r.logLocked(d.m.FunctionId, "info", line)}
	r.mu.Unlock()
	res.DurationMs = uint32(time.Since(start).Milliseconds()) //nolint:gosec // short
	return connect.NewResponse(res), nil
}

func (r *runner) Remove(_ context.Context, req *connect.Request[functionv1.RemoveRequest]) (*connect.Response[functionv1.RemoveResponse], error) {
	if req.Msg.FunctionId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("/functionId: required"))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.fns, req.Msg.FunctionId)
	delete(r.logs, req.Msg.FunctionId)
	if err := r.save(); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&functionv1.RemoveResponse{}), nil
}

func (r *runner) List(context.Context, *connect.Request[functionv1.ListRequest]) (*connect.Response[functionv1.ListResponse], error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := &functionv1.ListResponse{}
	for _, d := range r.fns {
		out.Deployments = append(out.Deployments, view(d))
	}
	sort.Slice(out.Deployments, func(i, j int) bool { return out.Deployments[i].FunctionId < out.Deployments[j].FunctionId })
	return connect.NewResponse(out), nil
}

func (r *runner) Logs(_ context.Context, req *connect.Request[functionv1.LogsRequest]) (*connect.Response[functionv1.LogsResponse], error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fns[req.Msg.FunctionId] == nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("function %s is not deployed on this runner", req.Msg.FunctionId))
	}
	out := &functionv1.LogsResponse{NextSeq: req.Msg.AfterSeq}
	for _, l := range r.logs[req.Msg.FunctionId] {
		if l.Seq > req.Msg.AfterSeq {
			out.Lines = append(out.Lines, l)
			out.NextSeq = l.Seq
		}
	}
	return connect.NewResponse(out), nil
}

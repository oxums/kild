package api

import (
	"context"
	"net/http"
	"os"
	"runtime"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/build"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
)

// newLimiter wires builder.limits.* (D393) to who may make cgroups here: this
// process when it is root, else the kild agent.
func (s *Server) newLimiter() *build.Limiter {
	l := &build.Limiter{Config: s.cfg, Log: s.log.With("area", "build"), Memory: totalMemory,
		Install: func() string { return s.instanceID(context.Background()) }}
	if runtime.GOOS == "linux" && os.Geteuid() == 0 {
		l.Holder = &build.LocalHolder{Config: s.cfg}
	} else if h, ok := s.agent.(build.Holder); ok {
		l.Holder = h
	}
	return l
}

// totalMemory is all the memory of this machine, 0 when that is not known.
func totalMemory() uint64 {
	h, err := deploy.ReadHostMemory()
	if err != nil {
		return 0
	}
	return h.TotalBytes
}

// BuildLimit is how much of one thing a build may have.
type BuildLimit struct {
	Value   float64     `json:"value" doc:"vCPUs, or bytes. 0: no limit."`
	Setting string      `json:"setting,omitempty" doc:"The setting that counts: builder.limits.*, or builder.microvm.* for a microVM without a limit."`
	Ref     *config.Ref `json:"ref,omitempty" doc:"Where it is set. Left out: for the whole server."`
	Asked   float64     `json:"asked,omitempty" doc:"What is asked for, when the build gets something else."`
	Most    float64     `json:"most,omitempty" doc:"The most a build gets on this server: builder.limits.max_*, or for a microVM builder.microvm.max_memory when that is less. Left out: no bound."`
	Machine float64     `json:"machine,omitempty" doc:"What this machine has. Left out: not known."`
}

// BuildLimitsView is what one build may have, and whether Kild can hold it to that.
type BuildLimitsView struct {
	CPU     BuildLimit `json:"cpu"`
	Memory  BuildLimit `json:"memory"`
	MicroVM bool       `json:"microvm" doc:"Builds here run in microVMs (builder.isolation)."`
	Notes   []string   `json:"notes" nullable:"false" doc:"What was asked for and is not given, as the build's log says it."`
	Problem string     `json:"problem,omitempty" doc:"Why this server cannot hold a build to a limit, and the way out. A build with a limit fails then."`
}

func (s *Server) registerBuildLimits() {
	type buildLimitsIn struct {
		WorkspaceID   string `query:"workspaceId" doc:"Include this workspace's settings."`
		ProjectID     string `query:"projectId" doc:"Include this project's settings, and its workspace's."`
		EnvironmentID string `query:"environmentId" doc:"Include this environment's settings."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-build-limits", Method: http.MethodGet, Path: "/v1/build/limits", Tags: []string{"Settings"},
		Summary: "What one build may use", Description: "CPU and memory of one build in the given scope, after the server's upper bound and this machine's size, with the setting that decides. Change them with the settings builder.limits.cpu and builder.limits.memory (PUT /v1/config/{scope}/{key}). Builds on GitHub Actions, GitLab CI and Forgejo have no limit from here."},
		func(ctx context.Context, in *buildLimitsIn) (*struct{ Body BuildLimitsView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			chain, err := s.chain(ctx, p, ChainQuery{WorkspaceID: in.WorkspaceID, ProjectID: in.ProjectID, EnvironmentID: in.EnvironmentID})
			if err != nil {
				return nil, s.fail(err)
			}
			v := BuildLimitsView{Notes: []string{}}
			m := s.limiter.Machine()
			_, v.MicroVM = build.IsolationFor(s.cfg, chain, false)
			l, err := build.LimitsFor(s.cfg, chain, m, v.MicroVM)
			if err != nil {
				return nil, s.fail(err)
			}
			maxCPU, maxMemory := build.MaxLimits(s.cfg)
			if v.MicroVM && s.isolator != nil {
				if all := s.isolator.MaxMemory(); all > 0 && (maxMemory == 0 || all < maxMemory) {
					maxMemory = all
				}
				if fits, err := s.isolator.LimitsFor(chain); err != nil {
					v.Problem = connectMsg(err)
				} else {
					l = fits
				}
			}
			view := func(l build.Limit, unit float64, most, has uint64) BuildLimit {
				return BuildLimit{Value: float64(l.Value) / unit, Setting: l.Key, Ref: l.Ref, Asked: float64(l.Asked) / unit, Most: float64(most) / unit, Machine: float64(has) / unit}
			}
			v.CPU, v.Memory = view(l.CPU, 1000, maxCPU, uint64(m.CPUMillis)), view(l.Memory, 1, maxMemory, m.MemoryBytes)
			v.Notes = append(v.Notes, l.Notes...)
			if !v.MicroVM {
				v.Problem = s.limiter.Problem()
			}
			return &struct{ Body BuildLimitsView }{v}, nil
		})
}

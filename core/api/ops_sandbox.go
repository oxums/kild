package api

// Sandboxes (D90, core/sandbox): isolated machines on c/gvisor created
// straight through the API with a token, like E2B. Commands (one-shot,
// streamed as NDJSON, or a live terminal on the shell's WebSocket protocol),
// files (the Files API with the sandbox id), pause/resume, snapshots and
// starting from one, timeouts. Live: sandbox.updated, sandbox.deleted,
// sandbox.snapshot.updated and sandbox.snapshot.deleted on env.<id>, and the
// image pull of a starting sandbox as ephemeral sandbox.pull events.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/coding"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/filebrowser"
	"github.com/lu2000luk/kild/core/sandbox"
	"github.com/lu2000luk/kild/core/terminal"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

func (s *Server) sbx() *sandbox.Manager { return s.sandboxes }

// sbTimerDoc documents a sandbox's timeout (D151) on the operations that change it.
const sbTimerDoc = "A sandbox's time is two buckets (timer): base, refilled to its base length by keep_alive, every command and the last terminal leaving; and extra, added with timeout/add and used up first. " +
	"Nothing runs down while a terminal or SSH session is attached, while it is held, while it runs forever, or while it is paused; when both reach 0, sandbox.timeout_action happens."

// sbPullDoc documents a starting sandbox's pull on the operations that return it.
const sbPullDoc = "A sandbox that is starting (state creating) carries `pull`, its image pull when the backend reports one: phase, bytes done and total, per-layer progress, a smoothed speed (sandbox.pull.speed_window) and the time left. " +
	"Live updates of it are `sandbox.pull` events (typed `kild.live.v1.ImagePull`, resourceId = the sandbox id, ephemeral, at most every sandbox.pull.publish_interval) on the `env.<id>` topic of GET /v1/live and /v1/live/stream."

// SandboxList is an environment's sandboxes.
type SandboxList struct {
	Items    []*sandbox.Sandbox `json:"items"`
	Defaults sandbox.Defaults   `json:"defaults" doc:"What a create that names nothing gets here (sandbox.image, sandbox.cpu.default, sandbox.memory.default, sandbox.network, sandbox.timeout)."`
}

// SandboxSnapshotList is an environment's sandbox snapshots.
type SandboxSnapshotList struct {
	Items []*sandbox.SandboxSnapshot `json:"items"`
}

// sandboxAccess loads a sandbox and checks act on its environment.
func (s *Server) sandboxAccess(ctx context.Context, p *auth.Principal, act authz.Action, id string) (*sandbox.Sandbox, *domain.Environment, *domain.Project, error) {
	sb, err := s.sbx().Get(ctx, id)
	if err != nil {
		return nil, nil, nil, err
	}
	e, pr, err := s.Authz.Env(ctx, p, act, sb.EnvironmentID)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := devboxGuard(sb, p); err != nil { // a dev box's sandbox is its owner's alone (ops_devboxes.go, D292)
		return nil, nil, nil, err
	}
	if _, dev := sb.Metadata[coding.MetaDevbox]; dev && act != authz.Read {
		if err := s.Auth.Lasting(p); err != nil { // their sign-ins are in it (lastingOps)
			return nil, nil, nil, err
		}
	}
	s.sbx().Touch(ctx, sb) // a request keeps a hold (sandbox.hold_idle)
	return sb, e, pr, nil
}

func sbEnv(e *domain.Environment, pr *domain.Project) sandbox.Env {
	return sandbox.Env{ID: e.ID, ProjectID: pr.ID, WorkspaceID: pr.WorkspaceID}
}

func (s *Server) registerSandboxes() {
	m := sandbox.New(sandbox.Options{Store: s.st, Config: s.cfg, Components: s.deploy.Components(), Logger: s.log.With("area", "sandbox"),
		Egress: func(ctx context.Context, projectID, envID string) (*networkv1.EgressPolicy, error) {
			if deploy.EgressPolicy == nil { // the project's egress policy (core/egress, D89), read at call time
				return nil, nil
			}
			return deploy.EgressPolicy(ctx, projectID, envID, nil)
		},
		Pull: s.publishSandboxPull, Nodes: s.nodes, Owners: s.sandboxOwners,
		Path: s.mesh.Reaches, Dead: s.mesh.Dead, Where: s.mesh.Where, Image: s.nodeImage, // over the network between nodes (D353)
		FreeMemory: func() (uint64, bool) {
			h, err := deploy.ReadHostMemory()
			return h.Room(0), err == nil
		},
		Memory: s.poolMemory, Digest: s.remoteDigest, Runs: s.sandboxRuns, PoolChanged: s.sandboxPoolChanged})
	s.sandboxes = m
	deploy.IdleSandbox = m.LongestIdle
	s.registerSandboxPorts(m) // exposed ports (ops_sandbox_ports.go)
	s.registerSandboxPool(m)  // warm starts (ops_sandbox_pool.go)
	tags := []string{"Sandboxes"}
	type sbOut struct{ Body *sandbox.Sandbox }
	type snapOut struct{ Body *sandbox.SandboxSnapshot }

	huma.Register(s.api, huma.Operation{OperationID: "list-sandboxes", Method: http.MethodGet, Path: "/v1/environments/{id}/sandboxes", Tags: tags,
		Summary: "List sandboxes", Description: "Newest first, with their live state (one query, one backend call). Live: sandbox.updated and sandbox.deleted on env.<id>. " +
			sbPullDoc},
		func(ctx context.Context, in *idPath) (*struct{ Body SandboxList }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			items, err := m.List(ctx, e.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body SandboxList }{SandboxList{Items: items, Defaults: m.Defaults(sbEnv(e, pr))}}, nil
		})

	type createIn struct {
		ID string `path:"id"`
		// A string: huma puts a bool's default back over an explicit false (it checks IsZero).
		Wait string `query:"wait" enum:"true,false" default:"true" doc:"true: answer once it runs (or failed to start). false: answer at once with state creating; follow sandbox.updated."`
		Body sandbox.SandboxCreate
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-sandbox", Method: http.MethodPost, Path: "/v1/environments/{id}/sandboxes", Tags: tags, DefaultStatus: http.StatusCreated,
		Summary: "Create a sandbox",
		Description: "Starts an isolated machine from an image (default sandbox.image) or a snapshot, on the sandbox backend (sandbox.backend; c/gvisor or c/microvm). Needs the editor role. " +
			"It lives until its timeout (sandbox.timeout), then sandbox.timeout_action pauses or deletes it; setTimeout moves it, and runForever switches it off."},
		func(ctx context.Context, in *createIn) (*sbOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, err := s.Authz.Env(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			for k := range in.Body.Metadata {
				if strings.HasPrefix(k, "kild.") {
					return nil, s.fail(problem(http.StatusUnprocessableEntity, "invalid", "Metadata key not valid", k+": keys that start with kild. are Kild's own. Use another name."))
				}
			}
			sb, err := m.Create(ctx, sbEnv(e, pr), p.UserID(), in.Body, in.Wait != "false")
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditAccess(ctx, "sandbox.create", sb.ID, sb.Name, pr.ID, map[string]any{"environmentId": e.ID, "image": sb.Image, "snapshot": sb.FromSnapshot, "kind": "sandbox"})
			return &sbOut{sb}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-sandbox", Method: http.MethodGet, Path: "/v1/sandboxes/{id}", Tags: tags, Summary: "Get a sandbox",
		Description: sbPullDoc + " `bootMs` is how long its first start took without the pull, `pullMs` how long the pull took. `startedFrom` and `startMs` are about its latest start or resume: cold, from a snapshot, from a machine that waited (pool), or its own memory (resume)."},
		func(ctx context.Context, in *idPath) (*sbOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			sb, _, _, err := s.sandboxAccess(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &sbOut{sb}, nil
		})

	type deleteIn struct {
		ID    string `path:"id" doc:"Object id."`
		Force bool   `query:"force" doc:"Remove it from Kild even when its backend cannot delete it (a delete that answered delete_failed). What the backend could not delete stays on the host; the failed delete's detail names the commands that remove it, and the audit entry keeps it."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-sandbox", Method: http.MethodDelete, Path: "/v1/sandboxes/{id}", Tags: tags, DefaultStatus: http.StatusNoContent,
		Summary: "Delete a sandbox", Description: "Stops it and deletes its files and saved state, for good. Its snapshots stay. Needs the editor role. " +
			"When its backend cannot delete it the answer has the code delete_failed and says what to fix; force=true then removes it from Kild anyway."},
		func(ctx context.Context, in *deleteIn) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			sb, _, pr, err := s.sandboxAccess(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			meta := map[string]any{"environmentId": sb.EnvironmentID, "kind": "sandbox"}
			if in.Force {
				left, err := m.Forget(ctx, in.ID)
				if err != nil {
					return nil, s.fail(err)
				}
				if left != "" {
					meta["forced"], meta["leftOnHost"] = true, left
				}
			} else if err := m.Delete(ctx, in.ID); err != nil {
				return nil, s.fail(err)
			}
			s.auditAccess(ctx, "sandbox.delete", sb.ID, sb.Name, pr.ID, meta)
			return nil, nil
		})

	type timeoutIn struct {
		ID   string `path:"id"`
		Body struct {
			TimeoutSeconds int `json:"timeoutSeconds,omitempty" minimum:"0" doc:"Its new base length (timer.baseMs), refilled now. 0: sandbox.timeout."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "pause-sandbox", Method: http.MethodPost, Path: "/v1/sandboxes/{id}/pause", Tags: tags,
		Summary: "Pause a sandbox", Description: "Saves its memory and files (a checkpoint) and stops it: nothing runs, resume brings it back exactly where it was. Needs a backend that checkpoints (c/gvisor, c/microvm)."},
		func(ctx context.Context, in *idPath) (*sbOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, _, err := s.sandboxAccess(ctx, p, authz.Edit, in.ID); err != nil {
				return nil, s.fail(err)
			}
			sb, err := m.Pause(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &sbOut{sb}, nil
		})
	type resumeSandboxIn struct {
		ID   string `path:"id"`
		Body struct {
			TimeoutSeconds int  `json:"timeoutSeconds,omitempty" minimum:"0" doc:"Its new base length (timer.baseMs), refilled now. 0: keep its base length."`
			FilesOnly      bool `json:"filesOnly,omitempty" doc:"Start it anew on its saved files, without its memory: for one whose memory cannot go on, such as after the machine got another kernel. Its processes start from the beginning. Only on c/microvm."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "resume-sandbox", Method: http.MethodPost, Path: "/v1/sandboxes/{id}/resume", Tags: tags,
		Summary: "Resume a sandbox", Description: "Restores a paused sandbox where it left off and refills its base time (timeoutSeconds sets a new base length first; extra time stays). On a running one it only refills it (E2B connect)."},
		func(ctx context.Context, in *resumeSandboxIn) (*sbOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, _, err := s.sandboxAccess(ctx, p, authz.Edit, in.ID); err != nil {
				return nil, s.fail(err)
			}
			resume := m.Resume
			if in.Body.FilesOnly {
				resume = m.ResumeFiles
			}
			sb, err := resume(ctx, in.ID, in.Body.TimeoutSeconds)
			if err != nil {
				return nil, s.fail(err)
			}
			return &sbOut{sb}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "set-sandbox-timeout", Method: http.MethodPost, Path: "/v1/sandboxes/{id}/timeout", Tags: tags,
		Summary: "Set a sandbox's timeout", Description: "timeoutSeconds becomes its base length (at most sandbox.timeout_max), shorter or longer, and the base refills to it (E2B setTimeout). Time added with timeout/add stays. " + sbTimerDoc},
		func(ctx context.Context, in *timeoutIn) (*sbOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, _, err := s.sandboxAccess(ctx, p, authz.Edit, in.ID); err != nil {
				return nil, s.fail(err)
			}
			sb, err := m.SetTimeout(ctx, in.ID, in.Body.TimeoutSeconds)
			if err != nil {
				return nil, s.fail(err)
			}
			return &sbOut{sb}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "keep-sandbox-alive", Method: http.MethodPost, Path: "/v1/sandboxes/{id}/keep_alive", Tags: tags,
		Summary: "Keep a sandbox alive", Description: "Refills its base time to its base length (timer.baseMs); its extra time stays. Commands and the last terminal leaving do the same. " + sbTimerDoc},
		func(ctx context.Context, in *idPath) (*sbOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, _, err := s.sandboxAccess(ctx, p, authz.Edit, in.ID); err != nil {
				return nil, s.fail(err)
			}
			sb, err := m.KeepAlive(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &sbOut{sb}, nil
		})
	type addIn struct {
		ID   string `path:"id"`
		Body struct {
			Seconds int `json:"seconds" minimum:"1" doc:"Time to add to its extra time, e.g. 600 for 10 minutes."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "add-sandbox-time", Method: http.MethodPost, Path: "/v1/sandboxes/{id}/timeout/add", Tags: tags,
		Summary: "Add time to a sandbox",
		Description: "Adds seconds to its extra time, which runs down before its base time and is never refilled. Extra time never passes sandbox.extra_max: " +
			"past it the addition is cut, and the answer says so (clipped, addedMs). " + sbTimerDoc},
		func(ctx context.Context, in *addIn) (*struct{ Body *sandbox.TimeAdded }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, _, err := s.sandboxAccess(ctx, p, authz.Edit, in.ID); err != nil {
				return nil, s.fail(err)
			}
			out, err := m.AddTime(ctx, in.ID, in.Body.Seconds)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *sandbox.TimeAdded }{out}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "hold-sandbox", Method: http.MethodPost, Path: "/v1/sandboxes/{id}/hold", Tags: tags,
		Summary: "Hold a sandbox's time",
		Description: "Stops its time running down (timer.state held) until DELETE /v1/sandboxes/{id}/hold, or until sandbox.hold_idle passes with no API request touching the sandbox " +
			"(timer.holdEndsAt); then it runs down again from where it was. Every request on the sandbox (get, commands, files, ports, terminal) counts as activity. " + sbTimerDoc},
		func(ctx context.Context, in *idPath) (*sbOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, _, err := s.sandboxAccess(ctx, p, authz.Edit, in.ID); err != nil {
				return nil, s.fail(err)
			}
			sb, err := m.Hold(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &sbOut{sb}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "release-sandbox", Method: http.MethodDelete, Path: "/v1/sandboxes/{id}/hold", Tags: tags,
		Summary: "Release a sandbox's hold", Description: "Its time runs down again from where it was. Releasing one that is not held changes nothing. " + sbTimerDoc},
		func(ctx context.Context, in *idPath) (*sbOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, _, err := s.sandboxAccess(ctx, p, authz.Edit, in.ID); err != nil {
				return nil, s.fail(err)
			}
			sb, err := m.Release(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &sbOut{sb}, nil
		})

	forever := func(on bool) func(context.Context, *idPath) (*sbOut, error) {
		return func(ctx context.Context, in *idPath) (*sbOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, _, err := s.sandboxAccess(ctx, p, authz.Edit, in.ID); err != nil {
				return nil, s.fail(err)
			}
			sb, err := m.RunForever(ctx, in.ID, on)
			if err != nil {
				return nil, s.fail(err)
			}
			return &sbOut{sb}, nil
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "run-sandbox-forever", Method: http.MethodPost, Path: "/v1/sandboxes/{id}/run_forever", Tags: tags,
		Summary: "Run a sandbox forever",
		Description: "No timeout pauses or deletes it any more (timer.state forever), and sandbox.paused_retention does not delete it while it is paused, until somebody deletes it or DELETE /v1/sandboxes/{id}/run_forever. " +
			"Pausing it by hand still works. A restart of the machine it runs on ends it, as it ends every sandbox. Needs sandbox.run_forever. " + sbTimerDoc}, forever(true))
	huma.Register(s.api, huma.Operation{OperationID: "stop-running-sandbox-forever", Method: http.MethodDelete, Path: "/v1/sandboxes/{id}/run_forever", Tags: tags,
		Summary: "Give a sandbox its timeout back", Description: "Its time runs down again, from a full base. On one that does not run forever this changes nothing. " + sbTimerDoc}, forever(false))

	type execIn struct {
		ID   string `path:"id"`
		Body sandbox.SandboxExec
	}
	huma.Register(s.api, huma.Operation{OperationID: "exec-sandbox", Method: http.MethodPost, Path: "/v1/sandboxes/{id}/exec", Tags: tags,
		Summary: "Run a command",
		Description: "Runs it to the end and answers its exit code, stdout and stderr (kept up to sandbox.exec.max_output_bytes). A non-zero exit code is a normal answer, not an error. " +
			"For output as it happens use POST /v1/sandboxes/{id}/exec/stream; for an interactive terminal, GET /v1/sandboxes/{id}/terminal."},
		func(ctx context.Context, in *execIn) (*struct{ Body *sandbox.SandboxExecResult }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, _, err := s.sandboxAccess(ctx, p, authz.Edit, in.ID); err != nil {
				return nil, s.fail(err)
			}
			res, err := m.Run(ctx, in.ID, in.Body)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *sandbox.SandboxExecResult }{res}, nil
		})

	s.mux.HandleFunc("POST /v1/sandboxes/{id}/exec/stream", s.serveSandboxExec)
	idParam := &huma.Param{Name: "id", In: "path", Required: true, Schema: &huma.Schema{Type: "string"}}
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "exec-sandbox-stream", Method: http.MethodPost, Path: "/v1/sandboxes/{id}/exec/stream", Tags: tags,
		Summary: "Run a command, streaming its output",
		Description: "Takes the same body as POST /v1/sandboxes/{id}/exec and answers application/x-ndjson as the command runs: `{\"stdout\":\"…\"}` and `{\"stderr\":\"…\"}` lines, " +
			"then `{\"exitCode\":0}` (with `\"timedOut\":true` past its timeout) last, or `{\"error\":{…problem…}}` if it could not run. Closing the request stops waiting.",
		Parameters:  []*huma.Param{idParam},
		RequestBody: &huma.RequestBody{Required: true, Content: map[string]*huma.MediaType{"application/json": {Schema: &huma.Schema{Ref: "#/components/schemas/SandboxExec"}}}},
		Responses:   map[string]*huma.Response{"200": {Description: "NDJSON output", Content: map[string]*huma.MediaType{"application/x-ndjson": {Schema: &huma.Schema{Type: "string"}}}}}})

	s.mux.HandleFunc("GET /v1/sandboxes/{id}/terminal", s.serveSandboxTerminal)
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "sandbox-terminal", Method: http.MethodGet, Path: "/v1/sandboxes/{id}/terminal", Tags: tags,
		Summary:     "Open a terminal in a sandbox (WebSocket)",
		Description: "The same protocol as GET /v1/resources/{id}/shell (binary frames are terminal bytes; JSON control messages resize, ping, close; resume with session and offset). Needs the editor role and terminal.enabled.",
		Parameters: []*huma.Param{idParam,
			{Name: "cols", In: "query", Schema: &huma.Schema{Type: "integer"}},
			{Name: "rows", In: "query", Schema: &huma.Schema{Type: "integer"}},
			{Name: "session", In: "query", Description: "Resume this session.", Schema: &huma.Schema{Type: "string"}},
			{Name: "offset", In: "query", Description: "With session: output bytes already received.", Schema: &huma.Schema{Type: "integer"}}},
		Responses: map[string]*huma.Response{"101": {Description: "Switching protocols"}}})

	type snapIn struct {
		ID   string `path:"id"`
		Body struct {
			Name string `json:"name,omitempty" maxLength:"63" doc:"Default: the sandbox's name and the time."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "snapshot-sandbox", Method: http.MethodPost, Path: "/v1/sandboxes/{id}/snapshots", Tags: tags, DefaultStatus: http.StatusCreated,
		Summary: "Snapshot a sandbox", Description: "Saves its memory and files while it keeps running. Create a sandbox with `snapshot` to start from it. At most sandbox.snapshots.max_per_environment per environment. Not for a dev box (409 devbox): everybody who may edit the environment can start from a snapshot, and a dev box has its owner's sign-ins in it."},
		func(ctx context.Context, in *snapIn) (*snapOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			sb, _, _, err := s.sandboxAccess(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, dev := sb.Metadata[coding.MetaDevbox]; dev {
				return nil, s.fail(problem(http.StatusConflict, "devbox", "A dev box has no snapshots",
					"Everybody who may edit this environment could start one with its owner's sign-ins and keys in it. To keep your files, push them. For new dev boxes that are ready at once, use prebuilds; for anything else, set up a sandbox and snapshot that."))
			}
			snap, err := m.TakeSnapshot(ctx, in.ID, in.Body.Name, p.UserID())
			if err != nil {
				return nil, s.fail(err)
			}
			return &snapOut{snap}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "list-sandbox-snapshots", Method: http.MethodGet, Path: "/v1/environments/{id}/sandbox-snapshots", Tags: tags,
		Summary: "List sandbox snapshots", Description: "Newest first. Live: sandbox.snapshot.updated and sandbox.snapshot.deleted on env.<id>."},
		func(ctx context.Context, in *idPath) (*struct{ Body SandboxSnapshotList }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			items, err := m.Snapshots(ctx, e.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body SandboxSnapshotList }{SandboxSnapshotList{Items: items}}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "delete-sandbox-snapshot", Method: http.MethodDelete, Path: "/v1/sandbox-snapshots/{id}", Tags: tags, DefaultStatus: http.StatusNoContent,
		Summary: "Delete a sandbox snapshot", Description: "Deletes its saved memory and files for good. Sandboxes started from it keep running."},
		func(ctx context.Context, in *idPath) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			snap, err := m.GetSnapshot(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			_, pr, err := s.Authz.Env(ctx, p, authz.Edit, snap.EnvironmentID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := m.DeleteSnapshot(ctx, in.ID); err != nil {
				return nil, s.fail(err)
			}
			s.auditAccess(ctx, "sandbox.snapshot.delete", snap.SandboxID, snap.Name, pr.ID, map[string]any{"environmentId": snap.EnvironmentID, "snapshot": snap.ID, "kind": "sandbox"})
			return nil, nil
		})
}

func (s *Server) startSandboxes() { s.sbx().Start() }
func (s *Server) stopSandboxes()  { s.sbx().Stop() }

// serveSandboxExec streams a command's output as NDJSON.
func (s *Server) serveSandboxExec(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p := principalFrom(ctx)
	if p == nil {
		s.writeAccessErr(w, auth.ErrUnauthenticated)
		return
	}
	id := r.PathValue("id")
	if _, _, _, err := s.sandboxAccess(ctx, p, authz.Edit, id); err != nil {
		s.writeAccessErr(w, err)
		return
	}
	var req sandbox.SandboxExec
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid", "Body not valid", "Send the command as JSON: {\"command\":\"ls -la\"} or {\"args\":[\"ls\",\"-la\"]}. "+err.Error())
		return
	}
	fl, _ := w.(http.Flusher)
	started := false
	enc := json.NewEncoder(w)
	begin := func() {
		if !started {
			started = true
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Accel-Buffering", "no")
			w.WriteHeader(http.StatusOK)
		}
	}
	code, timedOut, err := s.sbx().Exec(ctx, id, req, func(stream string, b []byte) error {
		begin()
		if err := enc.Encode(map[string]string{stream: string(b)}); err != nil {
			return err
		}
		if fl != nil {
			fl.Flush()
		}
		return nil
	})
	if err != nil {
		if !started {
			s.writeAccessErr(w, err)
			return
		}
		var pr *Problem
		if errors.As(s.fail(err), &pr) {
			_ = enc.Encode(map[string]any{"error": pr})
		}
		return
	}
	begin()
	out := map[string]any{"exitCode": code}
	if timedOut {
		out["timedOut"] = true
	}
	_ = enc.Encode(out)
}

// serveSandboxTerminal is the sandbox terminal WebSocket (the shell's protocol and session manager).
func (s *Server) serveSandboxTerminal(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	params := terminal.ParseSocket(r)
	ctx := r.Context()
	p := principalFrom(ctx)
	// Nothing runs down while the terminal is attached (D151); counted once access is checked.
	var release func()
	attach := func() {
		if release == nil {
			release = s.sbx().Attach(id)
		}
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	unauth := &terminal.Problem{Status: 401, Code: "unauthenticated", Title: "Not signed in", Detail: "Sign in again, then reopen the terminal."}
	resume := func(sid string) (*terminal.Session, error) {
		if p == nil {
			return nil, unauth
		}
		ses, err := s.access.terms.Get(sid, p.User.ID)
		if err != nil {
			return nil, err
		}
		if ses.ResourceID != id {
			return nil, &terminal.Problem{Status: 400, Code: "invalid", Title: "Wrong sandbox", Detail: "That session belongs to another sandbox."}
		}
		if _, _, _, err := s.sandboxAccess(ctx, p, authz.Edit, id); err != nil {
			return nil, s.shellErr(err)
		}
		attach()
		return ses, nil
	}
	open := func(ctx context.Context) (*terminal.Session, error) {
		if p == nil {
			return nil, unauth
		}
		_, e, pr, err := s.sandboxAccess(ctx, p, authz.Edit, id)
		if err != nil {
			return nil, s.shellErr(err)
		}
		wl, sb, err := s.sbx().Workload(ctx, id)
		if err != nil {
			return nil, s.shellErr(err)
		}
		attach()
		return s.access.terms.Start(ctx, terminal.StartParams{Owner: p.User.ID, OwnerName: p.User.Name, EnvID: e.ID, ProjectID: pr.ID, ResourceID: id,
			ResName: sb.Name, Workload: wl, Chain: accessChain(e, pr), Cols: params.Cols, Rows: params.Rows, Source: "web", AuditCtx: context.WithoutCancel(ctx),
			Shell: sandbox.SetShell.Get(s.cfg, accessChain(e, pr))})
	}
	if p != nil {
		params.Owner = p.User.ID
	}
	s.access.terms.Serve(w, r, originHosts(s.origins), params, resume, open)
}

// sandboxFS is the Files API's target for a sandbox id (fsFind): reading needs deploy, writing edit.
func (s *Server) sandboxFS(ctx context.Context, p *auth.Principal, id string, write bool) (*fsTarget, error) {
	act := authz.Deploy
	if write {
		act = authz.Edit
	}
	_, e, pr, err := s.sandboxAccess(ctx, p, act, id)
	if err != nil {
		return nil, err
	}
	wl, sb, err := s.sbx().Workload(ctx, id)
	if err != nil {
		return nil, err
	}
	if !wl.Caps.GetFiles() {
		return nil, problem(http.StatusConflict, "unsupported", "No file access on this backend", "The sandbox backend "+wl.BackendID+" does not offer file access. Run commands instead (cat, tee).")
	}
	canWrite := write
	if !write {
		canWrite, _ = s.Authz.Can(ctx, p, authz.Edit, authz.EnvResource(e, pr))
	}
	return &fsTarget{t: filebrowser.WorkloadTarget(wl, id, sb.Name), env: e, pr: pr, chain: accessChain(e, pr), write: canWrite}, nil
}

// isSandboxID tells a sandbox id from a resource id in the Files API's paths.
func isSandboxID(id string) bool { return strings.HasPrefix(id, "sandbox_") }

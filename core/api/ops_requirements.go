package api

// Component requirements (D114): the programs a component declares it needs on
// its host, checked where it runs (the server's host, or the kild agent's for
// the root components), shown in the add form and on a degraded instance with
// the complete install command; and the one way Kild runs such a command
// itself: a recipe the component declared, chosen by id, needing no root, as
// the server's own user, admin only, audited, bounded in time and output.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/agent"
	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
	"github.com/lu2000luk/kild/sdk/go/require"
)

var (
	setReqInstall = config.NewBool("component.requirements.install", true,
		config.Desc("Install requirements from the dashboard", "Let admins run a component's declared install command that needs no root, as the server's own user, "+
			"from the add form. Off: the form only shows the command with Copy."))
	setReqInstallTimeout = config.NewDuration("component.requirements.install_timeout", 10*time.Minute, config.UnitOf("ms"), config.Range(10_000, 3_600_000),
		config.Desc("Install timeout", "How long an install command run from the dashboard may take before it is stopped."))
	setReqInstallOutput = config.NewInt("component.requirements.install_output", 1<<20, config.UnitOf("bytes"), config.Range(4096, 64<<20), config.IsAdvanced(),
		config.Desc("Install output kept", "Output of an install command streamed to the dashboard; past this it is cut (the command keeps running)."))
)

// agentRequirements is the agent connection's requirement check (*agent.Client).
type agentRequirements interface {
	CheckRequirements(ctx context.Context, components []string, fresh bool) (*agentv1.CheckRequirementsResponse, error)
}

// onAgent reports whether componentID runs under the kild agent here (so it is checked there).
func (s *Server) onAgent(componentID string) bool {
	_, ok := s.agent.(agentComponents)
	return ok && slices.Contains(agent.HostSide, componentID)
}

// requirementReports checks what each component declares where it runs: the server's own host directly, the agent's
// in one call. Components that declare nothing get no report.
func (s *Server) requirementReports(ctx context.Context, decl map[string][]require.Requirement, fresh bool) map[string]*require.RequirementReport {
	out := map[string]*require.RequirementReport{}
	var onAgent []string
	local := s.host.HostFacts(fresh)
	for id, reqs := range decl {
		if len(reqs) == 0 {
			continue
		}
		if s.onAgent(id) {
			onAgent = append(onAgent, id)
			continue
		}
		rep := &require.RequirementReport{Component: id, Host: "server", HostFacts: &local}
		for i, f := range s.host.Detect(ctx, reqs, fresh) {
			rep.Requirements = append(rep.Requirements, require.Explain(reqs[i], local, f))
		}
		out[id] = s.finishReport(rep)
	}
	if len(onAgent) == 0 {
		return out
	}
	slices.Sort(onAgent)
	var res *agentv1.CheckRequirementsResponse
	err := errors.New("this server's agent connection can't check requirements; restart kild so it reconnects (sudo systemctl restart kild)")
	if ar, ok := s.agent.(agentRequirements); ok {
		cctx, cancel := context.WithTimeout(ctx, setAgentTimeout.Get(s.cfg, config.Instance))
		res, err = ar.CheckRequirements(cctx, onAgent, fresh)
		cancel()
	}
	why := ""
	switch {
	case connect.CodeOf(err) == connect.CodeUnimplemented:
		why = "The kild agent is older than the server and can't check what its components need. Restart it so it runs the server's version: sudo systemctl restart kild-agent"
	case err != nil:
		why = "The kild agent isn't answering (" + err.Error() + "), so this host wasn't checked. Check it: sudo systemctl status kild-agent; start it: sudo systemctl start kild-agent"
	}
	facts := local // the agent shares the server's host; its own facts replace these when it answers
	byComp := map[string]*agentv1.ComponentRequirements{}
	if res != nil {
		facts = agent.FactsFromProto(res.GetFacts())
		for _, c := range res.GetComponents() {
			byComp[c.GetComponent()] = c
		}
	}
	for _, id := range onAgent {
		rep := &require.RequirementReport{Component: id, Host: "agent"}
		if res != nil {
			rep.HostFacts = &facts
		}
		c := byComp[id]
		for _, r := range decl[id] {
			switch {
			case why != "":
				rep.Requirements = append(rep.Requirements, require.Unchecked(r, facts, why))
			case c.GetError() != "":
				rep.Requirements = append(rep.Requirements, require.Unchecked(r, facts, "The kild agent couldn't check "+id+": "+c.GetError()+". Restart it: sudo systemctl restart kild-agent"))
			default:
				i := slices.IndexFunc(c.GetFound(), func(f *agentv1.RequirementFound) bool { return f.GetName() == r.Name }) // nil c: -1
				if i < 0 {
					rep.Requirements = append(rep.Requirements, require.Unchecked(r, facts, "The kild agent didn't report "+r.Name+"; it may run another version than the server. Restart it: sudo systemctl restart kild-agent"))
					continue
				}
				f := c.GetFound()[i]
				rep.Requirements = append(rep.Requirements, require.Explain(r, facts, require.Found{Met: f.GetMet(), Path: f.GetPath(), Version: f.GetVersion(), Problem: f.GetProblem()}))
			}
		}
		out[id] = s.finishReport(rep)
	}
	return out
}

// finishReport counts the missing required ones and marks which recipes Kild may run.
func (s *Server) finishReport(rep *require.RequirementReport) *require.RequirementReport {
	for i := range rep.Requirements {
		st := &rep.Requirements[i]
		if !st.Met && !st.Optional {
			rep.Missing++
		}
		for j := range st.Recipes {
			c := &st.Recipes[j]
			c.NotRunnable = s.installRefusal(rep, st, c)
			c.Runnable = c.NotRunnable == ""
		}
	}
	return rep
}

// installRefusal is why Kild won't run recipe c for st, with what to do instead; "" when it may.
// The install endpoint refuses with the same sentence, so the button and the API agree.
func (s *Server) installRefusal(rep *require.RequirementReport, st *require.RequirementStatus, c *require.RecipeChoice) string {
	facts := require.HostFacts{}
	if rep.HostFacts != nil {
		facts = *rep.HostFacts
	}
	host := strings.TrimSpace(facts.OSName + " " + facts.GOOS + "/" + facts.Arch)
	switch {
	case !setReqInstall.Get(s.cfg, config.Instance):
		return "Running install commands from the dashboard is off (setting component.requirements.install). Copy the command and run it on the server."
	case rep.Host == "agent":
		return rep.Component + " runs under the kild agent as root, so " + st.Name + " must be installed system-wide: copy the command and run it on the server as root."
	case c.NeedsRoot:
		return "This command needs root (it uses sudo), and Kild never runs anything as root: copy it and run it on the server."
	case !c.Applies:
		return "This recipe is for " + c.Label + ", and this server runs " + host + ". Pick the recipe for this system."
	case c.ManagerMissing:
		return c.Manager + " is not installed on this server, so this recipe can't run. Pick another recipe, or install " + c.Manager + " first."
	case facts.Root:
		return "Kild runs as root here, and this recipe installs for one ordinary user (into its home). Run it yourself as the user that should own it, or run Kild as its own user (scripts/install.sh sets that up)."
	case st.Met:
		return st.Name + " is already installed (" + st.Path + "). Check again if you removed it."
	}
	if _, err := exec.LookPath("sh"); err != nil {
		return "This server has no sh to run the command with (Kild runs on " + host + "). Run it in a terminal yourself."
	}
	return ""
}

// componentRequirements is one component's report, or nil when it declares nothing.
func (s *Server) componentRequirements(ctx context.Context, componentID string, fresh bool) (*require.RequirementReport, error) {
	info, err := s.host.Describe(ctx, componentID)
	if err != nil {
		return nil, err
	}
	return s.requirementReports(ctx, map[string][]require.Requirement{componentID: info.Requirements}, fresh)[componentID], nil
}

// withRequirements fills every catalog entry's requirements, in one pass (one agent call).
func (s *Server) withRequirements(ctx context.Context, entries []component.CatalogEntry) []component.CatalogEntry {
	decl := map[string][]require.Requirement{}
	for _, e := range entries {
		if e.Info != nil {
			decl[e.Definition.ID] = e.Info.Requirements
		}
	}
	reps := s.requirementReports(ctx, decl, false)
	here := doctorProbe().Host("")
	for i := range entries {
		entries[i].Requirements = reps[entries[i].Definition.ID]
		entries[i].Unavailable = here.Missing(entries[i].Definition.ID)
	}
	return entries
}

// RequirementInstall picks one recipe a component declared.
type RequirementInstall struct {
	Component   string `json:"component" doc:"Component id, e.g. b/nixpacks."`
	Requirement string `json:"requirement" doc:"The requirement's name, as the report lists it."`
	Recipe      string `json:"recipe" doc:"The id of one of its recipes that is runnable here (recipes[].runnable)."`
}

func (s *Server) registerRequirements() {
	tags := []string{"Components"}
	type reqIn struct {
		Component string `query:"component" required:"true" doc:"Component id, e.g. c/gvisor."`
		Fresh     bool   `query:"fresh" doc:"Look again instead of using the short cache (component.requirements.cache_ttl)."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "component-requirements", Method: http.MethodGet, Path: "/v1/components/catalog/requirements", Tags: tags,
		Summary: "What a component needs from its host (admins)",
		Description: "The programs the component declares (D114), checked on the host it runs on: the server's, or the kild agent's for the components that need root (host: agent). " +
			"Each says whether it is met, the complete install command chosen for that host (recipe), every other recipe, and whether Kild may run it (recipes[].runnable, else notRunnable says why). " +
			"The catalog carries the same report per component; this one with fresh=true is the add form's Check again. 204 when the component declares nothing."},
		func(ctx context.Context, in *reqIn) (*struct {
			Status int
			Body   *require.RequirementReport
		}, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			rep, err := s.componentRequirements(ctx, in.Component, in.Fresh)
			if err != nil {
				return nil, s.fail(err)
			}
			if rep == nil {
				return &struct {
					Status int
					Body   *require.RequirementReport
				}{Status: http.StatusNoContent}, nil
			}
			return &struct {
				Status int
				Body   *require.RequirementReport
			}{Status: http.StatusOK, Body: rep}, nil
		})

	s.mux.HandleFunc("POST /v1/components/catalog/requirements/install", s.serveRequirementInstall)
	body := s.api.OpenAPI().Components.Schemas.Schema(reflect.TypeOf(RequirementInstall{}), true, "RequirementInstall")
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "install-component-requirement", Method: http.MethodPost, Path: "/v1/components/catalog/requirements/install", Tags: tags,
		Summary: "Run a declared install command (admins), streaming its output",
		Description: "Runs one recipe the component declared, chosen by id (never text from the request), when it is runnable: it needs no root, the component runs on the server's host (not under the kild agent), " +
			"the recipe fits this host and its package manager exists, Kild itself is not running as root, and the requirement is not met yet. Anything else answers 409 with why and what to do instead. " +
			"It runs with sh -c as the server's own user, one at a time, for at most component.requirements.install_timeout, and is recorded in the audit log (component.requirement.install). " +
			"Answers application/x-ndjson: `{\"stdout\":\"…\"}` and `{\"stderr\":\"…\"}` lines, then `{\"exitCode\":0,\"timedOut\":false,\"truncated\":false,\"status\":{…the requirement checked again…}}` last, " +
			"or `{\"error\":{…problem…}}`. Closing the request stops the command.",
		RequestBody: &huma.RequestBody{Required: true, Content: map[string]*huma.MediaType{"application/json": {Schema: body}}},
		Responses: map[string]*huma.Response{"200": {Description: "NDJSON output", Content: map[string]*huma.MediaType{"application/x-ndjson": {Schema: &huma.Schema{Type: "string"}}}},
			"409": {Description: "Not runnable here: the problem says why and what to do instead."}}})
}

var reqInstallMu sync.Mutex // one install at a time: package managers lock anyway, and output would interleave

func (s *Server) serveRequirementInstall(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if principalFrom(ctx) == nil {
		s.writeAccessErr(w, auth.ErrUnauthenticated)
		return
	}
	if err := s.admin(ctx); err != nil {
		s.writeAccessErr(w, err)
		return
	}
	var in RequirementInstall
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid", "Body not valid", `Send {"component":"b/nixpacks","requirement":"nixpacks","recipe":"script-user"}: the ids GET /v1/components/catalog/requirements lists. `+err.Error())
		return
	}
	info, err := s.host.Describe(ctx, in.Component)
	if err != nil {
		s.writeAccessErr(w, err)
		return
	}
	i := slices.IndexFunc(info.Requirements, func(q require.Requirement) bool { return q.Name == in.Requirement })
	if i < 0 {
		writeProblem(w, http.StatusNotFound, "not_found", "Not a requirement of this component",
			fmt.Sprintf("%s declares no requirement called %q. GET /v1/components/catalog/requirements?component=%s lists them.", in.Component, in.Requirement, in.Component))
		return
	}
	req := info.Requirements[i]
	rep := s.requirementReports(ctx, map[string][]require.Requirement{in.Component: {req}}, true)[in.Component]
	st := &rep.Requirements[0]
	j := slices.IndexFunc(st.Recipes, func(c require.RecipeChoice) bool { return c.ID == in.Recipe })
	if j < 0 {
		writeProblem(w, http.StatusNotFound, "not_found", "Not a recipe of this requirement",
			fmt.Sprintf("%s has no recipe %q; Kild only runs recipes the component declared. Its recipes: %s.", req.Name, in.Recipe, recipeIDs(st.Recipes)))
		return
	}
	choice := st.Recipes[j]
	if !choice.Runnable {
		writeProblem(w, http.StatusConflict, "install_refused", "Kild won't run this one", choice.NotRunnable)
		return
	}
	if !reqInstallMu.TryLock() {
		writeProblem(w, http.StatusConflict, "install_running", "Another install is running", "Kild runs one install command at a time. Wait for it to finish (its output is in the dashboard of whoever started it), then try again.")
		return
	}
	defer reqInstallMu.Unlock()
	// Recorded before it runs, so even a crash mid-install leaves the trace.
	s.auditQuiet(ctx, audit.Entry{Action: "component.requirement.install", TargetKind: "component", TargetID: in.Component, TargetName: req.Name,
		Meta: map[string]any{"recipe": choice.ID, "command": choice.Command}})

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	fl, _ := w.(http.Flusher)
	var mu sync.Mutex
	enc := json.NewEncoder(w)
	send := func(v any) {
		mu.Lock()
		defer mu.Unlock()
		if enc.Encode(v) == nil && fl != nil {
			fl.Flush()
		}
	}
	limit, sent, truncated := setReqInstallOutput.Get(s.cfg, config.Instance), 0, false
	out := func(stream string, b []byte) {
		mu.Lock()
		room := limit - sent
		cut := len(b) > room
		if cut {
			b = b[:max(room, 0)]
		}
		sent += len(b)
		first := cut && !truncated
		truncated = truncated || cut
		mu.Unlock()
		if len(b) > 0 {
			send(map[string]string{stream: string(b)})
		}
		if first {
			send(map[string]string{"stderr": fmt.Sprintf("\n… output cut at %d bytes (setting component.requirements.install_output); the command keeps running\n", limit)})
		}
	}
	code, timedOut := runInstall(ctx, choice.Command, setReqInstallTimeout.Get(s.cfg, config.Instance), out)
	s.log.Info("requirement install finished", "component", in.Component, "requirement", req.Name, "recipe", choice.ID, "exit", code, "timedOut", timedOut)
	after := s.requirementReports(context.WithoutCancel(ctx), map[string][]require.Requirement{in.Component: {req}}, true)[in.Component]
	send(map[string]any{"exitCode": code, "timedOut": timedOut, "truncated": truncated, "status": after.Requirements[0]})
}

// streamTo hands a command's output to out as it comes.
type streamTo struct {
	name string
	out  func(stream string, b []byte)
}

func (w streamTo) Write(b []byte) (int, error) {
	w.out(w.name, b)
	return len(b), nil
}

func recipeIDs(cs []require.RecipeChoice) string {
	ids := make([]string, len(cs))
	for i, c := range cs {
		ids[i] = c.ID
	}
	return strings.Join(ids, ", ")
}

// runInstall runs command with sh -c in its own process group, no stdin, streaming its output; the
// group is killed at timeout or when ctx ends. code is -1 when it could not start or was killed.
func runInstall(ctx context.Context, command string, timeout time.Duration, out func(stream string, b []byte)) (code int, timedOut bool) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	// Package managers and installers must never wait for an answer nobody can give.
	cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive", "NONINTERACTIVE=1", "HOMEBREW_NO_ENV_HINTS=1", "CI=1")
	isolateGroup(cmd)
	cmd.WaitDelay = 5 * time.Second // a child that keeps the pipes open can't hold the request
	cmd.Stdout, cmd.Stderr = streamTo{"stdout", out}, streamTo{"stderr", out}
	if err := cmd.Start(); err != nil {
		out("stderr", []byte("could not start sh: "+err.Error()+"\n"))
		return -1, false
	}
	err := cmd.Wait()
	timedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
	if err == nil {
		return 0, timedOut
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() >= 0 {
		return ee.ExitCode(), timedOut
	}
	return -1, timedOut
}

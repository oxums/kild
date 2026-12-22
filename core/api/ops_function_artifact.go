package api

// WebAssembly components of functions (D335, core/functions/artifact.go):
//
//	POST /v1/functions/{id}/artifacts   keep a .wasm file, to name it in a spec (save-function, stage-function)
//	PUT  /v1/functions/{id}/artifact    keep it, save the function with it and deploy: one call for CI
//	GET  /v1/functions/{id}/artifact    download what the function has, or what one deployment ran
//
// Bodies stream to the registry's disk; functions.artifact.max_bytes and the
// runner's maxArtifactBytes bound them.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"reflect"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/functions"
	"github.com/lu2000luk/kild/core/store"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

// functionCall reports a request to a function's HTTP trigger: functions.http.max_body
// or functions.stream.max_body bounds it. One with an Idempotency-Key keeps
// api.request.max_body.
func functionCall(r *http.Request) bool {
	if strings.HasPrefix(r.URL.Path, "/fn/") {
		return true
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/v1/functions/")
	return ok && strings.Contains(rest, "/invoke/") && r.Header.Get("Idempotency-Key") == ""
}

// artifactUpload reports the two uploads; they have a limit of their own.
func artifactUpload(r *http.Request) bool {
	return strings.HasPrefix(r.URL.Path, "/v1/functions/") &&
		(r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/artifacts") || r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/artifact"))
}

func (s *Server) registerFunctionArtifacts(tags []string) {
	id := &huma.Param{Name: "id", In: "path", Required: true, Description: "The function's resource id.", Schema: &huma.Schema{Type: "string"}}
	name := &huma.Param{Name: "name", In: "query", Description: "The file's name, shown with the component.", Schema: &huma.Schema{Type: "string"}}
	wasm := map[string]*huma.MediaType{"application/wasm": {Schema: &huma.Schema{Type: "string", Format: "binary"}}}
	schemas := s.api.OpenAPI().Components.Schemas
	answer := func(status, text string, v any) map[string]*huma.Response {
		return map[string]*huma.Response{status: {Description: text, Content: map[string]*huma.MediaType{"application/json": {Schema: schemas.Schema(reflect.TypeOf(v), true, "")}}}}
	}

	s.mux.HandleFunc("POST /v1/functions/{id}/artifacts", s.uploadArtifact)
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "upload-function-artifact", Method: http.MethodPost, Path: "/v1/functions/{id}/artifacts", Tags: tags,
		Summary: "Upload a WebAssembly component without using it yet",
		Description: "Keeps the .wasm component in Kild's registry and returns what names it. Nothing changes until spec.artifact of the function names it: save it with save-function, or stage it with stage-function. " +
			"To upload and deploy in one call, use put-function-artifact. Only for functions whose runner takes components (f/wasm), or that move to one: runner names it.",
		Parameters: []*huma.Param{id, name, {Name: "runner", In: "query", Description: "The runner instance the save will move the function to. Empty: its runner now.", Schema: &huma.Schema{Type: "string"}}}, RequestBody: &huma.RequestBody{Required: true, Content: wasm},
		Responses: answer("201", "What to put in spec.artifact", functions.Artifact{})})

	s.mux.HandleFunc("PUT /v1/functions/{id}/artifact", s.putArtifact)
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "put-function-artifact", Method: http.MethodPut, Path: "/v1/functions/{id}/artifact", Tags: tags,
		Summary: "Upload a WebAssembly component and deploy it",
		Description: "The body is the .wasm component (WASI 0.2, exporting wasi:http/incoming-handler). It becomes the function's code in a new revision and is deployed: " +
			"curl -H \"Authorization: Bearer $KILD_TOKEN\" -T app.wasm https://kild.example.com/v1/functions/{id}/artifact. " +
			"Refused when it is not a component, is over functions.artifact.max_bytes, or the function's source is not manual. Earlier deployments keep theirs, so a rollback needs no build.",
		Parameters: []*huma.Param{id, name,
			{Name: "deploy", In: "query", Description: "false: save it without deploying.", Schema: &huma.Schema{Type: "boolean", Default: true}},
			{Name: "message", In: "query", Description: "The revision's message.", Schema: &huma.Schema{Type: "string"}}},
		RequestBody: &huma.RequestBody{Required: true, Content: wasm},
		Responses:   answer("200", "The saved function", FunctionSaved{})})

	s.mux.HandleFunc("GET /v1/functions/{id}/artifact", s.getArtifact)
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "get-function-artifact", Method: http.MethodGet, Path: "/v1/functions/{id}/artifact", Tags: tags,
		Summary:     "Download a function's WebAssembly component",
		Description: "The component the function's spec names, or the one a deployment ran. Functions that fetch theirs (git, build, oci) have one per deployment: without deployment, the serving one's.",
		Parameters:  []*huma.Param{id, {Name: "deployment", In: "query", Description: "A deployment of the function.", Schema: &huma.Schema{Type: "string"}}},
		Responses:   map[string]*huma.Response{"200": {Description: "The component", Content: wasm}}})
}

// artifactFn resolves the function of an artifact request, writing the problem itself.
func (s *Server) artifactFn(w http.ResponseWriter, r *http.Request, act authz.Action) (*auth.Principal, *domain.Environment, *domain.Revision, *domain.Resource, bool) {
	p := principalFrom(r.Context())
	if p == nil {
		writeProblem(w, http.StatusUnauthorized, "unauthenticated", "Not signed in", "Sign in, or send a token as Authorization: Bearer kild_pat_….")
		return nil, nil, nil, nil, false
	}
	e, head, res, err := s.fnResource(r.Context(), p, act, r.PathValue("id"))
	if err != nil {
		writeHumaError(w, s.fail(err))
		return nil, nil, nil, nil, false
	}
	return p, e, head, res, true
}

// componentRunner is runner (empty: the function's own) and what it can do, when it takes components.
func (s *Server) componentRunner(ctx context.Context, e *domain.Environment, head *domain.Revision, r *domain.Resource, runner string) (string, *functionv1.Capabilities, error) {
	if runner == "" {
		var err error
		if runner, err = s.fn.Runner(ctx, s.envChain(ctx, e), head.Document, r); err != nil {
			return "", nil, err
		}
	}
	caps, err := s.fn.Capabilities(ctx, runner)
	if err != nil {
		return "", nil, problem(http.StatusConflict, "runner_unreachable", "Runner not reachable", err.Error())
	}
	if !caps.Artifacts {
		return "", nil, problem(http.StatusConflict, "runner_takes_files", "This runner takes source files",
			fmt.Sprintf("%s cannot run on %s as a compiled component: that runner takes source files. Pick f/wasm for it in its Code tab (or name it with runner=), or save its files with PUT /v1/functions/{id}.", r.Name, runner))
	}
	return runner, caps, nil
}

func (s *Server) uploadArtifact(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	_, e, head, res, ok := s.artifactFn(w, r, authz.Stage)
	if !ok {
		return
	}
	_, caps, err := s.componentRunner(ctx, e, head, res, r.URL.Query().Get("runner"))
	if err != nil {
		writeHumaError(w, s.fail(err))
		return
	}
	a, err := s.fn.Upload(ctx, caps, r.PathValue("id"), r.Body, r.URL.Query().Get("name"))
	if err != nil {
		writeHumaError(w, s.uploadFail(err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(a) // the client may have left
}

func (s *Server) putArtifact(w http.ResponseWriter, r *http.Request) {
	ctx, id, q := r.Context(), r.PathValue("id"), r.URL.Query()
	p, e, _, _, ok := s.artifactFn(w, r, authz.Deploy)
	if !ok {
		return
	}
	deployIt := true
	if v := q.Get("deploy"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			writeProblem(w, http.StatusBadRequest, "bad_deploy", "Not true or false", fmt.Sprintf("deploy=%s: write deploy=false to save the component without deploying it, or leave it out.", v))
			return
		}
		deployIt = b
	}
	msg := q.Get("message")
	if len(msg) > 200 {
		writeProblem(w, http.StatusBadRequest, "long_message", "Message too long", "A revision's message has at most 200 characters.")
		return
	}
	out, err := func() (*struct{ Body FunctionSaved }, error) {
		_, _, _, caps, err := s.uploadTarget(ctx, p, id)
		if err != nil {
			return nil, err
		}
		a, err := s.fn.Upload(ctx, caps, id, r.Body, q.Get("name"))
		if err != nil {
			return nil, s.uploadFail(err)
		}
		// Read again: an upload can take minutes, and what others saved meanwhile stays.
		head, res, runner, _, err := s.uploadTarget(ctx, p, id)
		if err != nil {
			return nil, err
		}
		sp := *functions.Of(res)
		sp.Artifact = a
		nr, chk, err := s.prepareFunction(ctx, e, head, id, res, sp, runner)
		if err != nil {
			return nil, err
		}
		if len(chk.Errors) > 0 {
			return nil, checkProblem(chk)
		}
		if msg == "" {
			msg = "Upload " + firstNonEmpty(sp.Artifact.Name, "a component") + " to " + res.Name
		}
		rev, d, err := s.commitFunction(ctx, p, e, id, nr, msg, deployIt, nil)
		if err != nil {
			return nil, err
		}
		return s.saved(ctx, e, rev, id, nr, d, chk.Warnings)
	}()
	if err != nil {
		writeHumaError(w, s.fail(err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out.Body) // the client may have left
}

// uploadTarget is the function id as it is now, when p may give it an uploaded component.
func (s *Server) uploadTarget(ctx context.Context, p *auth.Principal, id string) (*domain.Revision, *domain.Resource, string, *functionv1.Capabilities, error) {
	e, head, res, err := s.fnResource(ctx, p, authz.Deploy, id)
	if err == nil {
		_, _, err = s.Authz.Env(ctx, p, authz.Edit, e.ID)
	}
	if err == nil {
		err = s.approvalGate(ctx, p, e)
	}
	if err != nil {
		return nil, nil, "", nil, err
	}
	runner, caps, err := s.componentRunner(ctx, e, head, res, "")
	if err != nil {
		return nil, nil, "", nil, err
	}
	if sp := functions.Of(res); sp.Fetched() {
		return nil, nil, "", nil, problem(http.StatusConflict, "source_not_manual", "The component comes from elsewhere",
			fmt.Sprintf("%s takes its component from its source (%s) at every deploy, so an uploaded one would be replaced by the next. Set the source to Manual first (Settings → Source), then upload again.", res.Name, sp.Source.Kind))
	}
	if len(functions.Of(res).Files) > 0 {
		return nil, nil, "", nil, problem(http.StatusConflict, "function_has_source", "Its component is compiled from its code",
			fmt.Sprintf("Kild compiles %s from its own files at every deploy, so an uploaded component would never run. Change the code and deploy, or make a new function on f/wasm for the component you build yourself.", res.Name))
	}
	return head, res, runner, caps, nil
}

// uploadFail explains an upload that did not arrive whole.
func (s *Server) uploadFail(err error) error {
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.Canceled) {
		return problem(http.StatusBadRequest, "upload_cut_off", "The upload was cut off", "The connection ended before the whole component arrived, so nothing was kept. Send it again.")
	}
	return s.fail(err)
}

func (s *Server) getArtifact(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), r.PathValue("id")
	_, e, _, res, ok := s.artifactFn(w, r, authz.Read)
	if !ok {
		return
	}
	a, err := s.artifactFor(ctx, e, id, res, r.URL.Query().Get("deployment"))
	if err != nil {
		writeHumaError(w, s.fail(err))
		return
	}
	a, f, err := s.fn.OpenArtifact(ctx, e.ProjectID, id, a)
	if err != nil {
		writeHumaError(w, s.fail(err))
		return
	}
	defer func() { _ = f.Close() }() // read-only
	name := firstNonEmpty(a.Name, res.Name+".wasm")
	h := w.Header()
	h.Set("Content-Type", "application/wasm")
	h.Set("Content-Length", strconv.FormatInt(a.Size, 10))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Docker-Content-Digest", a.Digest)
	h.Set("Content-Disposition", firstNonEmpty(mime.FormatMediaType("attachment", map[string]string{"filename": name}), "attachment"))
	_, _ = io.Copy(w, f) // the client left
}

// artifactFor is the component of deployment depID, else the spec's own, else the serving deployment's.
func (s *Server) artifactFor(ctx context.Context, e *domain.Environment, id string, r *domain.Resource, depID string) (*functions.Artifact, error) {
	if depID == "" {
		if a := functions.Of(r).Artifact; a != nil {
			return a, nil
		}
		// Fetched and compiled functions have one per deployment.
		_, snap, err := s.fn.Serving(ctx, e.ID, id)
		if err == nil && functions.Of(snap.Resource).Artifact != nil {
			return functions.Of(snap.Resource).Artifact, nil
		}
		return nil, problem(http.StatusNotFound, "no_artifact", "No component yet", r.Name+" has no WebAssembly component: upload one (PUT /v1/functions/"+id+"/artifact), or deploy it so that its source is fetched.")
	}
	d, err := s.st.GetDeployment(ctx, depID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if err != nil || d.ResourceID != id || d.EnvironmentID != e.ID {
		return nil, problem(http.StatusNotFound, "no_deployment", "No such deployment", depID+" is not a deployment of "+r.Name+". Its deployments are listed in GET /v1/environments/"+e.ID+"/deployments?resource="+id+".")
	}
	if a := functions.Of(deploy.ReadSnapshot(d).Resource).Artifact; a != nil {
		return a, nil
	}
	return nil, problem(http.StatusNotFound, "no_artifact", "No component", "That deployment ran no WebAssembly component.")
}

// starterArtifact is the component a new function starts with.
func (s *Server) starterArtifact(ctx context.Context, caps *functionv1.Capabilities, id string) (*functions.Artifact, error) {
	return s.fn.Upload(ctx, caps, id, bytes.NewReader(functions.StarterWasm), "starter.wasm")
}

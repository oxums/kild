package api

// Compiling functions to WebAssembly (D363, core/functions/compile.go):
//
//	GET    /v1/function-toolchains                      what compiles each language, and whether it is here
//	GET    /v1/function-toolchains/{language}/starter   the files a new function in it starts with
//	POST   /v1/function-toolchains/{language}/get       get one (once per server)
//	POST   /v1/function-toolchains/{language}/cancel    stop getting it (admins: others may wait for it)
//	DELETE /v1/function-toolchains/{language}           free its space (admins)
//	POST   /v1/functions/{id}/compile                   compile, answering as it goes
//	GET    /v1/functions/{id}/component                 what its component imports and exports

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/functions"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

// FunctionCompile is what to compile; all of it is optional.
type FunctionCompile struct {
	Language string           `json:"language,omitempty" enum:"rust,go,javascript,python," doc:"Empty: the working copy's (spec.preset)."`
	Entry    string           `json:"entry,omitempty" doc:"The file that exports the handlers. Empty: the working copy's."`
	Files    []functions.File `json:"files,omitempty" nullable:"false" doc:"Every file of the function as it is in your editor. Left out: your working copy, or the saved code."`
}

// FunctionComponent is a function's component and what it needs.
type FunctionComponent struct {
	Artifact  *functions.Artifact `json:"artifact"`
	Component *functions.WitView  `json:"component"`
}

// FunctionStarter is the code a new function starts with.
type FunctionStarter struct {
	Preset string           `json:"preset"`
	Entry  string           `json:"entry"`
	Files  []functions.File `json:"files" nullable:"false"`
}

func (s *Server) registerFunctionCompile(tags []string) {
	type toolchainOut struct{ Body functions.Toolchain }
	type toolchainIn struct {
		Language string `path:"language" doc:"rust, go, javascript or python."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-function-toolchains", Method: http.MethodGet, Path: "/v1/function-toolchains", Tags: tags,
		Summary: "What compiles functions to WebAssembly",
		Description: "One entry per language of f/wasm: whether its toolchain is on this server, how large it is, and how far getting it is. A toolchain is got once per server and shared by every project. " +
			"Live: " + functions.EventToolchain + " events on the instance topic, subject the language, with the entry as data."},
		func(ctx context.Context, _ *struct{}) (*struct {
			Body []functions.Toolchain `nullable:"false"`
		}, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			return &struct {
				Body []functions.Toolchain `nullable:"false"`
			}{s.fn.Toolchains(ctx)}, nil
		})
	type toolchainStarterIn struct {
		Language string `path:"language" doc:"rust, go, javascript or python."`
		Name     string `query:"name" maxLength:"100" doc:"The function's name, for the starter's README."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-function-toolchain-starter", Method: http.MethodGet, Path: "/v1/function-toolchains/{language}/starter", Tags: tags,
		Summary: "What a function in a language starts with", Description: "The files of a new function in it, which answer HTTP, a schedule and a queue message. To start over, or to write in the Code tab what was an uploaded component."},
		func(ctx context.Context, in *toolchainStarterIn) (*struct{ Body FunctionStarter }, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			sp, err := functions.CompiledStarter(in.Name, in.Language)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body FunctionStarter }{FunctionStarter{sp.Preset, sp.Entry, sp.Files}}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "get-function-toolchain", Method: http.MethodPost, Path: "/v1/function-toolchains/{language}/get", Tags: tags,
		Summary:     "Get a language's toolchain",
		Description: "Starts building its image on this server, unless it is there or on its way, and answers at once. A compile that needs it starts this by itself. Follow it with list-function-toolchains or the live events. A failed one is tried again."},
		func(ctx context.Context, in *toolchainIn) (*toolchainOut, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			t, err := s.fn.GetToolchain(ctx, in.Language)
			return &toolchainOut{t}, s.fail(err)
		})
	huma.Register(s.api, huma.Operation{OperationID: "cancel-function-toolchain", Method: http.MethodPost, Path: "/v1/function-toolchains/{language}/cancel", Tags: tags,
		Summary: "Stop getting a toolchain", Description: "Compiles that wait for it end too. For admins, because others may wait for it."},
		func(ctx context.Context, in *toolchainIn) (*toolchainOut, error) {
			if err := s.toolchainAdmin(ctx); err != nil {
				return nil, s.fail(err)
			}
			t, err := s.fn.CancelToolchain(ctx, in.Language)
			return &toolchainOut{t}, s.fail(err)
		})
	huma.Register(s.api, huma.Operation{OperationID: "remove-function-toolchain", Method: http.MethodDelete, Path: "/v1/function-toolchains/{language}", Tags: tags, DefaultStatus: http.StatusOK,
		Summary: "Remove a language's toolchain", Description: "Frees its space at the registry's next collection. Functions that are deployed keep running; the next compile of the language gets it again, which needs internet. For admins."},
		func(ctx context.Context, in *toolchainIn) (*toolchainOut, error) {
			if err := s.toolchainAdmin(ctx); err != nil {
				return nil, s.fail(err)
			}
			t, err := s.fn.RemoveToolchain(ctx, in.Language)
			return &toolchainOut{t}, s.fail(err)
		})

	schemas := s.api.OpenAPI().Components.Schemas
	schema := func(v any) *huma.Schema { return schemas.Schema(reflect.TypeOf(v), true, "") }
	id := &huma.Param{Name: "id", In: "path", Required: true, Description: "The function's resource id.", Schema: &huma.Schema{Type: "string"}}
	s.mux.HandleFunc("POST /v1/functions/{id}/compile", s.compileFunction)
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "compile-function", Method: http.MethodPost, Path: "/v1/functions/{id}/compile", Tags: tags,
		Summary: "Compile a function to WebAssembly",
		Description: "For functions on f/wasm that are source files (rust, go, javascript or python). Builds them on the server's builder, without saving or deploying, and answers application/x-ndjson as it goes: " +
			"`{\"type\":\"state\",\"state\":\"waiting|toolchain|building|reading\",\"text\":…}`, `{\"type\":\"progress\",\"doneBytes\":…,\"totalBytes\":…}` while the toolchain downloads, `{\"type\":\"log\",\"text\":…}`, " +
			"and always last `{\"type\":\"result\",\"result\":{…}}` with the compiler's messages at their file, line and column. `Accept: application/json` gets only the result. " +
			"Closing the request stops the compile. A newer compile of the same function by the same user ends this one (outcome superseded). A deploy of the same code after it uses the component it made. Needs the right to deploy the function.",
		Parameters:  []*huma.Param{id},
		RequestBody: &huma.RequestBody{Content: map[string]*huma.MediaType{"application/json": {Schema: schema(FunctionCompile{})}}},
		Responses: map[string]*huma.Response{"200": {Description: "The events, or the result", Content: map[string]*huma.MediaType{
			"application/x-ndjson": {Schema: schema(functions.CompileEvent{})}, "application/json": {Schema: schema(functions.CompileResult{})}}}}})

	type componentIn struct {
		ID         string `path:"id" doc:"The function's resource id."`
		Deployment string `query:"deployment" doc:"A deployment of the function. Empty: what its spec names, or the serving deployment's."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-function-component", Method: http.MethodGet, Path: "/v1/functions/{id}/component", Tags: tags,
		Summary:     "What a function's component imports and exports",
		Description: "Read from the binary, without running it, and compared with what the function's runner provides: state missing means that the runner would refuse it, with the cause and the fix. To download the component itself, use get-function-artifact."},
		func(ctx context.Context, in *componentIn) (*struct{ Body FunctionComponent }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, head, r, err := s.fnResource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			a, err := s.artifactFor(ctx, e, in.ID, r, in.Deployment)
			if err != nil {
				return nil, s.fail(err)
			}
			_, caps, err := s.componentRunner(ctx, e, head, r, "")
			if err != nil {
				return nil, s.fail(err)
			}
			a, v, err := s.fn.Component(ctx, caps, e.ProjectID, in.ID, a)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body FunctionComponent }{FunctionComponent{Artifact: a, Component: v}}, nil
		})
}

func (s *Server) toolchainAdmin(ctx context.Context) error {
	p, err := me(ctx)
	if err != nil {
		return err
	}
	return s.Authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindComponent})
}

func (s *Server) compileFunction(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, e, head, res, ok := s.artifactFn(w, r, authz.Deploy)
	if !ok {
		return
	}
	id := r.PathValue("id")
	in := FunctionCompile{}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil && err != io.EOF {
		if mbe, ok := errors.AsType[*http.MaxBytesError](err); ok {
			writeProblem(w, http.StatusRequestEntityTooLarge, "too_large", "Too much code to compile", fmt.Sprintf("The files are more than %d bytes together, the most one request may send (Settings → api.request.max_body). A function's own limit is functions.files.max_bytes: move large files to a bucket.", mbe.Limit))
			return
		}
		writeProblem(w, http.StatusBadRequest, "invalid", "Body not valid", `The body is not the JSON this takes (`+err.Error()+`): send {"language":"rust","entry":"src/lib.rs","files":[{"path":"src/lib.rs","content":"…"}]}, or no body to compile your working copy.`)
		return
	}
	sp, caps, err := func() (*functions.Spec, *functionv1.Capabilities, error) {
		wc, err := s.workcopy(ctx, p, e, head, id, res)
		if err != nil {
			return nil, nil, err
		}
		sp := wc.Spec
		if in.Files != nil {
			sp.Files = in.Files
		}
		sp.Entry, sp.Preset = firstNonEmpty(in.Entry, sp.Entry), firstNonEmpty(in.Language, sp.Preset)
		sp.Preset, sp.Artifact = functions.CompileLanguage(&sp), nil
		if sp.Fetched() {
			return nil, nil, problem(http.StatusConflict, "source_not_manual", "Its code comes from elsewhere",
				res.Name+" takes its component from its source at every deploy, so there is nothing to compile here. Set its source to Manual first (Settings → Source), or build it where the source is.")
		}
		if len(sp.Files) == 0 {
			return nil, nil, problem(http.StatusConflict, "no_source", "Nothing to compile",
				res.Name+" has no source files, only a compiled component or nothing yet. Pick a language in its Code tab to start from code, or send files.")
		}
		if err := sp.Check(functions.SetFilesMax.Get(s.cfg, config.Instance)); err != nil {
			return nil, nil, err
		}
		_, caps, err := s.componentRunner(ctx, e, head, res, "")
		return &sp, caps, err
	}()
	if err != nil {
		writeHumaError(w, s.fail(err))
		return
	}
	req := functions.CompileRequest{ProjectID: e.ProjectID, EnvID: e.ID, ResID: id, Caps: caps, Spec: sp, By: p.User.ID}
	enc := json.NewEncoder(w)
	w.Header().Set("Cache-Control", "no-store")
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		out := s.fn.Compile(ctx, req, func(functions.CompileEvent) {})
		w.Header().Set("Content-Type", "application/json")
		_ = enc.Encode(out) // the client may have left
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("X-Accel-Buffering", "no")
	fl, _ := w.(http.Flusher)
	var mu sync.Mutex
	send := func(v any) {
		mu.Lock()
		defer mu.Unlock()
		if enc.Encode(v) == nil && fl != nil {
			fl.Flush()
		}
	}
	// An empty line now and then keeps proxies from closing a compile that is quiet for long.
	quiet, done := time.NewTicker(setCompileBeat.Get(s.cfg, config.Instance)), make(chan struct{})
	var beat sync.WaitGroup
	beat.Go(func() {
		for {
			select {
			case <-quiet.C:
				mu.Lock()
				if _, err := fmt.Fprintln(w); err == nil && fl != nil {
					fl.Flush()
				}
				mu.Unlock()
			case <-done:
				return
			}
		}
	})
	s.fn.Compile(ctx, req, func(ev functions.CompileEvent) { send(ev) })
	quiet.Stop()
	close(done)
	beat.Wait() // nothing may write once this returned
}

var setCompileBeat = config.NewDuration("functions.wasm.build.keepalive", 20*time.Second, config.UnitOf("ms"), config.Range(1000, 600_000), config.GroupOf("Functions"), config.IsAdvanced(),
	config.Desc("Compile stream keep-alive", "How often a compile that has nothing to say sends an empty line, so that a proxy in front of Kild does not close it. Keep it below the proxy's idle timeout."))

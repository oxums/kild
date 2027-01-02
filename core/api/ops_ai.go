package api

// AI (docs/10, D105–D108): the model provider status and spend, and the
// dashboard assistant. The assistant's tools are API operations
// (assistant.tools) run through the same handlers as HTTP calls, as the
// signed-in user narrowed to a credential that may only read and stage
// (narrowScopes): it can put changes in the user's draft but never apply,
// deploy or delete, which the server enforces (authz.Stage, authz.CanApply).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/assistant"
	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/coding"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/gen/kild/source/v1/sourcev1connect"
)

// aiP3 is the AI area's state.
type aiP3 struct {
	catalog   opCatalog
	ai        *ai.Service
	assistant *assistant.Service
	coding    *coding.Service
	listed    sync.Mutex // held while a host is added to a project's coding.egress.allow
}

func (s *Server) aiState() *aiP3 { return s.aiP3 }

// aiComps reaches ai/* and g/* instances.
type aiComps struct{ s *Server }

func (c aiComps) Conn(id string) (component.Conn, error) {
	if c.s.host == nil {
		return component.Conn{}, errors.New("no component host in this process")
	}
	return c.s.host.Conn(id)
}

func (c aiComps) Instances(ctx context.Context, kind string) ([]*domain.ComponentInstance, error) {
	return c.s.deploy.Components().Instances(ctx, kind)
}

func (c aiComps) Source(id string) (sourcev1connect.SourceServiceClient, error) {
	return c.s.deploy.Components().Source(id)
}

// AIStatus is what the assistant panel and coding view need to know first.
type AIStatus struct {
	Assistant    bool           `json:"assistant" doc:"assistant.enabled here"`
	Coding       bool           `json:"coding" doc:"coding.enabled here"`
	Provider     string         `json:"provider,omitempty" doc:"The ai/* instance in use."`
	ProviderKind string         `json:"providerKind,omitempty" doc:"openai, openrouter, anthropic, gemini, fake…"`
	Problem      string         `json:"problem,omitempty" doc:"Why no model can be asked, and how to fix it."`
	Model        string         `json:"model,omitempty" doc:"The model asked here (ai.model, else the provider's default)."`
	Models       []AIModel      `json:"models"`
	Caching      bool           `json:"promptCaching" doc:"The provider caches the stable prefix of each request."`
	Usage        *ai.MonthUsage `json:"usage,omitempty" doc:"This workspace's tokens this month."`
	Limit        int            `json:"monthlyTokenLimit" doc:"ai.spend.monthly_tokens (0: none)."`
}

// AIModel is one model a provider offers.
type AIModel struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	ContextTokens   uint64   `json:"contextTokens"`
	MaxOutputTokens uint64   `json:"maxOutputTokens"`
	Default         bool     `json:"default"`
	EffortLevels    []string `json:"effortLevels" doc:"This model's effort values, lowest first; empty: it has no effort setting."`
	Note            string   `json:"note,omitempty" doc:"A short note from the provider: price per million tokens in and out, deprecated, preview."`
	Inputs          []string `json:"inputs" doc:"What the model takes: text, image, pdf (as models.dev names them). Empty: unknown (images and PDFs are sent and the provider may refuse them)."`
}

// AssistantList is the caller's conversations.
type AssistantList struct {
	Items []assistant.ConversationView `json:"items"`
}

// AssistantSend is one message to the assistant.
type AssistantSend struct {
	ConversationID string   `json:"conversationId,omitempty" doc:"Continue this conversation; empty starts one."`
	EnvironmentID  string   `json:"environmentId,omitempty" doc:"The environment the user is looking at (its project, settings and spend apply)."`
	ProjectID      string   `json:"projectId,omitempty" doc:"The project, when no environment is open."`
	Text           string   `json:"text" maxLength:"20000" doc:"May be empty when attachments are given."`
	Attachments    []string `json:"attachments,omitempty" maxItems:"100" doc:"Ids from POST /v1/assistant/attachments (assistant.attachments.max_files per message)."`
	// What "@label" in the text points at.
	Mentions []*assistant.Mention `json:"mentions,omitempty" maxItems:"200" doc:"Things the text mentions as @label, by id (GET /v1/assistant/mentions finds them; assistant.mentions.max per message). They give no rights: each is looked up as you, and the assistant hears of what you may not see only that it is gone."`
	// What the user is looking at, as hints for the model (its tools still check access).
	Page      string `json:"page,omitempty" maxLength:"300" doc:"The page the user is on, e.g. \"deployment logs of api\"."`
	Selection string `json:"selection,omitempty" maxLength:"1000" doc:"What they selected or focused, with ids, e.g. \"deployment dep_1 of api (failed)\"."`
}

func (s *Server) initAI() {
	st := &aiP3{}
	s.aiP3 = st
	st.ai = ai.New(&ai.Service{Config: s.cfg, Store: s.st, Components: aiComps{s}, Log: s.log.With("area", "ai"), OnAlert: s.aiSpendAlert})
	st.assistant = assistant.New(&assistant.Service{AI: st.ai, Store: s.st, Config: s.cfg, Log: s.log.With("area", "assistant")})
	st.coding = coding.New(&coding.Service{Store: s.st, Config: s.cfg, AI: st.ai, Sandboxes: s.sbx(), Sources: aiComps{s}, Log: s.log.With("area", "coding"),
		Publish: s.bus.PublishEphemeral, Own: s.kildsName, Notify: lazyNotify{s}})
}

// aiScope resolves where a request acts: chain, workspace, project, environment.
func (s *Server) aiScope(ctx context.Context, p *auth.Principal, envID, projectID string) (config.Chain, *domain.Project, *domain.Environment, error) {
	chain := config.Chain{{Scope: config.ScopeInstance}}
	switch {
	case envID != "":
		e, pr, err := s.Authz.Env(ctx, p, authz.Read, envID)
		if err != nil {
			return nil, nil, nil, err
		}
		return s.envChain(ctx, e), pr, e, nil
	case projectID != "":
		pr, err := s.Authz.Project(ctx, p, authz.Read, projectID)
		if err != nil {
			return nil, nil, nil, err
		}
		if pr.WorkspaceID != "" {
			chain = append(chain, config.Ref{Scope: config.ScopeWorkspace, ID: pr.WorkspaceID})
		}
		return append(chain, config.Ref{Scope: config.ScopeProject, ID: pr.ID}), pr, nil, nil
	}
	return chain, nil, nil, nil
}

// assistantWrites are the only non-GET operations the assistant may call,
// whatever assistant.tools lists: they change nothing but the caller's draft.
// Defence in depth over the stage-only credential, since a few operations
// check the instance role alone.
var assistantWrites = append([]string{"stage-change", "discard-change", "discard-changeset", "render-template", "deploy-template", "stage-function", "check-function"}, readingPosts...)

// readingPosts are POSTs that only read: MCP clients are told so, and a
// read-only connection has them.
var readingPosts = []string{"query-telemetry", "run-saved-query", "validate-telemetry-query", "preview-log-metric", "explain-error", "try-router-rules", "plan-time-travel", "preview-build-list"}

// assistantDirect are writes that are not deploys, so the assistant makes
// them itself (D156), with the user's own permissions rather than the
// stage-only credential: the operation's authz decides, as for the user.
var assistantDirect = []string{"add-dashboard-panel"}

func assistantMay(op *opTool, id string) bool {
	return op != nil && (op.method == http.MethodGet || slices.Contains(assistantWrites, id) || slices.Contains(assistantDirect, id) ||
		slices.Contains(assistantActs, id) || slices.Contains(assistantConfirm, id))
}

// assistantPrincipal is who a tool call runs as: the stage-only credential,
// or for assistantDirect and assistantActs the user's own scopes (still never more).
func assistantPrincipal(p *auth.Principal, convID, op string) *auth.Principal {
	n := narrowed(p, "assistant:"+convID, false, time.Hour)
	if slices.Contains(assistantDirect, op) || slices.Contains(assistantActs, op) {
		n.Token.Scopes = nil // nil: all the user's roles allow
		if p.Token != nil {
			n.Token.Scopes = slices.Clone(p.Token.Scopes)
		}
	}
	return n
}

// assistantTools are the assistant's tools for one caller.
type assistantTools struct {
	s     *Server
	p     *auth.Principal
	outer *http.Request
	ids   []string
	pr    *domain.Project
}

func (t *assistantTools) List(context.Context) []*aiv1.Tool {
	cat := t.s.opTools()
	out := make([]*aiv1.Tool, 0, len(t.ids))
	for _, id := range t.ids {
		if op := cat[id]; assistantMay(op, id) {
			out = append(out, &aiv1.Tool{Name: id, Description: op.tool.Description, InputSchema: op.tool.InputSchema})
		}
	}
	return out
}

func (t *assistantTools) Call(ctx context.Context, convID string, call *aiv1.Block) (string, bool) {
	op := t.s.opTools()[call.Name]
	if !slices.Contains(t.ids, call.Name) || !assistantMay(op, call.Name) {
		return fmt.Sprintf("You cannot call %s: you may only read, stage changes into the user's draft, add dashboard panels, and run the actions your tools list. Tell the user how to do it themselves (for applying: review the draft in Changes and apply it).", call.Name), true
	}
	if slices.Contains(assistantActs, call.Name) || slices.Contains(assistantConfirm, call.Name) {
		return t.act(ctx, convID, call, op)
	}
	p := assistantPrincipal(t.p, convID, call.Name)
	ua := "Kild assistant (conversation " + convID + ")"
	if t.outer != nil {
		ua += "; " + t.outer.UserAgent()
	}
	args := call.Input
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	code, body, err := t.s.invokeOp(ctx, p, t.outer, ua, op, args)
	if err != nil {
		return err.Error(), true
	}
	if op.method != http.MethodGet {
		e := audit.Entry{Action: "assistant.tool", TargetKind: "conversation", TargetID: convID, TargetName: call.Name,
			Meta: map[string]any{"operation": call.Name, "status": code, "method": op.method, "path": op.path}}
		if t.pr != nil {
			e.ProjectID, e.WorkspaceID = t.pr.ID, t.pr.WorkspaceID
		}
		if err := audit.RecordWith(context.WithoutCancel(ctx), t.s.cfg, t.s.st, e); err != nil {
			t.s.log.Warn("audit", "action", e.Action, "err", err)
		}
	}
	res := opResult(code, body, 1<<30) // ai.tool_result.max_bytes cuts it in the loop
	return forModel(res.Text), res.IsError
}

// chat prepares one assistant exchange.
func (s *Server) chat(ctx context.Context, p *auth.Principal, outer *http.Request, in AssistantSend) (assistant.Chat, error) {
	chain, pr, e, err := s.aiScope(ctx, p, in.EnvironmentID, in.ProjectID)
	if err != nil {
		return assistant.Chat{}, err
	}
	if !assistant.Enabled(s.cfg, chain) {
		return assistant.Chat{}, fmt.Errorf("%w: the assistant is turned off here: turn on assistant.enabled in Settings → AI", store.ErrInvalid)
	}
	var ids []string
	for _, id := range strings.Split(assistant.SetTools.Get(s.cfg, chain), ",") {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}
	c := assistant.Chat{UserID: p.User.ID, ConversationID: in.ConversationID, Text: in.Text, Chain: chain, Context: map[string]string{},
		Tools: &assistantTools{s: s, p: p, outer: outer, ids: ids, pr: pr}, Attachments: in.Attachments}
	if len(in.Attachments) > 0 || in.ConversationID != "" { // the conversation may hold files another model read
		c.Model, c.Inputs = s.assistantModel(ctx, chain)
	}
	if c.Mentions, err = s.mentionsOf(ctx, p, chain, in.Mentions); err != nil {
		return assistant.Chat{}, err
	}
	if pr != nil {
		c.WorkspaceID, c.ProjectID = pr.WorkspaceID, pr.ID
		c.Context["projectId"], c.Context["projectName"] = pr.ID, pr.Name
	}
	if e != nil {
		c.EnvironmentID = e.ID
		c.Context["environmentId"], c.Context["environmentName"] = e.ID, e.Name
	}
	c.Context["today"] = time.Now().UTC().Format("2006-01-02")
	c.Context["page"], c.Context["selection"] = in.Page, in.Selection
	if o := s.aiState().assistant.Outcomes(ctx, p.User.ID, in.ConversationID); o != "" {
		c.Context["approvals"] = o
	}
	return c, nil
}

func (s *Server) registerAI() {
	s.initAI()
	st := s.aiState()
	tags := []string{"AI"}

	type statusIn struct {
		EnvironmentID string `query:"environmentId"`
		ProjectID     string `query:"projectId"`
		WorkspaceID   string `query:"workspaceId" doc:"A workspace, when no environment or project is given (its spend and limit)."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-ai-status", Method: http.MethodGet, Path: "/v1/ai/status", Tags: tags,
		Summary: "Model provider status", Description: "Whether the assistant and coding tasks are on where you are, the model provider in use with its models, and the workspace's token use this month."},
		func(ctx context.Context, in *statusIn) (*struct{ Body AIStatus }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			chain, ws, err := s.aiScopeAt(ctx, p, in.EnvironmentID, in.ProjectID, in.WorkspaceID)
			if err != nil {
				return nil, s.fail(err)
			}
			out := AIStatus{Assistant: assistant.Enabled(s.cfg, chain), Coding: coding.Enabled(s.cfg, chain), Models: []AIModel{}}
			if id, caps, err := st.ai.Capabilities(ctx, chain); err != nil {
				out.Provider, out.Problem = id, err.Error()
			} else {
				out.Provider, out.ProviderKind, out.Caching = id, caps.Provider, caps.PromptCaching
				if !caps.Available {
					out.Problem = caps.UnavailableReason
				}
				out.Model = ai.SetModel.Get(s.cfg, chain)
				if out.Model == "" {
					out.Model = caps.DefaultModel
				}
				if sn, err := s.hostSnapshot(id); err == nil {
					s.aiPrices(ctx, sn, caps)
				}
				for _, m := range caps.Models {
					out.Models = append(out.Models, aiModel(m, caps.DefaultModel))
				}
			}
			if ws != "" {
				out.Usage, _ = st.ai.Spend(ctx, ws)
				out.Limit = ai.SetMonthlyTokens.Get(s.cfg, chain)
			}
			return &struct{ Body AIStatus }{out}, nil
		})

	atags := []string{"Assistant"}
	huma.Register(s.api, huma.Operation{OperationID: "list-assistant-conversations", Method: http.MethodGet, Path: "/v1/assistant/conversations", Tags: atags,
		Summary: "List your assistant conversations", Description: "Yours only, pinned first, then newest (assistant.history.max are kept)."},
		func(ctx context.Context, _ *struct{}) (*struct{ Body AssistantList }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			items, err := st.assistant.List(ctx, p.User.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body AssistantList }{AssistantList{Items: items}}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "get-assistant-conversation", Method: http.MethodGet, Path: "/v1/assistant/conversations/{id}", Tags: atags,
		Summary: "Get an assistant conversation", Description: "Its messages, with each tool call and its result."},
		func(ctx context.Context, in *idPath) (*struct{ Body assistant.ConversationView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			c, err := st.assistant.Get(ctx, p.User.ID, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body assistant.ConversationView }{s.conversationView(ctx, p, c)}, nil
		})
	type patchIn struct {
		ID   string `path:"id"`
		Body struct {
			Title  *string `json:"title,omitempty" maxLength:"200"`
			Pinned *bool   `json:"pinned,omitempty"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-assistant-conversation", Method: http.MethodPatch, Path: "/v1/assistant/conversations/{id}", Tags: atags,
		Summary: "Rename or pin a conversation"},
		func(ctx context.Context, in *patchIn) (*struct{ Body *assistant.ConversationView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := st.assistant.Update(ctx, p.User.ID, in.ID, in.Body.Title, in.Body.Pinned); err != nil {
				return nil, s.fail(err)
			}
			c, err := st.assistant.Get(ctx, p.User.ID, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			v := s.conversationView(ctx, p, c)
			return &struct{ Body *assistant.ConversationView }{&v}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "delete-assistant-conversation", Method: http.MethodDelete, Path: "/v1/assistant/conversations/{id}", Tags: atags,
		DefaultStatus: http.StatusNoContent, Summary: "Delete a conversation", Description: "For good. What it staged stays in your draft."},
		func(ctx context.Context, in *idPath) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			return nil, s.fail(st.assistant.Delete(ctx, p.User.ID, in.ID))
		})
	huma.Register(s.api, huma.Operation{OperationID: "send-assistant-message", Method: http.MethodPost, Path: "/v1/assistant/messages", Tags: atags,
		Summary: "Ask the assistant",
		Description: "Runs the exchange to the end and answers the conversation. The assistant reads through API operations (assistant.tools) as you, and can stage changes " +
			"into your draft but never apply them: review and apply them in Changes. For a streamed answer use POST /v1/assistant/messages/stream."},
		func(ctx context.Context, in *struct{ Body AssistantSend }) (*struct{ Body assistant.ConversationView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			outer, _ := ctx.Value(reqKey{}).(*http.Request)
			c, err := s.chat(ctx, p, outer, in.Body)
			if err != nil {
				return nil, s.fail(err)
			}
			conv, err := st.assistant.Send(ctx, c)
			if conv == nil {
				return nil, s.fail(err)
			}
			if err != nil && !errors.Is(err, context.Canceled) {
				s.log.Warn("assistant exchange ended with an error", "conversation", conv.ID, "err", err)
			}
			return &struct{ Body assistant.ConversationView }{s.conversationView(ctx, p, conv)}, nil
		})

	s.mux.HandleFunc("POST /v1/assistant/messages/stream", s.serveAssistantStream)
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "stream-assistant-message", Method: http.MethodPost, Path: "/v1/assistant/messages/stream", Tags: atags,
		Summary: "Ask the assistant, streaming",
		Description: "Takes the body of POST /v1/assistant/messages and answers application/x-ndjson as the model works: first `{\"type\":\"started\",\"conversation\":{id,title}}`, " +
			"then events `{\"type\":\"text\",\"text\":\"…\"}`, `{\"type\":\"tool_call\",\"tool\":…,\"input\":…}`, `{\"type\":\"tool_result\",…}`, `{\"type\":\"turn\",…}`, `{\"type\":\"error\",\"text\":…}`, " +
			"and last `{\"type\":\"done\",\"conversation\":{…the conversation…}}`. Closing the request stops the model; what it said so far is kept.",
		RequestBody: &huma.RequestBody{Required: true, Content: map[string]*huma.MediaType{"application/json": {Schema: &huma.Schema{Ref: "#/components/schemas/AssistantSend"}}}},
		Responses:   map[string]*huma.Response{"200": {Description: "NDJSON events", Content: map[string]*huma.MediaType{"application/x-ndjson": {Schema: &huma.Schema{Type: "string"}}}}}})

	s.registerAIProviders()
	s.registerAISpend()
	s.registerAssistantAttachments()
	s.registerAssistantApprovals()
	s.registerAssistantMentions()
	s.registerCoding()
	s.registerMCP()
}

func (s *Server) serveAssistantStream(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p := principalFrom(ctx)
	if p == nil {
		s.writeAccessErr(w, auth.ErrUnauthenticated)
		return
	}
	var in AssistantSend
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&in); err != nil || (strings.TrimSpace(in.Text) == "" && len(in.Attachments) == 0) {
		writeProblem(w, http.StatusBadRequest, "invalid", "Body not valid", `Send {"text":"…","environmentId":"…"} (conversationId to continue one; attachments: ids from POST /v1/assistant/attachments).`)
		return
	}
	c, err := s.chat(ctx, p, r, in)
	if err != nil {
		s.writeAccessErr(w, err)
		return
	}
	fl, _ := w.(http.Flusher)
	var mu sync.Mutex
	enc := json.NewEncoder(w)
	started := false
	send := func(v any) {
		mu.Lock()
		defer mu.Unlock()
		if !started {
			started = true
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Accel-Buffering", "no")
			w.WriteHeader(http.StatusOK)
		}
		if enc.Encode(v) == nil && fl != nil {
			fl.Flush()
		}
	}
	c.Started = func(conv *assistant.Conversation) {
		send(map[string]any{"type": "started", "conversation": map[string]string{"id": conv.ID, "title": conv.Title}})
	}
	c.Emit = func(e ai.LoopEvent) { send(e) }
	conv, err := s.aiState().assistant.Send(ctx, c)
	if err != nil && !errors.Is(err, context.Canceled) { // canceled: the user pressed Stop or left
		id := in.ConversationID
		if conv != nil {
			id = conv.ID
		}
		s.log.Warn("assistant exchange ended with an error", "conversation", id, "streamed", true, "err", err)
	}
	if conv == nil {
		if !started {
			s.writeAccessErr(w, err)
			return
		}
		send(map[string]any{"type": "error", "text": err.Error()})
		return
	}
	// The loop already streamed its error event; the done line carries the stored conversation.
	send(map[string]any{"type": "done", "conversation": s.conversationView(context.WithoutCancel(ctx), p, conv)})
}

func (s *Server) startAI(ctx context.Context) {
	st := s.aiState()
	if st.coding != nil {
		st.coding.Start(ctx)
	}
	if st.ai != nil && s.host != nil { // model prices (D120): fetched in the background, never blocking startup
		s.wg.Go(func() { st.ai.Prices.Run(ctx) })
	}
}

// hostSnapshot is a component instance's snapshot (an error without a host).
func (s *Server) hostSnapshot(id string) (component.Snapshot, error) {
	if s.host == nil {
		return component.Snapshot{}, errors.New("no component host in this process")
	}
	return s.host.Get(id)
}

func (s *Server) stopAI() {
	if st := s.aiState(); st.coding != nil {
		st.coding.Stop()
	}
}

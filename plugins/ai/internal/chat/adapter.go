// Package chat is the OpenAI wire family shared by ai/openai and ai/openrouter:
// the Responses API (POST {base}/responses, OpenAI's
// own models; tool calling on current GPT models needs it) and the Chat
// Completions API (POST {base}/chat/completions, what OpenRouter and every
// OpenAI-compatible server speak). A provider package is a Spec: its
// defaults, schema, headers, request extras and model listing.
package chat

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"connectrpc.com/connect"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	"github.com/lu2000luk/kild/gen/kild/ai/v1/aiv1connect"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	"github.com/lu2000luk/kild/plugins/ai/internal/estimate"
	"github.com/lu2000luk/kild/plugins/ai/internal/kit"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// The wire protocols.
const (
	Responses = "responses"
	ChatAPI   = "chat-completions"
)

// ModelConf is one model the admin lists.
type ModelConf struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	ContextTokens   uint64   `json:"contextTokens"`
	MaxOutputTokens uint64   `json:"maxOutputTokens"`
	EffortLevels    []string `json:"effortLevels"`
}

// Header is one extra request header (a list, so the form can render it).
type Header struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Config is every key the family's instances use; each provider's schema
// shows the ones that apply to it.
type Config struct {
	BaseURL            string      `json:"baseUrl"`
	APIKey             string      `json:"apiKey"`
	Organization       string      `json:"organization"`
	Project            string      `json:"project"`
	API                string      `json:"api"`
	DefaultModel       string      `json:"defaultModel"`
	Models             []ModelConf `json:"models"`
	ModelsFallback     bool        `json:"modelsFallback"` // Models only stand in when the live list can't be had
	ListModels         *bool       `json:"listModels"`
	ModelCacheMinutes  int         `json:"modelCacheMinutes"`
	HideModels         *string     `json:"hideModels"`
	ContextTokens      uint64      `json:"contextTokens"`
	MaxTokens          uint32      `json:"maxTokens"`
	MaxTokensField     string      `json:"maxTokensField"`
	ReasoningEffort    *bool       `json:"reasoningEffort"`
	Effort             string      `json:"effort"`
	EffortLevels       []string    `json:"effortLevels"`
	IncludeUsage       *bool       `json:"includeUsage"`
	IncludeReasoning   *bool       `json:"includeReasoning"`
	Store              bool        `json:"store"`
	Headers            []Header    `json:"headers"`
	RequestTimeoutSecs int         `json:"requestTimeoutSeconds"`
	ListTimeoutSecs    int         `json:"listTimeoutSeconds"`
	MaxRetries         *int        `json:"maxRetries"`
	RetryBackoffMs     int         `json:"retryBackoffMs"`
	// Prompt caching (OpenAI)
	PromptCacheKey       *bool  `json:"promptCacheKey"`
	PromptCacheRetention string `json:"promptCacheRetention"`
	// OpenRouter: top-level cache_control for anthropic/* models
	PromptCaching *bool `json:"promptCaching"`
	// OpenRouter
	AppURL            string   `json:"appUrl"`
	AppName           *string  `json:"appName"`
	ToolsOnly         *bool    `json:"toolsOnly"`
	ShowPricing       *bool    `json:"showPricing"`
	FallbackModels    []string `json:"fallbackModels"`
	ProviderOrder     []string `json:"providerOrder"`
	AllowFallbacks    *bool    `json:"allowFallbacks"`
	ProviderSort      string   `json:"providerSort"`
	DataCollection    string   `json:"dataCollection"`
	RequireParameters bool     `json:"requireParameters"`
}

// Spec is one provider of the family.
type Spec struct {
	Info        sdk.Info
	Provider    string // Capabilities.provider and the raw-block tag
	Name        string // in messages: "OpenAI"
	BillingURL  string
	Defaults    Config      // what a zero field means
	Builtin     []kit.Model // the fallback model list
	NeedsKey    func(c *Config) bool
	Header      func(c *Config, r *http.Request)                   // headers beyond auth and the extra ones
	Body        func(c *Config, model string, body map[string]any) // request extras (chat completions)
	ListQuery   func(c *Config) string                             // appended to GET /models
	CheckKey    bool                                               // GET /key proves the key (OpenRouter's /models is public)
	PromptCache bool
	// CacheKey: the API takes prompt_cache_key and prompt_cache_retention.
	CacheKey bool
	// WebSearch adds the provider's own web search to a request body (both
	// wires build their body as a map) and says whether it did; false: this
	// instance or model has none, and body is untouched. nil: never.
	WebSearch func(c *Config, model string, ws *aiv1.WebSearch, body map[string]any) bool
	// Fast asks for the provider's fast tier in a request body.
	Fast func(c *Config, body map[string]any)
	// Migrate upgrades a stored config to Info.ConfigVersion (nil: none needed).
	Migrate func(ctx context.Context, from uint32, cfg json.RawMessage) (json.RawMessage, []string, error)
}

func bp(b bool) *bool { return &b }

// conf fills zero fields from the spec's defaults.
func (s *Spec) conf(c Config) Config {
	d := s.Defaults
	str := func(v *string, def string) {
		if *v == "" {
			*v = def
		}
	}
	str(&c.BaseURL, d.BaseURL)
	str(&c.API, d.API)
	str(&c.MaxTokensField, d.MaxTokensField)
	str(&c.Effort, d.Effort)
	str(&c.AppURL, d.AppURL)
	str(&c.ProviderSort, d.ProviderSort)
	str(&c.DataCollection, d.DataCollection)
	for _, p := range []struct{ v, def **bool }{{&c.ListModels, &d.ListModels}, {&c.ReasoningEffort, &d.ReasoningEffort},
		{&c.IncludeUsage, &d.IncludeUsage}, {&c.IncludeReasoning, &d.IncludeReasoning}, {&c.ToolsOnly, &d.ToolsOnly},
		{&c.ShowPricing, &d.ShowPricing}, {&c.AllowFallbacks, &d.AllowFallbacks}, {&c.PromptCacheKey, &d.PromptCacheKey},
		{&c.PromptCaching, &d.PromptCaching}} {
		if *p.v == nil {
			*p.v = *p.def
		}
		if *p.v == nil {
			*p.v = bp(false)
		}
	}
	if c.HideModels == nil {
		c.HideModels = d.HideModels
	}
	if c.AppName == nil {
		c.AppName = d.AppName
	}
	if c.MaxRetries == nil {
		c.MaxRetries = d.MaxRetries
	}
	if c.EffortLevels == nil {
		c.EffortLevels = d.EffortLevels
	}
	if c.ModelCacheMinutes == 0 {
		c.ModelCacheMinutes = d.ModelCacheMinutes
	}
	if c.ContextTokens == 0 {
		c.ContextTokens = d.ContextTokens
	}
	if c.MaxTokens == 0 {
		c.MaxTokens = d.MaxTokens
	}
	if c.RequestTimeoutSecs == 0 {
		c.RequestTimeoutSecs = d.RequestTimeoutSecs
	}
	if c.ListTimeoutSecs == 0 {
		c.ListTimeoutSecs = d.ListTimeoutSecs
	}
	if c.RetryBackoffMs == 0 {
		c.RetryBackoffMs = d.RetryBackoffMs
	}
	if c.DefaultModel == "" {
		c.DefaultModel = d.DefaultModel
	}
	return c
}

type adapter struct {
	aiv1connect.UnimplementedAIServiceHandler
	spec   *Spec
	cfg    sdk.Config[Config]
	cat    kit.Catalog
	unread kit.Unread
	fast   kit.Fast
}

// Factory builds a component from a spec.
func Factory(spec *Spec) sdk.Factory {
	return func(_ *sdk.Env) (*sdk.Plugin, error) {
		a := &adapter{spec: spec}
		return &sdk.Plugin{
			Info:    spec.Info,
			Migrate: spec.Migrate,
			Configure: func(_ context.Context, raw json.RawMessage) error {
				c, err := sdk.Decode[Config](raw)
				if err != nil {
					return err
				}
				if c.HideModels != nil && *c.HideModels != "" {
					if _, err := regexp.Compile(*c.HideModels); err != nil {
						return errors.New("hideModels is not a valid regular expression (" + err.Error() + "): fix it on this " + spec.Info.ID + " instance, or empty it")
					}
				}
				_, err = a.cfg.Set(raw)
				return err
			},
			Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
				mux.Handle(aiv1connect.NewAIServiceHandler(a, opts...))
			},
			Test: func(ctx context.Context, raw json.RawMessage) *componentv1.TestConfigResponse {
				c, _ := sdk.Decode[Config](raw)
				return a.cat.Test(ctx, a.source(spec.conf(c)))
			},
			ResolveOptions: func(ctx context.Context, req *componentv1.ResolveOptionsRequest) ([]*componentv1.Option, error) {
				if req.Rpc != "models" {
					return nil, connect.NewError(connect.CodeNotFound, errors.New("unknown options rpc "+req.Rpc+": this component offers \"models\""))
				}
				c, _ := sdk.Decode[Config](req.Config)
				return a.cat.Options(ctx, a.source(spec.conf(c)), req.Query), nil
			},
		}, nil
	}
}

func (a *adapter) conf() Config { return a.spec.conf(*a.cfg.Get()) }

func (a *adapter) where(c *Config) kit.Where {
	return kit.Where{Kind: a.spec.Info.ID, Name: a.spec.Name, Base: c.BaseURL, DefaultBase: a.spec.Defaults.BaseURL,
		BillingURL: a.spec.BillingURL, TimeoutSecs: c.RequestTimeoutSecs}
}

// client talks to the instance with key (empty: the instance's).
func (a *adapter) client(c *Config, key string) *kit.Client {
	if key == "" {
		key = c.APIKey
	}
	return &kit.Client{Where: a.where(c), Retries: max(*c.MaxRetries, 0), Backoff: time.Duration(c.RetryBackoffMs) * time.Millisecond,
		Header: func(r *http.Request) {
			if key != "" {
				r.Header.Set("Authorization", "Bearer "+key)
			}
			if a.spec.Header != nil {
				a.spec.Header(c, r)
			}
			for _, h := range c.Headers {
				if h.Name != "" {
					r.Header.Set(h.Name, h.Value)
				}
			}
		}}
}

func (a *adapter) noKey() string {
	return "no " + a.spec.Name + " API key: add one to this " + a.spec.Info.ID + " instance (Settings → Components → " + a.spec.Name + " → API key), or bring your own in Settings → AI"
}

func (a *adapter) noModel() string {
	return "no model is set: put the model's name in Default model on this " + a.spec.Info.ID + " instance (Settings → Components → " + a.spec.Name + "), e.g. one its server lists"
}

// source is what an instance with config c offers; userKey only changes
// which key lists (the cache stays the instance's).
func (a *adapter) source(c Config) kit.Source {
	s := kit.Source{Where: a.where(&c), Provider: a.spec.Provider, DefaultModel: c.DefaultModel, DefaultEffort: c.Effort,
		Levels: c.EffortLevels, NeedsKey: a.spec.NeedsKey != nil && a.spec.NeedsKey(&c), NoKey: a.noKey(), NoModel: a.noModel(),
		Key: c.APIKey, TTL: time.Duration(c.ModelCacheMinutes) * time.Minute, ListTimeout: time.Duration(c.ListTimeoutSecs) * time.Second,
		Context: c.ContextTokens, MaxOut: uint64(c.MaxTokens), PromptCaching: a.spec.PromptCache, ExactCount: c.API == Responses}
	if !*c.ReasoningEffort {
		s.Levels, s.DefaultEffort = []string{}, ""
	}
	if len(c.Models) > 0 {
		s.Pinned = !c.ModelsFallback
		for _, m := range c.Models {
			s.Static = append(s.Static, kit.Model{ID: m.ID, Name: m.Name, Context: m.ContextTokens, MaxOut: m.MaxOutputTokens, Effort: m.EffortLevels})
		}
	} else {
		s.Static = a.spec.Builtin
		if c.DefaultModel != "" && len(s.Static) == 0 {
			s.Static = []kit.Model{{ID: c.DefaultModel}}
		}
	}
	if *c.ListModels {
		s.List = func(ctx context.Context, key string) ([]kit.Model, error) {
			return a.list(ctx, &c, key)
		}
	}
	if a.spec.WebSearch != nil {
		s.WebSearch = func(m kit.Model) bool {
			return a.spec.WebSearch(&c, m.ID, &aiv1.WebSearch{Enabled: true}, map[string]any{})
		}
	}
	if a.spec.CheckKey {
		s.CheckKey = func(ctx context.Context, key string) error {
			var v map[string]any
			return a.client(&c, key).GetJSON(ctx, "/key", &v)
		}
	}
	return s
}

func (a *adapter) GetCapabilities(ctx context.Context, req *connect.Request[aiv1.GetCapabilitiesRequest]) (*connect.Response[aiv1.GetCapabilitiesResponse], error) {
	caps := a.cat.Caps(ctx, a.source(a.conf()), req.Msg.Refresh, req.Msg.ApiKey)
	if !*a.conf().ReasoningEffort {
		caps.EffortLevels = nil
	}
	return connect.NewResponse(&aiv1.GetCapabilitiesResponse{Capabilities: caps}), nil
}

// turn is what both protocols need for one call.
type turn struct {
	c      Config
	model  string
	effort string
	cl     *kit.Client
	tag    string // Block.provider of raw blocks this protocol replays
}

// post sends body, on the provider's fast tier when req asks for it and the
// provider has one for the model.
func (a *adapter) post(ctx context.Context, t *turn, req *aiv1.StreamRequest, path string, body map[string]any) (*http.Response, error) {
	raw, _ := json.Marshal(body)
	key := req.ApiKey
	if key == "" {
		key = t.c.APIKey
	}
	return kit.TryFast(&a.fast, req.Fast && a.spec.Fast != nil, t.cl.Base, key, t.model, func(fast bool) (*http.Response, error) {
		if !fast {
			return t.cl.Do(ctx, http.MethodPost, path, raw, t.model)
		}
		a.spec.Fast(&t.c, body)
		quick, _ := json.Marshal(body)
		once := *t.cl
		once.Retries = 0 // standard speed now beats the fast tier later
		return once.Do(ctx, http.MethodPost, path, quick, t.model)
	})
}

// webSearch adds the provider's web search to body when the request asks for it.
func (a *adapter) webSearch(t *turn, ws *aiv1.WebSearch, body map[string]any) bool {
	return kit.Searching(ws) && a.spec.WebSearch != nil && a.spec.WebSearch(&t.c, t.model, ws, body)
}

func (a *adapter) turn(req *aiv1.StreamRequest) (*turn, error) {
	c := a.conf()
	t := &turn{c: c, model: req.Model, cl: a.client(&c, req.ApiKey), tag: a.spec.Provider + "/" + c.API}
	if t.model == "" {
		t.model = c.DefaultModel
	}
	if t.model == "" {
		ms, _ := a.cat.Models(a.source(c))
		if len(ms) == 0 {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New(a.noModel()))
		}
		t.model = ms[0].ID
	}
	if a.spec.NeedsKey != nil && a.spec.NeedsKey(&c) && c.APIKey == "" && req.ApiKey == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New(a.noKey()))
	}
	if *c.ReasoningEffort {
		t.effort = a.cat.Effort(a.source(c), t.model, req.Effort)
	}
	return t, nil
}

func (a *adapter) Stream(ctx context.Context, req *connect.Request[aiv1.StreamRequest], st *connect.ServerStream[aiv1.StreamResponse]) error {
	t, err := a.turn(req.Msg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(t.c.RequestTimeoutSecs)*time.Second)
	defer cancel()
	stream := a.streamChat
	if t.c.API == Responses {
		stream = a.streamResponses
	}
	err = stream(ctx, t, req.Msg, st)
	if unreadable(err) && a.unread.Refused(req.Msg.Messages, t.isReasoning) {
		err = stream(ctx, t, req.Msg, st)
	}
	if err != nil {
		return kit.Connect(err)
	}
	return nil
}

// unreadable reports a request refused, before any output, for the reasoning
// it brought back: OpenAI's is encrypted for the organization of the key that
// made it (invalid_encrypted_content), Claude's (over OpenRouter) is bound to
// what came before it.
func unreadable(err error) bool {
	var ke *kit.Error
	return errors.As(err, &ke) && ke.Status == http.StatusBadRequest &&
		(strings.Contains(ke.Msg, "ncrypted content") || strings.Contains(ke.Msg, "bound to a different conversation"))
}

// isReasoning reports a block that holds reasoning, or that OpenAI refuses
// without the reasoning before it (a web search).
func (t *turn) isReasoning(b *aiv1.Block) bool {
	return b.Provider == t.tag && len(b.Raw) > 0 && b.Type != aiv1.BlockType_BLOCK_TYPE_TEXT && b.Type != aiv1.BlockType_BLOCK_TYPE_TOOL_USE
}

func (a *adapter) CountTokens(ctx context.Context, req *connect.Request[aiv1.CountTokensRequest]) (*connect.Response[aiv1.CountTokensResponse], error) {
	est := connect.NewResponse(&aiv1.CountTokensResponse{InputTokens: estimate.Tokens(req.Msg.System, req.Msg.Messages, req.Msg.Tools)})
	if a.conf().API != Responses {
		return est, nil // Chat Completions has no counting endpoint
	}
	t, err := a.turn(&aiv1.StreamRequest{Model: req.Msg.Model, ApiKey: req.Msg.ApiKey})
	if err != nil {
		return est, nil //nolint:nilerr // an estimate still answers
	}
	n, err := a.countResponses(ctx, t, req.Msg)
	if err != nil {
		return est, nil //nolint:nilerr // an estimate still answers
	}
	return connect.NewResponse(&aiv1.CountTokensResponse{InputTokens: n, Exact: true}), nil
}

func toolSchema(t *aiv1.Tool) json.RawMessage {
	if len(t.InputSchema) == 0 {
		return json.RawMessage(`{"type":"object"}`)
	}
	return json.RawMessage(t.InputSchema)
}

package api

// Model providers for people (D110): every ai/* instance with what it can do
// (models, effort levels, whether it answers), what the scope resolves to for
// the assistant and coding tasks, a connection test anyone signed in may run,
// and each user's own key per provider, sealed. Managing the instances
// (add, configure, default, enable, delete) stays on the components API,
// which is for admins.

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

	"github.com/oxums/kild/core/ai"
	"github.com/oxums/kild/core/audit"
	"github.com/oxums/kild/core/auth"
	"github.com/oxums/kild/core/authz"
	"github.com/oxums/kild/core/component"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/store"
	aiv1 "github.com/oxums/kild/gen/kild/ai/v1"
)

// AIProvider is one ai/* instance as the AI settings show it.
type AIProvider struct {
	ID            string      `json:"id"`
	Name          string      `json:"name"`
	Component     string      `json:"component" doc:"ai/openai, ai/openrouter, ai/anthropic, ai/gemini…"`
	Type          string      `json:"type" doc:"The provider kind it reports: openai, openrouter, anthropic, gemini, fake."`
	DisplayName   string      `json:"displayName" doc:"The component's name, e.g. OpenAI."`
	Icon          string      `json:"icon,omitempty" doc:"The component's icon: a Lucide name, or svgl:<slug> for a logo."`
	CustomIcon    domain.Icon `json:"customIcon,omitzero" doc:"The icon set on this instance (PATCH /v1/components/{id}); shown instead of icon."`
	Enabled       bool        `json:"enabled"`
	IsDefault     bool        `json:"isDefault"`
	State         string      `json:"state"`
	StateMessage  string      `json:"stateMessage,omitempty"`
	BaseURL       string      `json:"baseUrl,omitempty" doc:"Its API URL (admins only)."`
	Available     bool        `json:"available" doc:"It can answer now."`
	Problem       string      `json:"problem,omitempty" doc:"Why it can't answer, and the fix."`
	TestWakes     bool        `json:"testWakes,omitempty" doc:"A test wakes it up and keeps it awake, so test it only when somebody asks."`
	DefaultModel  string      `json:"defaultModel,omitempty"`
	Models        []AIModel   `json:"models"`
	ModelsLive    bool        `json:"modelsLive" doc:"The models came from the provider's API, not the configured or built-in list."`
	EffortLevels  []string    `json:"effortLevels" doc:"The effort values it accepts, lowest first; empty: no effort control."`
	DefaultEffort string      `json:"defaultEffort,omitempty"`
	PromptCaching bool        `json:"promptCaching"`
	OwnKey        bool        `json:"ownKey" doc:"You stored a key of your own for it."`
	OwnKeyCount   *int        `json:"ownKeyCount,omitempty" doc:"How many people stored their own key for it (admins only). Deleting the provider deletes those keys too."`
}

// AISelection is what a scope resolves to.
type AISelection struct {
	Provider string `json:"provider,omitempty" doc:"The instance asked."`
	Model    string `json:"model,omitempty" doc:"The model asked (the setting, else the provider's default)."`
	Effort   string `json:"effort,omitempty" doc:"The effort asked (the setting, else the provider's)."`
	Problem  string `json:"problem,omitempty" doc:"Why no provider resolves here, and the fix."`
}

// AIProviders is the AI settings' view of the providers.
type AIProviders struct {
	Items     []AIProvider   `json:"items"`
	Assistant AISelection    `json:"assistant"`
	Coding    AISelection    `json:"coding"`
	CanManage bool           `json:"canManage" doc:"You may add, configure and remove providers (the components API)."`
	Prices    ai.PriceStatus `json:"prices" doc:"Where the models' price notes come from (models.dev, D120). Admins refresh them with POST /v1/ai/prices/refresh."`
}

// AIProviderTest is a connection test's answer.
type AIProviderTest struct {
	OK        bool       `json:"ok"`
	Message   string     `json:"message" doc:"What happened; on failure why and the fix."`
	LatencyMs int64      `json:"latencyMs"`
	Provider  AIProvider `json:"provider"`
}

// aiScopeAt is aiScope plus a workspace (the Settings screen edits at one).
func (s *Server) aiScopeAt(ctx context.Context, p *auth.Principal, envID, projectID, workspaceID string) (config.Chain, string, error) {
	if envID == "" && projectID == "" && workspaceID != "" {
		if _, err := s.Authz.Workspace(ctx, p, authz.Read, workspaceID); err != nil {
			return nil, "", err
		}
		return config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeWorkspace, ID: workspaceID}}, workspaceID, nil
	}
	chain, pr, _, err := s.aiScope(ctx, p, envID, projectID)
	if err != nil {
		return nil, "", err
	}
	ws := ""
	if pr != nil {
		ws = pr.WorkspaceID
	}
	return chain, ws, nil
}

// aiKeyCounts is how many people stored their own key per provider, for
// admins (who may delete providers, and those keys with them); else nil.
func (s *Server) aiKeyCounts(ctx context.Context, admin bool) map[string]int {
	if !admin {
		return nil
	}
	n, err := ai.OwnKeyCounts(ctx, s.st)
	if err != nil {
		s.log.Warn("cannot count people's own AI keys; the delete confirmation says so in general", "err", err)
		return nil
	}
	return n
}

// aiModel is one model of caps as the API shows it.
func aiModel(m *aiv1.Model, def string) AIModel {
	return AIModel{ID: m.Id, Name: m.DisplayName, ContextTokens: m.ContextTokens, MaxOutputTokens: m.MaxOutputTokens, Default: m.Id == def,
		EffortLevels: append([]string{}, m.EffortLevels...), Note: m.Note, Inputs: append([]string{}, m.Inputs...)}
}

// aiProvider builds one view; caps nil means it was not asked (off or not running).
func (s *Server) aiProvider(ctx context.Context, snap component.Snapshot, rec *domain.ComponentInstance, admin bool, caps *aiv1.Capabilities, capsErr error, own map[string]bool, keys map[string]int) AIProvider {
	v := AIProvider{ID: snap.ID, Name: snap.Name, Component: snap.Component, Enabled: snap.Enabled, State: string(snap.State),
		StateMessage: snap.Reason, Models: []AIModel{}, EffortLevels: []string{}, OwnKey: own[snap.ID]}
	if keys != nil {
		n := keys[snap.ID]
		v.OwnKeyCount = &n
	}
	_, v.Type, _ = strings.Cut(snap.Component, "/")
	v.DisplayName = v.Type
	if rec != nil {
		v.IsDefault, v.CustomIcon, v.TestWakes = rec.IsDefault, rec.Icon, ofService(rec.Config)
	}
	if info, err := s.host.Describe(ctx, snap.Component); err == nil { // cached after the first call
		v.DisplayName, v.Icon = info.DisplayName, info.Icon
	}
	if admin {
		if c, err := s.host.Config(ctx, snap.ID); err == nil {
			var cfg struct {
				BaseURL string `json:"baseUrl"`
			}
			_ = json.Unmarshal(c.Config, &cfg)
			v.BaseURL = cfg.BaseURL
		}
	}
	switch {
	case !snap.Enabled:
		v.Problem = fmt.Sprintf("%s is turned off: turn it on in Settings → AI → Providers.", snap.Name)
	case capsErr != nil:
		v.Problem = capsErr.Error()
	case caps != nil:
		s.aiPrices(ctx, snap, caps)
		v.Type, v.Available, v.Problem = caps.Provider, caps.Available, caps.UnavailableReason
		v.DefaultModel, v.ModelsLive, v.PromptCaching, v.DefaultEffort = caps.DefaultModel, caps.ModelsLive, caps.PromptCaching, caps.DefaultEffort
		v.EffortLevels = append(v.EffortLevels, caps.EffortLevels...)
		for _, m := range caps.Models {
			v.Models = append(v.Models, aiModel(m, caps.DefaultModel))
		}
	}
	return v
}

// aiPrices adds models.dev price notes (and names) to the models of caps,
// those of instance snap, unless it turned showPricing off (D120).
func (s *Server) aiPrices(ctx context.Context, snap component.Snapshot, caps *aiv1.Capabilities) {
	if s.host == nil {
		return
	}
	if c, err := s.host.Config(ctx, snap.ID); err == nil {
		s.aiState().ai.Prices.Annotate(snap.Component, c.Config, caps)
	}
}

// aiAsk reports whether a provider is worth asking (on and taking calls).
func aiAsk(snap component.Snapshot) bool {
	return snap.Enabled && (snap.State == component.StateServing || snap.State == component.StateHealthy || snap.State == component.StateReconfiguring)
}

func (s *Server) aiSnapshots(ctx context.Context) ([]component.Snapshot, map[string]*domain.ComponentInstance, error) {
	if s.host == nil {
		return nil, nil, errors.New("no component host in this process")
	}
	recs, err := s.st.ListComponentInstances(ctx, ai.Kind)
	if err != nil {
		return nil, nil, err
	}
	byID := map[string]*domain.ComponentInstance{}
	for _, r := range recs {
		byID[r.ID] = r
	}
	var out []component.Snapshot
	for _, sn := range s.host.List() {
		if byID[sn.ID] != nil || strings.HasPrefix(sn.Component, ai.Kind+"/") {
			out = append(out, sn)
		}
	}
	return out, byID, nil
}

func (s *Server) aiSelection(ctx context.Context, chain config.Chain, coding bool, items []AIProvider) AISelection {
	id, err := s.aiState().ai.ProviderFor(ctx, chain, coding)
	if err != nil {
		return AISelection{Problem: err.Error()}
	}
	_, model, effort := ai.Choice(s.cfg, chain, coding)
	sel := AISelection{Provider: id, Model: model, Effort: effort}
	if i := slices.IndexFunc(items, func(p AIProvider) bool { return p.ID == id }); i >= 0 {
		p := items[i]
		if sel.Model == "" {
			sel.Model = p.DefaultModel
		}
		if sel.Effort == "" {
			sel.Effort = p.DefaultEffort
		}
		if !p.Available && p.Problem != "" {
			sel.Problem = p.Problem
		}
	} else {
		sel.Problem = fmt.Sprintf("the model provider %q does not exist (any more): pick another in Settings → AI", id)
	}
	return sel
}

func (s *Server) registerAIProviders() {
	st := s.aiState()
	tags := []string{"AI"}

	type listIn struct {
		WorkspaceID   string `query:"workspaceId" doc:"Resolve the choice for this workspace."`
		ProjectID     string `query:"projectId"`
		EnvironmentID string `query:"environmentId"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-ai-providers", Method: http.MethodGet, Path: "/v1/ai/providers", Tags: tags,
		Summary: "Model providers",
		Description: "Every ai/* instance with its models, effort levels and whether it can answer, and the provider, model and effort the assistant and coding tasks use in the given scope. " +
			"Answers from each provider's cached model list; POST /v1/ai/providers/{id}/test asks the provider now. Base URLs are shown to admins only."},
		func(ctx context.Context, in *listIn) (*struct{ Body AIProviders }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			chain, _, err := s.aiScopeAt(ctx, p, in.EnvironmentID, in.ProjectID, in.WorkspaceID)
			if err != nil {
				return nil, s.fail(err)
			}
			snaps, recs, err := s.aiSnapshots(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			own, err := st.ai.OwnKeys(ctx, p.User.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			admin := s.isAdmin(ctx, p)
			keys := s.aiKeyCounts(ctx, admin)
			out := AIProviders{Items: make([]AIProvider, len(snaps)), CanManage: admin, Prices: st.ai.Prices.Status()}
			var wg sync.WaitGroup // in-process calls answered from each provider's cache: ask them side by side
			for i, sn := range snaps {
				wg.Go(func() {
					var caps *aiv1.Capabilities
					var cerr error
					if aiAsk(sn) {
						caps, cerr = st.ai.ProviderCaps(ctx, sn.ID, false, "")
					}
					out.Items[i] = s.aiProvider(ctx, sn, recs[sn.ID], admin, caps, cerr, own, keys)
				})
			}
			wg.Wait()
			out.Assistant = s.aiSelection(ctx, chain, false, out.Items)
			out.Coding = s.aiSelection(ctx, chain, true, out.Items)
			return &struct{ Body AIProviders }{out}, nil
		})

	// test asks the provider now, with the caller's own key when they have one.
	test := func(ctx context.Context, p *auth.Principal, id string) (*AIProviderTest, error) {
		snaps, recs, err := s.aiSnapshots(ctx)
		if err != nil {
			return nil, err
		}
		i := slices.IndexFunc(snaps, func(sn component.Snapshot) bool { return sn.ID == id })
		if i < 0 {
			return nil, fmt.Errorf("%w: no model provider %q: list them with GET /v1/ai/providers", store.ErrNotFound, id)
		}
		sn := snaps[i]
		own, err := st.ai.OwnKeys(ctx, p.User.ID)
		if err != nil {
			return nil, err
		}
		admin := s.isAdmin(ctx, p)
		keys := s.aiKeyCounts(ctx, admin)
		if !aiAsk(sn) {
			v := s.aiProvider(ctx, sn, recs[id], admin, nil, nil, own, keys)
			msg := v.Problem
			if msg == "" {
				msg = fmt.Sprintf("%s is %s, not taking calls yet: wait a moment, or open it in Settings → Components to see why (%s).", sn.Name, sn.State, firstNonEmpty(sn.Reason, sn.LastError, "no error recorded"))
			}
			return &AIProviderTest{Message: msg, Provider: v}, nil
		}
		key, err := st.ai.OwnKey(ctx, p.User.ID, id)
		if err != nil {
			return nil, err
		}
		tctx, cancel := context.WithTimeout(ctx, ai.SetTestTimeout.Get(s.cfg, config.Instance))
		defer cancel()
		t0 := time.Now()
		caps, cerr := st.ai.ProviderCaps(tctx, id, true, key)
		lat := time.Since(t0).Milliseconds()
		if errors.Is(tctx.Err(), context.DeadlineExceeded) {
			cerr = fmt.Errorf("%s did not answer within %s: check the server's internet access and the provider's base URL, or raise ai.providers.test_timeout", sn.Name, ai.SetTestTimeout.Get(s.cfg, config.Instance))
		}
		v := s.aiProvider(ctx, sn, recs[id], admin, caps, cerr, own, keys)
		res := &AIProviderTest{OK: v.Available, LatencyMs: lat, Provider: v}
		switch {
		case !v.Available:
			res.Message = firstNonEmpty(v.Problem, "The provider says it can't answer, without a reason: open it in Settings → Components and check its logs.")
		case v.ModelsLive:
			res.Message = fmt.Sprintf("Connected in %d ms: %d models.", lat, len(v.Models))
		default:
			res.Message = fmt.Sprintf("Connected in %d ms, using the configured model list.", lat)
		}
		return res, nil
	}

	huma.Register(s.api, huma.Operation{OperationID: "test-ai-provider", Method: http.MethodPost, Path: "/v1/ai/providers/{id}/test", Tags: tags,
		Summary: "Test a model provider",
		Description: "Asks the provider's API now (its model list, which checks the base URL and key), with your own key for it when you set one. " +
			"A provider that can't answer is not an error: ok is false and message says why and how to fix it. Waits at most ai.providers.test_timeout."},
		func(ctx context.Context, in *idPath) (*struct{ Body AIProviderTest }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			res, err := test(ctx, p, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body AIProviderTest }{*res}, nil
		})

	type keyIn struct {
		ID   string `path:"id"`
		Body struct {
			Key string `json:"key" minLength:"1" maxLength:"4096" doc:"Your API key for this provider. Stored sealed, never shown again or logged."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "set-ai-provider-key", Method: http.MethodPut, Path: "/v1/ai/providers/{id}/key", Tags: tags,
		Summary: "Use your own key for a provider",
		Description: "Your requests to this provider (assistant, coding tasks) use it instead of the instance's key. Stored sealed, then checked like POST …/test: " +
			"ok false means it is stored but the check failed, with why."},
		func(ctx context.Context, in *keyIn) (*struct{ Body AIProviderTest }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			key := strings.TrimSpace(in.Body.Key)
			if key == "" {
				return nil, s.fail(fmt.Errorf("%w: the key is empty: paste the API key from the provider's console", store.ErrInvalid))
			}
			snaps, _, err := s.aiSnapshots(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if !slices.ContainsFunc(snaps, func(sn component.Snapshot) bool { return sn.ID == in.ID }) {
				return nil, s.fail(fmt.Errorf("%w: no model provider %q: list them with GET /v1/ai/providers", store.ErrNotFound, in.ID))
			}
			if err := st.ai.SetOwnKey(ctx, p.User.ID, in.ID, key); err != nil {
				return nil, s.fail(err)
			}
			s.auditQuiet(ctx, audit.Entry{Action: "ai.provider_key.set", TargetKind: "ai_provider", TargetID: in.ID, TargetName: in.ID})
			res, err := test(ctx, p, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if res.OK {
				res.Message = "Key saved. " + res.Message
			} else {
				res.Message = "Key saved, but the check failed: " + res.Message
			}
			return &struct{ Body AIProviderTest }{*res}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "delete-ai-provider-key", Method: http.MethodDelete, Path: "/v1/ai/providers/{id}/key", Tags: tags,
		DefaultStatus: http.StatusNoContent, Summary: "Stop using your own key for a provider", Description: "Your requests go back to the instance's key. Nothing happens when you had none."},
		func(ctx context.Context, in *idPath) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := st.ai.DeleteOwnKey(ctx, p.User.ID, in.ID); err != nil {
				return nil, s.fail(err)
			}
			s.auditQuiet(ctx, audit.Entry{Action: "ai.provider_key.delete", TargetKind: "ai_provider", TargetID: in.ID, TargetName: in.ID})
			return nil, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-ai-prices", Method: http.MethodGet, Path: "/v1/ai/prices", Tags: tags,
		Summary: "Model price catalog status",
		Description: "Where the price notes of the models come from (ai.prices.url, models.dev by default), when they were fetched, how many models are priced, and why the last fetch failed if it did. " +
			"Notes are added for Anthropic, OpenAI, Gemini, OpenRouter and OpenAI-compatible providers models.dev knows, unless the instance turns showPricing off."},
		func(ctx context.Context, _ *struct{}) (*struct{ Body ai.PriceStatus }, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body ai.PriceStatus }{st.ai.Prices.Status()}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "refresh-ai-prices", Method: http.MethodPost, Path: "/v1/ai/prices/refresh", Tags: tags,
		Summary: "Fetch model prices again",
		Description: "Admins: downloads ai.prices.url now (within ai.prices.timeout) and stores it; the model lists show the new prices at once. " +
			"A failed fetch is not an error: the prices in use stay, and error says why and how to fix it."},
		func(ctx context.Context, _ *struct{}) (*struct{ Body ai.PriceStatus }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.Authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindComponent}); err != nil {
				return nil, s.fail(err)
			}
			res, _ := st.ai.Prices.Refresh(ctx) // the failure is in res.Error
			return &struct{ Body ai.PriceStatus }{res}, nil
		})
}

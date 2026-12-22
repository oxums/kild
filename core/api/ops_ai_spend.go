package api

// AI spend (D105, D193): this month's use against the workspace, per-person
// and per-provider limits, the per-person overrides, and each provider's
// limit and prices. Notifications when a limit passes ai.spend.notify_percent
// or is reached, once per limit per month.

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
)

func init() {
	notify.RegisterEvent(notify.EventType{Name: "ai.spend.threshold", Group: "AI", Title: "AI spend near a limit",
		Description: "A workspace, person or model provider passed ai.spend.notify_percent of its monthly AI limit. Once per limit per month, to workspace admins (and the person, for a personal limit).", Severity: notify.Warning})
	notify.RegisterEvent(notify.EventType{Name: "ai.spend.limit", Group: "AI", Title: "AI spend limit reached",
		Description: "A monthly AI limit was reached, so requests under it stop until the 1st (UTC) or until it is raised.", Severity: notify.Critical})
}

// AISpendUser is one person's use in a workspace this month.
type AISpendUser struct {
	UserID   string    `json:"userId"`
	Name     string    `json:"name"`
	Email    string    `json:"email,omitempty"`
	Used     ai.Amount `json:"used" doc:"On the workspace's keys."`
	Own      ai.Amount `json:"own" doc:"On their own keys (counts towards their limit only with ai.spend.own_key_counts)."`
	Limit    ai.Limit  `json:"limit" doc:"In effect: the override, else ai.spend.user_monthly_*."`
	Override *ai.Limit `json:"override,omitempty" doc:"Set by a workspace admin; absent: the workspace default applies."`
}

// AISpendLine is a use against its limit.
type AISpendLine struct {
	Used  ai.Amount `json:"used"`
	Limit ai.Limit  `json:"limit"`
}

// AISpendProvider is one provider instance's use this month, all workspaces.
type AISpendProvider struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Component string    `json:"component"`
	Used      ai.Amount `json:"used" doc:"All workspaces, on the provider's own key (people's own keys never count)."`
	Limit     ai.Limit  `json:"limit"`
	Priced    bool      `json:"priced" doc:"At least one of its models has a price; false: only tokens count."`
}

// AISpend is a workspace's AI use this month against every limit.
type AISpend struct {
	Month              string            `json:"month" doc:"2026-12 (UTC)."`
	ResetsAt           time.Time         `json:"resetsAt"`
	CanManageWorkspace bool              `json:"canManageWorkspace" doc:"You may set per-person overrides (workspace admin)."`
	CanManageProviders bool              `json:"canManageProviders" doc:"You may set provider limits and prices (instance admin)."`
	OwnKeyCounts       bool              `json:"ownKeyCounts"`
	NotifyPercent      int               `json:"notifyPercent"`
	Workspace          AISpendLine       `json:"workspace"`
	Me                 AISpendUser       `json:"me"`
	Users              []AISpendUser     `json:"users" doc:"Workspace admins: everyone with use or an override, most cost first. Others: empty."`
	Providers          []AISpendProvider `json:"providers"`
}

// AIPriceRow is one model's price on a provider.
type AIPriceRow struct {
	Model   string    `json:"model"`
	Name    string    `json:"name,omitempty"`
	Price   *ai.Price `json:"price,omitempty" doc:"In effect; absent: unpriced (tokens only)."`
	Default *ai.Price `json:"default,omitempty" doc:"Without the override: models.dev's, else built-in."`
	Source  string    `json:"source" enum:"override,models.dev,built-in,none"`
}

// AIProviderBudget is a provider instance's monthly limit and prices.
type AIProviderBudget struct {
	Limit  ai.Limit     `json:"limit"`
	Prices []AIPriceRow `json:"prices"`
}

// aiSpendAlert notifies about a limit crossing (ai.Service.OnAlert).
func (s *Server) aiSpendAlert(ctx context.Context, a ai.SpendAlert) {
	if s.p2.notify == nil {
		return
	}
	var users []string
	if a.WorkspaceID != "" {
		ms, err := s.st.ListMemberships(ctx, store.MembershipFilter{Scope: domain.MemberOfWorkspace, ScopeID: a.WorkspaceID})
		if err != nil {
			s.log.Warn("ai spend notification", "err", err)
		}
		for _, m := range ms {
			if m.Role == string(domain.WorkspaceAdmin) {
				users = append(users, m.UserID)
			}
		}
	}
	what, raise := "This workspace", "ai.spend.monthly_tokens or ai.spend.monthly_usd"
	switch a.Kind {
	case "user":
		users = append(users, a.UserID)
		what, raise = "A person", "their limit in Settings → AI → Spend"
		if u, err := s.st.GetUser(ctx, a.UserID); err == nil {
			what = cmp.Or(u.Name, u.Email)
		}
	case "provider":
		what, raise = "Model provider "+a.Instance, "its monthly limit in Settings → AI → Spend"
	}
	used := ai.Money(a.Used.CostMicros)
	if a.Limit.USDMicros == 0 {
		used = fmt.Sprintf("%d tokens", a.Used.Tokens)
	}
	n := notify.Notification{Event: "ai.spend.threshold", Severity: notify.Warning, UserIDs: slices.Compact(users),
		Title: fmt.Sprintf("%s used %d%% of its monthly AI limit", what, a.Percent),
		Body:  fmt.Sprintf("%s has used %s this month (%s). Raise %s if that is expected; it resets on the 1st (UTC).", what, used, a.Month, raise),
		Link:  "/settings#ai.spend.monthly_usd", DedupKey: fmt.Sprintf("ai.spend:%s:%s:%s:%s:%t", a.Kind, a.WorkspaceID, a.UserID+a.Instance, a.Month, a.Reached),
		Fields: map[string]string{"Used": used, "Month": a.Month}}
	if a.WorkspaceID != "" {
		n.Link = "/settings?scope=workspace:" + a.WorkspaceID + "#ai.spend.monthly_usd"
	}
	if a.Reached {
		n.Event, n.Severity = "ai.spend.limit", notify.Critical
		n.Title = what + " reached its monthly AI limit"
		n.Body = fmt.Sprintf("%s has used %s this month (%s), so requests under this limit stop until the 1st (UTC). Raise %s to continue now.", what, used, a.Month, raise)
	}
	if err := s.p2.notify.Send(ctx, n); err != nil {
		s.log.Warn("ai spend notification not sent", "err", err)
	}
}

// aiSpendWorkspace resolves the workspace of a spend request.
func (s *Server) aiSpendWorkspace(ctx context.Context, p *auth.Principal, envID, projectID, workspaceID string) (string, config.Chain, error) {
	chain, ws, err := s.aiScopeAt(ctx, p, envID, projectID, workspaceID)
	if err != nil {
		return "", nil, err
	}
	if ws == "" {
		return "", nil, fmt.Errorf("%w: AI spend is per workspace: pass workspaceId (or a project or environment in one)", store.ErrInvalid)
	}
	return ws, chain, nil
}

func (s *Server) registerAISpend() {
	st := s.aiState()
	tags := []string{"AI"}
	type scopeIn struct {
		WorkspaceID   string `query:"workspaceId"`
		ProjectID     string `query:"projectId"`
		EnvironmentID string `query:"environmentId"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-ai-spend", Method: http.MethodGet, Path: "/v1/ai/spend", Tags: tags,
		Summary: "AI spend this month",
		Description: "A workspace's AI use this month in tokens and US dollars (micro-dollars) against its limits: the workspace's (ai.spend.monthly_*), yours and, for workspace admins, everyone's (ai.spend.user_monthly_* and overrides), and each provider's. " +
			"Costs use each provider's prices (GET /v1/ai/providers/{id}/budget); unpriced tokens count only towards token limits."},
		func(ctx context.Context, in *scopeIn) (*struct{ Body AISpend }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			ws, chain, err := s.aiSpendWorkspace(ctx, p, in.EnvironmentID, in.ProjectID, in.WorkspaceID)
			if err != nil {
				return nil, s.fail(err)
			}
			u, err := st.ai.Spend(ctx, ws)
			if err != nil {
				return nil, s.fail(err)
			}
			overrides, err := st.ai.UserLimits(ctx, ws)
			if err != nil {
				return nil, s.fail(err)
			}
			provUse, err := st.ai.ProviderSpend(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			budgets, err := st.ai.Budgets(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			month, resets := st.ai.Month()
			out := AISpend{Month: month, ResetsAt: resets, CanManageProviders: s.isAdmin(ctx, p),
				CanManageWorkspace: s.Authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindWorkspace, ID: ws}) == nil,
				OwnKeyCounts:       ai.SetOwnKeyCounts.Get(s.cfg, chain), NotifyPercent: ai.SetNotifyPercent.Get(s.cfg, chain),
				Workspace: AISpendLine{Used: u.Total(), Limit: ai.WorkspaceLimit(s.cfg, chain)}, Users: []AISpendUser{}, Providers: []AISpendProvider{}}
			def := ai.UserDefaultLimit(s.cfg, chain)
			line := func(id string) AISpendUser {
				r := AISpendUser{UserID: id, Limit: def}
				if uu := u.Users[id]; uu != nil {
					r.Used, r.Own = uu.Amount, uu.Own
				}
				if o, ok := overrides[id]; ok {
					r.Limit, r.Override = o, &o
				}
				return r
			}
			ids := []string{p.User.ID}
			if out.CanManageWorkspace {
				for id := range u.Users {
					ids = append(ids, id)
				}
				for id := range overrides {
					ids = append(ids, id)
				}
				slices.Sort(ids)
				ids = slices.Compact(ids)
			}
			people, err := s.st.GetUsers(ctx, ids) // one query for every name
			if err != nil {
				return nil, s.fail(err)
			}
			named := func(r AISpendUser) AISpendUser {
				if pu := people[r.UserID]; pu != nil {
					r.Name, r.Email = cmp.Or(pu.Name, pu.Email), pu.Email
				}
				return r
			}
			out.Me = named(line(p.User.ID))
			if out.CanManageWorkspace {
				for _, id := range ids {
					if r := line(id); r.Used.Tokens+r.Own.Tokens > 0 || r.Override != nil {
						out.Users = append(out.Users, named(r))
					}
				}
				slices.SortFunc(out.Users, func(a, b AISpendUser) int {
					return cmp.Or(cmp.Compare(b.Used.CostMicros+b.Own.CostMicros, a.Used.CostMicros+a.Own.CostMicros),
						cmp.Compare(b.Used.Tokens+b.Own.Tokens, a.Used.Tokens+a.Own.Tokens), strings.Compare(a.Name, b.Name))
				})
			}
			recs, err := s.st.ListComponentInstances(ctx, ai.Kind)
			if err != nil {
				return nil, s.fail(err)
			}
			for _, r := range recs {
				pv := AISpendProvider{ID: r.ID, Name: cmp.Or(r.Name, r.ID), Component: r.Component, Limit: budgets[r.ID].Limit}
				if pu := provUse[r.ID]; pu != nil {
					pv.Used = pu.Used
				}
				pv.Priced = len(budgets[r.ID].Prices) > 0 || pv.Used.CostMicros > 0 || pv.Used.Tokens == 0 || pv.Used.Unpriced < pv.Used.Tokens
				out.Providers = append(out.Providers, pv)
			}
			return &struct{ Body AISpend }{out}, nil
		})

	type userIn struct { // written out, also below: huma reads no parameters from an embedded unexported struct
		WorkspaceID   string `query:"workspaceId"`
		ProjectID     string `query:"projectId"`
		EnvironmentID string `query:"environmentId"`
		UserID        string `path:"userId"`
	}
	manageWS := func(ctx context.Context, in *userIn) (string, error) {
		p, err := me(ctx)
		if err != nil {
			return "", err
		}
		ws, _, err := s.aiSpendWorkspace(ctx, p, in.EnvironmentID, in.ProjectID, in.WorkspaceID)
		if err != nil {
			return "", err
		}
		if _, err := s.Authz.Workspace(ctx, p, authz.Manage, ws); err != nil {
			return "", err
		}
		return ws, nil
	}
	huma.Register(s.api, huma.Operation{OperationID: "set-ai-user-limit", Method: http.MethodPut, Path: "/v1/ai/spend/users/{userId}", Tags: tags,
		Summary: "Set a person's AI limit", Description: "Workspace admins: this person's monthly limit in the workspace, in tokens and/or US dollars (micro-dollars), instead of ai.spend.user_monthly_*. A zero field is no limit on it."},
		func(ctx context.Context, in *struct {
			WorkspaceID   string `query:"workspaceId"`
			ProjectID     string `query:"projectId"`
			EnvironmentID string `query:"environmentId"`
			UserID        string `path:"userId"`
			Body          ai.Limit
		}) (*struct{ Body ai.Limit }, error) {
			ws, err := manageWS(ctx, &userIn{WorkspaceID: in.WorkspaceID, ProjectID: in.ProjectID, EnvironmentID: in.EnvironmentID, UserID: in.UserID})
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := s.st.GetUser(ctx, in.UserID); err != nil {
				return nil, s.fail(err)
			}
			if err := st.ai.SetUserLimit(ctx, ws, in.UserID, &in.Body); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body ai.Limit }{in.Body}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "delete-ai-user-limit", Method: http.MethodDelete, Path: "/v1/ai/spend/users/{userId}", Tags: tags, DefaultStatus: http.StatusNoContent,
		Summary: "Remove a person's AI limit", Description: "Workspace admins: the workspace default (ai.spend.user_monthly_*) applies to them again."},
		func(ctx context.Context, in *userIn) (*struct{}, error) {
			ws, err := manageWS(ctx, in)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := st.ai.SetUserLimit(ctx, ws, in.UserID, nil); err != nil {
				return nil, s.fail(err)
			}
			return nil, nil
		})

	type provIn struct {
		ID string `path:"id"`
	}
	budget := func(ctx context.Context, id string) (*AIProviderBudget, error) {
		p, err := me(ctx)
		if err != nil {
			return nil, err
		}
		if !s.isAdmin(ctx, p) {
			return nil, fmt.Errorf("%w: only instance admins see and set provider limits and prices", authz.ErrForbidden)
		}
		rec, err := s.st.GetComponentInstance(ctx, id)
		if err != nil {
			return nil, err
		}
		if rec.Kind != ai.Kind {
			return nil, fmt.Errorf("%w: %s is not a model provider (ai/*)", store.ErrNotFound, id)
		}
		b, err := st.ai.Budget(ctx, id)
		if err != nil {
			return nil, err
		}
		out := &AIProviderBudget{Limit: b.Limit, Prices: []AIPriceRow{}}
		seen := map[string]bool{}
		row := func(model, name string) {
			if seen[model] {
				return
			}
			seen[model] = true
			r := AIPriceRow{Model: model, Name: name}
			pr, src := st.ai.PriceFor(rec.Component, rec.Config, b.Prices, model)
			if src != "none" {
				r.Price = &pr
			}
			if d, dsrc := st.ai.PriceFor(rec.Component, rec.Config, nil, model); dsrc != "none" {
				r.Default = &d
			}
			r.Source = src
			out.Prices = append(out.Prices, r)
		}
		if caps, err := st.ai.ProviderCaps(ctx, id, false, ""); err == nil {
			for _, m := range caps.Models {
				row(m.Id, m.DisplayName)
			}
		}
		models := make([]string, 0, len(b.Prices))
		for m := range b.Prices {
			models = append(models, m)
		}
		slices.Sort(models)
		for _, m := range models {
			row(m, "")
		}
		return out, nil
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-ai-provider-budget", Method: http.MethodGet, Path: "/v1/ai/providers/{id}/budget", Tags: tags,
		Summary: "A provider's AI limit and prices", Description: "Instance admins: the provider's monthly limit (all workspaces) and each model's price in micro-dollars per million tokens, with where it comes from (override, models.dev, built-in or none)."},
		func(ctx context.Context, in *provIn) (*struct{ Body AIProviderBudget }, error) {
			b, err := budget(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body AIProviderBudget }{*b}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "set-ai-provider-budget", Method: http.MethodPut, Path: "/v1/ai/providers/{id}/budget", Tags: tags,
		Summary: "Set a provider's AI limit and prices",
		Description: "Instance admins: the provider's monthly limit (tokens and/or micro-dollars; zero: none) and the whole map of price overrides per model id (any id, so custom and self-hosted models can be priced; {} removes them all). " +
			"Requests on people's own keys never count towards it."},
		func(ctx context.Context, in *struct {
			ID   string `path:"id"`
			Body ai.ProviderBudget
		}) (*struct{ Body AIProviderBudget }, error) {
			if _, err := budget(ctx, in.ID); err != nil { // checks access and the instance
				return nil, s.fail(err)
			}
			if err := st.ai.SetBudget(ctx, in.ID, in.Body); err != nil {
				return nil, s.fail(err)
			}
			b, err := budget(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body AIProviderBudget }{*b}, nil
		})
}

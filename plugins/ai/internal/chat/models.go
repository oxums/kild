package chat

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/lu2000luk/kild/plugins/ai/internal/kit"
)

// listed is one entry of GET {base}/models: OpenAI's shape ({id, created,
// owned_by}) plus what OpenRouter (context_length, top_provider, pricing,
// supported_parameters, reasoning) and vLLM (max_model_len) add.
type listed struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Created       int64  `json:"created"`
	OwnedBy       string `json:"owned_by"`
	ContextLength uint64 `json:"context_length"`
	MaxModelLen   uint64 `json:"max_model_len"`
	TopProvider   *struct {
		ContextLength       uint64 `json:"context_length"`
		MaxCompletionTokens uint64 `json:"max_completion_tokens"`
	} `json:"top_provider"`
	SupportedParameters []string `json:"supported_parameters"`
	Pricing             *struct {
		Prompt     string `json:"prompt"`
		Completion string `json:"completion"`
	} `json:"pricing"`
	Reasoning *struct {
		SupportedEfforts []string `json:"supported_efforts"`
	} `json:"reasoning"`
	Architecture *struct {
		InputModalities []string `json:"input_modalities"` // OpenRouter: text, image, file, audio, video
	} `json:"architecture"`
}

// inputs maps OpenRouter's input modalities onto models.dev's names ("file" is PDF input).
func inputs(modalities []string) []string {
	out := []string{}
	for _, m := range modalities {
		if m == "file" {
			m = "pdf"
		}
		if !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	return out
}

// list asks GET {base}/models and merges what the built-in list knows.
func (a *adapter) list(ctx context.Context, c *Config, key string) ([]kit.Model, error) {
	var res struct {
		Data []listed `json:"data"`
	}
	path := "/models"
	if a.spec.ListQuery != nil {
		path += a.spec.ListQuery(c)
	}
	if err := a.client(c, key).GetJSON(ctx, path, &res); err != nil {
		return nil, err
	}
	var hide *regexp.Regexp
	if c.HideModels != nil && *c.HideModels != "" {
		hide, _ = regexp.Compile(*c.HideModels) // checked in Configure
	}
	known := map[string]int{}
	for i, m := range a.spec.Builtin {
		known[m.ID] = i
	}
	type row struct {
		m       kit.Model
		rank    int
		created int64
	}
	var rows []row
	for _, l := range res.Data {
		if l.ID == "" || (hide != nil && hide.MatchString(l.ID)) {
			continue
		}
		if *c.ToolsOnly && l.SupportedParameters != nil && !slices.Contains(l.SupportedParameters, "tools") {
			continue
		}
		m := kit.Model{ID: l.ID, Name: l.Name, Context: max(l.ContextLength, l.MaxModelLen), Note: l.OwnedBy}
		if l.TopProvider != nil {
			m.Context = max(m.Context, l.TopProvider.ContextLength)
			m.MaxOut = l.TopProvider.MaxCompletionTokens
		}
		if l.SupportedParameters != nil { // OpenRouter says which models reason
			m.Effort = []string{}
			if slices.Contains(l.SupportedParameters, "reasoning") || slices.Contains(l.SupportedParameters, "reasoning_effort") {
				m.Effort = kit.Scale
				if l.Reasoning != nil && len(l.Reasoning.SupportedEfforts) > 0 {
					m.Effort = order(l.Reasoning.SupportedEfforts)
				}
			}
		}
		if l.Architecture != nil && l.Architecture.InputModalities != nil {
			m.Inputs = inputs(l.Architecture.InputModalities)
		}
		if l.Pricing != nil && *c.ShowPricing {
			m.Note = price(l.Pricing.Prompt, l.Pricing.Completion)
		}
		r := row{m: m, rank: len(a.spec.Builtin), created: l.Created}
		if i, ok := known[l.ID]; ok {
			b := a.spec.Builtin[i]
			r.rank = i
			r.m.Name = firstOf(r.m.Name, b.Name)
			r.m.Context = nz(r.m.Context, b.Context)
			r.m.MaxOut = nz(r.m.MaxOut, b.MaxOut)
			if r.m.Effort == nil {
				r.m.Effort = b.Effort
			}
			if r.m.Inputs == nil {
				r.m.Inputs = b.Inputs
			}
		}
		rows = append(rows, r)
	}
	slices.SortStableFunc(rows, func(x, y row) int {
		if x.rank != y.rank {
			return x.rank - y.rank
		}
		if x.created != y.created {
			return int(y.created - x.created) // newest first
		}
		return strings.Compare(x.m.ID, y.m.ID)
	})
	out := make([]kit.Model, len(rows))
	for i, r := range rows {
		out[i] = r.m
	}
	return out, nil
}

// order sorts effort levels lowest first (unknown ones last, as given).
func order(levels []string) []string {
	out := slices.Clone(levels)
	slices.SortStableFunc(out, func(x, y string) int {
		i, j := slices.Index(kit.Scale, x), slices.Index(kit.Scale, y)
		if i < 0 {
			i = len(kit.Scale)
		}
		if j < 0 {
			j = len(kit.Scale)
		}
		return i - j
	})
	return out
}

// price writes per-token USD prices as "$3/M in · $15/M out" (or "free").
func price(prompt, completion string) string {
	p, err1 := strconv.ParseFloat(prompt, 64)
	o, err2 := strconv.ParseFloat(completion, 64)
	if err1 != nil || err2 != nil || p < 0 || o < 0 {
		return ""
	}
	if p == 0 && o == 0 {
		return "free"
	}
	f := func(v float64) string {
		return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.3f", v*1e6), "0"), ".")
	}
	return "$" + f(p) + "/M in · $" + f(o) + "/M out"
}

func firstOf(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func nz(a, b uint64) uint64 {
	if a != 0 {
		return a
	}
	return b
}

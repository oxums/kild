package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
)

// CompatID is the removed ai/openai-compat component (D110): its stored
// instances become ai/openai instances through FromCompat when Kild starts.
const CompatID = "ai/openai-compat"

// FromCompat turns an ai/openai-compat config into an ai/openai one:
// Chat Completions, and the old component's defaults written out wherever
// the config left them unset (they differ from ai/openai's), except that
// models are now listed live, with the configured ones (or the default one)
// as the fallback when listing fails (the owner, 2026-12-17). Every other
// key, the sealed apiKey included, is kept as is.
func FromCompat(cfg json.RawMessage) (json.RawMessage, error) {
	m := map[string]json.RawMessage{}
	if len(cfg) > 0 && string(cfg) != "null" {
		if err := json.Unmarshal(cfg, &m); err != nil {
			return nil, fmt.Errorf("read the ai/openai-compat config: %w", err)
		}
	}
	m["api"] = json.RawMessage(`"chat-completions"`)
	old := map[string]string{
		"baseUrl":         `"http://localhost:11434/v1"`,
		"defaultModel":    `""`,
		"listModels":      `true`,
		"modelsFallback":  `true`, // the configured models (or the default one) stand in when the server can't list
		"maxTokens":       `16000`,
		"maxTokensField":  `"max_tokens"`,
		"reasoningEffort": `false`,
		"effortLevels":    `["low","medium","high"]`,
		"maxRetries":      `0`,
	}
	for k, v := range old {
		if _, ok := m[k]; !ok {
			m[k] = json.RawMessage(v)
		}
	}
	// ai/openai falls back to its GPT list when Models is empty; ai/openai-compat offered just the default model.
	var models []json.RawMessage
	_ = json.Unmarshal(m["models"], &models)
	var def string
	_ = json.Unmarshal(m["defaultModel"], &def)
	if len(models) == 0 && def != "" {
		b, _ := json.Marshal([]map[string]string{{"id": def}})
		m["models"] = b
	}
	return json.Marshal(m)
}

// Migrate upgrades stored ai/openai configs. Version 2: instances turned
// from ai/openai-compat before FromCompat listed models (they kept listing
// off and pinned the default model) list live now, with their models as the
// fallback. They are known by what FromCompat wrote: the old component had
// none of these keys, a native ai/openai instance would not hold all of them.
func Migrate(_ context.Context, from uint32, cfg json.RawMessage) (json.RawMessage, []string, error) {
	if from >= 2 || len(cfg) == 0 || string(cfg) == "null" {
		return cfg, nil, nil
	}
	var c struct {
		API            string   `json:"api"`
		ListModels     *bool    `json:"listModels"`
		MaxTokensField string   `json:"maxTokensField"`
		EffortLevels   []string `json:"effortLevels"`
		MaxRetries     *int     `json:"maxRetries"`
	}
	if err := json.Unmarshal(cfg, &c); err != nil {
		return nil, nil, fmt.Errorf("read the ai/openai config: %w", err)
	}
	migrated := c.API == "chat-completions" && c.ListModels != nil && !*c.ListModels && c.MaxTokensField == "max_tokens" &&
		slices.Equal(c.EffortLevels, []string{"low", "medium", "high"}) && c.MaxRetries != nil && *c.MaxRetries == 0
	if !migrated {
		return cfg, nil, nil
	}
	m := map[string]json.RawMessage{}
	if err := json.Unmarshal(cfg, &m); err != nil {
		return nil, nil, fmt.Errorf("read the ai/openai config: %w", err)
	}
	m["listModels"], m["modelsFallback"] = json.RawMessage(`true`), json.RawMessage(`true`)
	out, err := json.Marshal(m)
	if err != nil {
		return nil, nil, err
	}
	return out, []string{"Turned from ai/openai-compat: models are now listed live from the server, with the configured models as the fallback when listing fails (turn List models live off to go back)."}, nil
}

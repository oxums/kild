package openai

import (
	"encoding/json"
	"fmt"
)

// CompatID is the removed ai/openai-compat component (D110): its stored
// instances become ai/openai instances through FromCompat when Kild starts.
const CompatID = "ai/openai-compat"

// FromCompat turns an ai/openai-compat config into an ai/openai one that
// behaves the same: Chat Completions, and the old component's defaults
// written out wherever the config left them unset (they differ from
// ai/openai's). Every other key, the sealed apiKey included, is kept as is.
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
		"listModels":      `false`, // it never listed: the configured models (or the default one) stay what is offered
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
	// ai/openai offers its GPT list when Models is empty; ai/openai-compat offered just the default model.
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

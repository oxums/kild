package chat

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// cacheParams adds OpenAI's prompt caching parameters to a request body
// (developers.openai.com/api/docs/guides/prompt-caching): prompt_cache_key is
// a hash of the system prompt and the tools, so requests that share that
// prefix are routed to the same cache; prompt_cache_retention when set.
func (a *adapter) cacheParams(c *Config, system string, body map[string]any) {
	if !a.spec.CacheKey {
		return
	}
	if *c.PromptCacheKey {
		tools, _ := json.Marshal(body["tools"])
		h := sha256.Sum256(append([]byte(system+"\x00"), tools...))
		body["prompt_cache_key"] = "kild-" + hex.EncodeToString(h[:8])
	}
	if c.PromptCacheRetention != "" {
		body["prompt_cache_retention"] = c.PromptCacheRetention
	}
}

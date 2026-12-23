//go:build !usercli

package main

// Model providers (D105, D110): ai/openai (Responses API, or any
// OpenAI-compatible server through Chat Completions), ai/openrouter,
// ai/anthropic (Messages API) and ai/gemini (Gemini API). Each registers
// itself in init. ai/fake is in conformance_builtin.go with the other fakes.
import (
	_ "github.com/lu2000luk/kild/plugins/ai/anthropic"
	_ "github.com/lu2000luk/kild/plugins/ai/gemini"
	_ "github.com/lu2000luk/kild/plugins/ai/openai"
	_ "github.com/lu2000luk/kild/plugins/ai/openrouter"
)

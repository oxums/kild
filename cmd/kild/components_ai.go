package main

// P3 model providers (D99): ai/anthropic (Claude through the Messages API)
// and ai/openai-compat (any Chat Completions endpoint). ai/fake is in
// conformance.go with the other fakes.
import (
	_ "github.com/lu2000luk/kild/plugins/ai/anthropic"
	_ "github.com/lu2000luk/kild/plugins/ai/openaicompat"
)

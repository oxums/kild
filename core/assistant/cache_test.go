package assistant_test

import (
	"bytes"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/assistant"
	"github.com/lu2000luk/kild/core/config"
)

func det(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Prompt caching (D161): providers cache a request's prefix (tools, then
// system, then the conversation), so the tools and the system prompt with
// the notes must be byte-identical on every turn, each request's messages
// must start with the previous request's messages unchanged, and what varies
// per message (date, page, selection) must sit in the newest user message,
// after the stable breakpoints, never in the system prompt.
func TestPromptCachePrefixIsStable(t *testing.T) {
	s, p, cfg, ctx := setup(t)
	if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, "assistant.memory.project", "staging runs in eu-west", ""); err != nil {
		t.Fatal(err)
	}
	send := func(text, conv, page string) *assistant.Conversation {
		t.Helper()
		var ev []ai.LoopEvent
		c := chat(text, conv, &ev)
		c.ProjectID = "prj_1"
		c.Context = map[string]string{"today": "2026-12-19", "page": page}
		got, err := s.Send(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	c := send("deploy a mastodon instance", "", "page-one-x7")
	send("now on the logs page", c.ID, "logs of api")

	p.mu.Lock()
	reqs := p.full
	p.mu.Unlock()
	if len(reqs) != 3 {
		t.Fatalf("%d requests", len(reqs))
	}
	for i, r := range reqs {
		if r.System != reqs[0].System {
			t.Fatalf("request %d: the system prompt changed", i)
		}
		if len(r.Tools) != len(reqs[0].Tools) {
			t.Fatalf("request %d: %d tools, want %d", i, len(r.Tools), len(reqs[0].Tools))
		}
		for j, tl := range r.Tools {
			if !bytes.Equal(det(t, tl), det(t, reqs[0].Tools[j])) {
				t.Fatalf("request %d: tool %d (%s) changed", i, j, tl.Name)
			}
		}
		if i == 0 {
			continue
		}
		prev := reqs[i-1].Messages
		for j := range prev {
			if !bytes.Equal(det(t, r.Messages[j]), det(t, prev[j])) {
				t.Fatalf("request %d: message %d differs from the previous request, which breaks the cached conversation", i, j)
			}
		}
	}
	sys := reqs[0].System
	if !strings.Contains(sys, "staging runs in eu-west") {
		t.Fatal("project notes belong in the cached system prompt")
	}
	for _, volatile := range []string{"2026-12-19", "logs of api", "page-one-x7"} {
		if strings.Contains(sys, volatile) {
			t.Fatalf("%q is in the system prompt: it would break the cache every day or page", volatile)
		}
	}
	last := reqs[2].Messages[len(reqs[2].Messages)-1]
	if last.Role != "user" || !strings.Contains(last.Content[0].Text, "page: logs of api") || !strings.Contains(last.Content[0].Text, "today: 2026-12-19") {
		t.Fatalf("the newest user message carries the volatile context: %v", last)
	}
	names := []string{}
	for _, tl := range reqs[0].Tools {
		names = append(names, tl.Name)
	}
	if strings.Join(names, ",") != "list-templates,"+assistant.RememberTool {
		t.Fatalf("tools in a stable order, remember last: %v", names)
	}
}

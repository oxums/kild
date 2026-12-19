package kit

// The provider's own web search, the same way for every provider: each search
// is a BLOCK_TYPE_SERVER_TOOL_USE block named "web_search" with input
// {"query": "..."} and a BLOCK_TYPE_SERVER_TOOL_RESULT block whose text is
// {"query": "...", "sources": [{"title": "...", "url": "..."}]}. Citations go
// into the answer as Markdown links: a text block's cited sources, once each,
// right after that block as " ([title](url), [title](url))". Anthropic writes
// one text block per cited span, so there the links follow the span; the
// other providers answer in one block, so there they close the answer.

import (
	"encoding/json"
	"net/url"
	"strings"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
)

// WebSearchTool is the name server tool blocks of a web search carry.
const WebSearchTool = "web_search"

// Link is one web source.
type Link struct {
	Title string `json:"title"`
	URL   string `json:"url"`
}

// Searching says whether a request asks for the provider's web search.
func Searching(ws *aiv1.WebSearch) bool { return ws.GetEnabled() }

// SearchUse is the block of one search the provider ran.
func SearchUse(id, query string) *aiv1.Block {
	in, _ := json.Marshal(map[string]string{"query": query})
	return &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_SERVER_TOOL_USE, Id: id, Name: WebSearchTool, Input: in}
}

// SearchResult is what that search found; failure, when set, is why it failed.
func SearchResult(id, query string, links []Link, failure string) *aiv1.Block {
	if links == nil {
		links = []Link{}
	}
	text, _ := json.Marshal(struct {
		Query   string `json:"query"`
		Sources []Link `json:"sources"`
		Error   string `json:"error,omitempty"`
	}{query, Dedup(links), failure})
	return &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_SERVER_TOOL_RESULT, ToolUseId: id, Name: WebSearchTool, Text: string(text), IsError: failure != ""}
}

// Dedup keeps the first link of each URL (and drops ones without a URL); a
// link without a title gets its host.
func Dedup(in []Link) []Link {
	seen := map[string]bool{}
	out := make([]Link, 0, len(in))
	for _, l := range in {
		if l.URL == "" || seen[l.URL] {
			continue
		}
		seen[l.URL] = true
		if l.Title == "" {
			l.Title = l.URL
			if u, err := url.Parse(l.URL); err == nil && u.Host != "" {
				l.Title = strings.TrimPrefix(u.Host, "www.")
			}
		}
		out = append(out, l)
	}
	return out
}

var (
	titleEsc = strings.NewReplacer(`\`, `\\`, "[", `\[`, "]", `\]`, "\n", " ", "\r", " ")
	urlEsc   = strings.NewReplacer("(", "%28", ")", "%29", " ", "%20", "<", "%3C", ">", "%3E")
)

// Cite renders citations as " ([title](url), …)", once per URL; "" for none.
func Cite(links []Link) string {
	links = Dedup(links)
	if len(links) == 0 {
		return ""
	}
	parts := make([]string, len(links))
	for i, l := range links {
		parts[i] = "[" + titleEsc.Replace(l.Title) + "](" + urlEsc.Replace(l.URL) + ")"
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

// CanSearch says whether model can use the provider's web search on s.
func (c *Catalog) CanSearch(s Source, model string) bool {
	if s.WebSearch == nil {
		return false
	}
	m, ok := c.Lookup(s, model)
	if !ok {
		m = Model{ID: model}
	}
	return s.WebSearch(m)
}

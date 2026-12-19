package api

// Documentation search (core/docs over the embedded site pages, site.Docs):
// the assistant and MCP clients look answers up here and cite the page link.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/config"
	docsearch "github.com/lu2000luk/kild/core/docs"
	"github.com/lu2000luk/kild/site"
)

var (
	setDocsBaseURL = config.NewString("docs.base_url", "https://github.com/oxums/kild/blob/master/site/src/content/docs/",
		config.Desc("Documentation links", "Where links to documentation pages found by docs search point (the assistant and MCP clients cite them). "+
			"An address containing /blob/ is a source browser such as GitHub: the page's file path is added to it (guides/github-app.mdx). "+
			"Any other address is a published docs site: the page's address is added with a trailing slash (guides/github-app/). Empty leaves links out."),
		config.IsAdvanced())
	setDocsMaxResults = config.NewInt("docs.search.max_results", 8,
		config.Desc("Docs search results", "Most pages one documentation search returns; a request's limit can only lower it."), config.Range(1, 50))
	setDocsPageMax = config.NewInt("docs.page.max_bytes", 48<<10,
		config.Desc("Docs page size", "Most text one documentation page read returns. A longer page is cut at a line, with a note giving the offset that reads on."),
		config.UnitOf("bytes"), config.Range(1<<10, 1<<20), config.IsAdvanced())
)

var docsIndex = docsearch.New(site.Docs)

// DocsHit is one page a documentation search found.
type DocsHit struct {
	Path    string  `json:"path" doc:"The page's file in the docs site, such as guides/github-app.mdx. Pass it to GET /v1/docs/page."`
	Title   string  `json:"title"`
	Section string  `json:"section" doc:"The heading the snippet is under; empty before the page's first heading."`
	URL     string  `json:"url" doc:"Where the page is read (docs.base_url). Cite it when answering from the page."`
	Snippet string  `json:"snippet" doc:"The line that matches the query best."`
	Score   float64 `json:"score" doc:"Relevance (BM25); higher is better."`
}

// DocsSearchResult is the result of a documentation search, best match first.
type DocsSearchResult struct {
	Items []DocsHit `json:"items" nullable:"false"`
}

// DocsPage is a documentation page, or a window of its lines.
type DocsPage struct {
	Path        string `json:"path"`
	Title       string `json:"title"`
	Description string `json:"description"`
	URL         string `json:"url" doc:"Where the page is read (docs.base_url). Cite it when answering from the page."`
	Text        string `json:"text" doc:"The page as markdown, without its frontmatter and site components (their text stays). A cut window ends with a note on how to read on."`
	TotalLines  int    `json:"totalLines" doc:"Lines in the whole page."`
	NextOffset  int    `json:"nextOffset" doc:"The offset that reads the next part; 0 when text reaches the end of the page."`
}

func (s *Server) registerDocs() {
	type searchIn struct {
		Q     string `query:"q" required:"true" maxLength:"500" doc:"Words to look for, such as \"github app webhook\"."`
		Limit int    `query:"limit" minimum:"0" doc:"Most pages to return; 0 or more than docs.search.max_results means docs.search.max_results."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "search-docs", Method: http.MethodGet, Path: "/v1/docs/search", Tags: []string{"Docs"},
		Summary: "Search the documentation",
		Description: "Searches Kild's documentation (guides, concepts, the settings, API and component references) and returns the best " +
			"matching pages, each with its link, the section and a snippet. Read a whole page with GET /v1/docs/page. " +
			"When answering from a page, cite its url."},
		func(ctx context.Context, in *searchIn) (*struct{ Body DocsSearchResult }, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			if strings.TrimSpace(in.Q) == "" {
				return nil, problem(http.StatusUnprocessableEntity, "invalid", "Empty search",
					"The search has no words, so nothing can match. Pass what you are looking for in q, such as q=custom domain.")
			}
			limit := setDocsMaxResults.Get(s.cfg, config.Instance)
			if in.Limit > 0 && in.Limit < limit {
				limit = in.Limit
			}
			hits, err := docsIndex.Search(in.Q, limit)
			if err != nil {
				return nil, s.fail(fmt.Errorf("docs index: %w", err))
			}
			base := setDocsBaseURL.Get(s.cfg, config.Instance)
			out := &struct{ Body DocsSearchResult }{DocsSearchResult{Items: make([]DocsHit, len(hits))}}
			for i, h := range hits {
				out.Body.Items[i] = DocsHit{Path: h.Path, Title: h.Title, Section: h.Section, URL: docsearch.Link(base, h.Path), Snippet: h.Snippet, Score: h.Score}
			}
			return out, nil
		})

	type pageIn struct {
		Path   string `query:"path" required:"true" maxLength:"500" doc:"The page: its file (guides/github-app.mdx), or its address on the docs site (guides/github-app/)."`
		Offset int    `query:"offset" minimum:"0" doc:"Lines to skip, to read a long page in parts: the nextOffset of the previous read."`
		Limit  int    `query:"limit" minimum:"0" doc:"Most lines to return; 0 reads to the end, up to docs.page.max_bytes."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-docs-page", Method: http.MethodGet, Path: "/v1/docs/page", Tags: []string{"Docs"},
		Summary: "Read a documentation page",
		Description: "Returns one page of Kild's documentation as markdown, found with GET /v1/docs/search. A long page comes in parts: " +
			"when nextOffset is not 0, read on with offset=nextOffset. When answering from the page, cite its url."},
		func(ctx context.Context, in *pageIn) (*struct{ Body DocsPage }, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			pg, err := docsIndex.Page(in.Path, in.Offset, in.Limit, setDocsPageMax.Get(s.cfg, config.Instance))
			switch {
			case errors.Is(err, docsearch.ErrNotFound):
				return nil, problem(http.StatusNotFound, "not_found", "No such docs page",
					fmt.Sprintf("There is no documentation page at %q. Find the page with GET /v1/docs/search (search-docs) and pass the path of a result, such as guides/github-app.mdx.", in.Path))
			case errors.Is(err, docsearch.ErrPastEnd):
				return nil, problem(http.StatusUnprocessableEntity, "invalid", "Offset past the end",
					fmt.Sprintf("Nothing to read at that offset (%v). Read from offset=0, or from the nextOffset the previous read returned.", err))
			case err != nil:
				return nil, s.fail(fmt.Errorf("docs index: %w", err))
			}
			return &struct{ Body DocsPage }{DocsPage{Path: pg.Path, Title: pg.Title, Description: pg.Description,
				URL: docsearch.Link(setDocsBaseURL.Get(s.cfg, config.Instance), pg.Path), Text: pg.Text, TotalLines: pg.TotalLines, NextOffset: pg.NextOffset}}, nil
		})
}

package docs

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/lu2000luk/kild/site"
)

func testIndex() *Index {
	return New(fstest.MapFS{
		"index.mdx": {Data: []byte("---\ntitle: Welcome\ndescription: Start here.\n---\n\nKild runs your apps.\n")},
		"guides/github-app.mdx": {Data: []byte("---\ntitle: Connect GitHub\ndescription: \"Create the App.\"\n---\n\n" +
			"import { Aside, LinkCard } from '@astrojs/starlight/components';\n\n" +
			"Kild deploys private repositories through one App.\n\n## Webhooks\n\n" +
			"GitHub delivers pushes to the webhook address, which must be reachable from the internet.\n\n" +
			"<Aside type=\"tip\" title=\"Tunnels\">\nA tunnel name works for the webhook too.\n</Aside>\n\n" +
			"<LinkCard title=\"Settings\" description=\"Every setting.\" href=\"/reference/settings/\" />\n\n" +
			"```mdx\n<Aside>kept in code</Aside>\nimport x from 'y'\n```\n")},
		"guides/domains.md": {Data: []byte("---\ntitle: Custom domains\n---\n\nPoint a domain at a service. Webhook mention once.\n")},
		"reference/webhooks-misc.md": {Data: []byte("---\ntitle: Misc\n---\n\nwebhook webhook webhook webhook in a long body about many other things " +
			strings.Repeat("filler words ", 40) + "\n")},
		"reference/notes.txt": {Data: []byte("not a page")},
	})
}

func TestSearchRanking(t *testing.T) {
	ix := testIndex()
	hits, err := ix.Search("private repositories", 5)
	if err != nil || len(hits) == 0 || hits[0].Path != "guides/github-app.mdx" {
		t.Fatalf("distinctive term: %+v %v", hits, err)
	}
	if hits, _ := ix.Search("custom domains", 5); len(hits) == 0 || hits[0].Path != "guides/domains.md" {
		t.Fatalf("title boost: %+v", hits)
	}
	if hits, _ := ix.Search("nothingmatches", 5); len(hits) != 0 {
		t.Fatalf("no match: %+v", hits)
	}
	if hits, _ := ix.Search("webhook", 1); len(hits) != 1 {
		t.Fatalf("limit: %+v", hits)
	}
}

func TestSnippet(t *testing.T) {
	hits, _ := testIndex().Search("webhook internet", 5)
	if len(hits) == 0 || hits[0].Path != "guides/github-app.mdx" {
		t.Fatalf("%+v", hits)
	}
	if hits[0].Section != "Webhooks" || !strings.Contains(hits[0].Snippet, "reachable from the internet") {
		t.Fatalf("snippet: %+v", hits[0])
	}
}

func TestMDXCleaning(t *testing.T) {
	pg, err := testIndex().Page("guides/github-app.mdx", 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if pg.Title != "Connect GitHub" || pg.Description != "Create the App." {
		t.Fatalf("frontmatter: %+v", pg)
	}
	for _, gone := range []string{"import { Aside", "<Aside type", "</Aside>\n\n", "<LinkCard"} {
		if strings.Contains(pg.Text, gone) {
			t.Errorf("text still has %q:\n%s", gone, pg.Text)
		}
	}
	for _, kept := range []string{"**Tunnels**", "A tunnel name works", "[Settings](/reference/settings/): Every setting.", "<Aside>kept in code</Aside>", "import x from 'y'"} {
		if !strings.Contains(pg.Text, kept) {
			t.Errorf("text lost %q:\n%s", kept, pg.Text)
		}
	}
}

func TestPageWindow(t *testing.T) {
	ix := testIndex()
	for _, p := range []string{"guides/github-app", "/guides/github-app/", "Guides/GitHub-App.mdx"} {
		if _, err := ix.Page(p, 0, 0, 0); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	if pg, err := ix.Page("/", 0, 0, 0); err != nil || pg.Path != "index.mdx" {
		t.Errorf("index: %+v %v", pg, err)
	}
	if _, err := ix.Page("nope", 0, 0, 0); err != ErrNotFound {
		t.Errorf("missing: %v", err)
	}
	pg, _ := ix.Page("guides/github-app.mdx", 2, 3, 0)
	if pg.NextOffset != 5 || !strings.HasPrefix(pg.Text, "## Webhooks\n") || !strings.Contains(pg.Text, "offset=5") {
		t.Fatalf("window: %+v", pg)
	}
	pg, _ = ix.Page("guides/github-app.mdx", 0, 0, 60)
	if pg.NextOffset == 0 || pg.NextOffset >= pg.TotalLines {
		t.Fatalf("byte cap: %+v", pg)
	}
	if _, err := ix.Page("guides/github-app.mdx", pg.TotalLines, 0, 0); err == nil {
		t.Fatal("past end: no error")
	}
}

func TestLink(t *testing.T) {
	gh := "https://github.com/oxums/kild/blob/master/site/src/content/docs/"
	for _, c := range [][3]string{
		{gh, "guides/github-app.mdx", gh + "guides/github-app.mdx"},
		{"https://docs.example.com", "guides/github-app.mdx", "https://docs.example.com/guides/github-app/"},
		{"https://docs.example.com/", "guides/index.md", "https://docs.example.com/guides/"},
		{"https://docs.example.com/", "index.mdx", "https://docs.example.com/"},
		{"", "index.mdx", ""},
	} {
		if got := Link(c[0], c[1]); got != c[2] {
			t.Errorf("Link(%q, %q) = %q, want %q", c[0], c[1], got, c[2])
		}
	}
}

func TestEmbeddedSite(t *testing.T) {
	ix := New(site.Docs)
	if n, err := ix.Len(); err != nil || n <= 100 {
		t.Fatalf("embedded site: %d pages, %v", n, err)
	}
	if hits, err := ix.Search("github app webhook", 3); err != nil || len(hits) == 0 {
		t.Fatalf("search the site: %+v %v", hits, err)
	}
}

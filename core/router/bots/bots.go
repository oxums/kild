// Package bots holds Kild's versioned preset lists of user agents (D38):
// AI crawlers, search engines, SEO tools, vulnerability scanners, social
// media embeds, uptime monitors and HTTP libraries. The router's Firewall
// presets turn a list into one ordinary router rule (a user_agent regex
// condition), so there is still one mechanism; analytics' counting filters
// (wave 2) read the same lists. Matching is by substring, case-insensitive,
// as Cloudflare's and Vercel's bot rules match user agents; a client can
// lie about its user agent, so these lists stop honest bots and lazy
// scanners, not attackers.
//
// shortcut: user agents only. Published address ranges (Googlebot's,
// Bingbot's JSON lists) change weekly; add them with a refresh job when
// analytics needs verified bots.
package bots

import (
	"regexp"
	"strings"

	"github.com/lu2000luk/kild/core/router"
)

// Version names this bundle of lists; a preset rule records it in its name.
const Version = "2026-12"

// List is one preset list.
type List struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	UserAgents  []string `json:"userAgents" doc:"Substrings matched case-insensitively."`
	Block       bool     `json:"block" doc:"A sensible list to block; the others are mostly for analytics' filters."`
	Version     string   `json:"version,omitempty" doc:"Set on entries of History only: the bundle version this list had."`
}

// Lists are the bundled lists.
var Lists = []List{
	{ID: "ai-crawlers", Name: "AI crawlers", Block: true,
		Description: "Crawlers that collect pages to train or ground AI models.",
		UserAgents: []string{"GPTBot", "ChatGPT-User", "OAI-SearchBot", "ClaudeBot", "Claude-Web", "anthropic-ai", "CCBot", "Google-Extended",
			"PerplexityBot", "Bytespider", "Amazonbot", "Applebot-Extended", "meta-externalagent", "cohere-ai", "Diffbot", "Omgilibot", "YouBot",
			"Claude-User", "Claude-SearchBot", "Perplexity-User", "MistralAI-User"}},
	{ID: "scanners", Name: "Vulnerability scanners", Block: true,
		Description: "Tools that probe for known holes. Honest ones say who they are; this stops those and the lazy rest.",
		UserAgents: []string{"sqlmap", "nikto", "Nmap Scripting Engine", "masscan", "zgrab", "Nuclei", "WPScan", "DirBuster", "gobuster",
			"Fuzz Faster U Fool", "Acunetix", "Netsparker", "Nessus", "OpenVAS"}},
	{ID: "seo-tools", Name: "SEO tools", Block: true,
		Description: "Crawlers of SEO and backlink services.",
		UserAgents:  []string{"AhrefsBot", "SemrushBot", "MJ12bot", "DotBot", "rogerbot", "BLEXBot", "DataForSeoBot", "serpstatbot", "Barkrowler", "Screaming Frog"}},
	{ID: "search-engines", Name: "Search engines",
		Description: "Search engine crawlers. Blocking them takes the site out of search results.",
		UserAgents:  []string{"Googlebot", "bingbot", "DuckDuckBot", "YandexBot", "Baiduspider", "Applebot", "Slurp", "Qwantbot", "SeznamBot", "Sogou", "Yeti/"}},
	{ID: "social", Name: "Social media embeds",
		Description: "Fetchers that build link previews in chats and feeds.",
		UserAgents:  []string{"facebookexternalhit", "Twitterbot", "LinkedInBot", "Slackbot", "Discordbot", "TelegramBot", "WhatsApp", "Pinterestbot", "redditbot", "Mastodon", "Embedly", "Iframely"}},
	{ID: "uptime", Name: "Uptime monitors",
		Description: "Services that check whether the site is up.",
		UserAgents:  []string{"UptimeRobot", "Pingdom", "StatusCake", "Better Stack", "BetterUptime", "Site24x7", "Datadog/Synthetics", "Checkly"}},
	{ID: "libraries", Name: "HTTP libraries",
		Description: "Programs rather than browsers. Blocking them also blocks API clients and webhooks that use them.",
		UserAgents:  []string{"curl/", "Wget/", "python-requests", "Go-http-client", "axios/", "node-fetch", "okhttp", "Java/", "libwww-perl", "aiohttp", "python-httpx",
			"Python-urllib", "undici", "PostmanRuntime", "insomnia", "HTTPie"}},
	{ID: "headless", Name: "Headless browsers",
		Description: "Browsers driven by a program (tests, scrapers, screenshot services) that keep their default user agent.",
		UserAgents:  []string{"HeadlessChrome", "PhantomJS", "Puppeteer", "Playwright", "SlimerJS"}},
	{ID: "feeds", Name: "Feed readers",
		Description: "Services that fetch RSS and Atom feeds for their readers.",
		UserAgents:  []string{"Feedly", "Inoreader", "NewsBlur", "Feedbin", "FreshRSS", "Tiny Tiny RSS", "Miniflux", "Feedfetcher", "FeedBurner", "NetNewsWire", "theoldreader"}},
}

// History holds earlier versions of lists that changed, newest first, so a
// counting filter that recorded a version (analytics, D38) keeps matching
// what it agreed to and can show what an update adds and removes. When a
// list changes in a release: copy its old entry here with the old Version,
// then bump Version.
var History []List

// At is the list id as it was at version ("" or Version: today's). ok is
// false when the list is unknown; current is false when an older version
// was found in History. A version neither current nor in History answers
// today's list.
func At(id, version string) (l List, current, ok bool) {
	cur, ok := Get(id)
	if !ok || version == "" || version == Version {
		return cur, true, ok
	}
	for _, h := range History {
		if h.ID == id && h.Version == version {
			return h, false, true
		}
	}
	return cur, true, true
}

// Get finds a list.
func Get(id string) (List, bool) {
	for _, l := range Lists {
		if l.ID == id {
			return l, true
		}
	}
	return List{}, false
}

// Pattern is the list as one case-insensitive RE2 expression.
func (l List) Pattern() string {
	q := make([]string, len(l.UserAgents))
	for i, ua := range l.UserAgents {
		q[i] = regexp.QuoteMeta(ua)
	}
	return "(?i)(" + strings.Join(q, "|") + ")"
}

// Matches reports whether a user agent is on the list.
func (l List) Matches(ua string) bool {
	return regexp.MustCompile(l.Pattern()).MatchString(ua)
}

// Rule is the router rule that blocks the list: an ordinary rule the
// editor shows and the person may change.
func (l List) Rule() router.Rule {
	return router.Rule{ID: "kild-block-" + l.ID, Name: "Block " + strings.ToLower(l.Name) + " (list " + Version + ")",
		When: &router.Cond{Field: "user_agent", Op: "regex", Value: l.Pattern()}, Then: router.Action{Type: "block", Status: 403}}
}

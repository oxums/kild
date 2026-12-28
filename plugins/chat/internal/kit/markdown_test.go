package kit

import (
	"strings"
	"testing"
	"unicode/utf8"
)

var (
	testDiscord = Format{Escape: strings.NewReplacer(`\`, `\\`, "*", `\*`, "[", `\[`, "]", `\]`, "`", "\\`", "<", `\<`).Replace, Bold: "**", Italic: "*", Strike: "~~", Bullet: "- "}
	testEntity  = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace
	testSlack   = Format{Escape: testEntity, EscapeCode: testEntity, Bold: "*", Italic: "_", Strike: "~", Bullet: "• "}
)

func TestMarkdown(t *testing.T) {
	for _, c := range []struct{ name, in, discord, slack string }{
		{"a real answer", "**Running**\n- **octopus:** `prometheus` (https://test-sh8r.x.dev/)\n- **kalm / `kalm/server`:** no", "**Running**\n- **octopus:** `prometheus` (https://test-sh8r.x.dev/)\n- **kalm / `kalm/server`:** no", "*Running*\n• *octopus:* `prometheus` (https://test-sh8r.x.dev/)\n• *kalm / `kalm/server`:* no"},
		{"styles", "*a* _b_ ***c*** ~~d~~ **a *b***", "*a* *b* ***c*** ~~d~~ **a *b***", "_a_ _b_ *_c_* ~d~ *a _b_*"},
		{"heading and rule", "## The **plan**\n---\nx", "**The plan**\nx", "*The plan*\nx"},
		{"lists", "1. a\n   * b\n> c", "1. a\n   - b\n> c", "1. a\n   • b\n> c"},
		{"names are no style", "MY_LONG_NAME 2 * 3 * 4 snake_case_", `MY_LONG_NAME 2 \* 3 \* 4 snake_case_`, "MY_LONG_NAME 2 * 3 * 4 snake_case_"},
		{"open marks are text", "**a `b [c", "\\*\\*a \\`b \\[c", "**a `b [c"},
		{"a link shows where it goes", "[Kild](https://evil.example/a_b) [docs](/guides) <https://a.b>", "Kild (https://evil.example/a_b) docs https://a.b", "Kild (https://evil.example/a_b) docs https://a.b"},
		{"no link inside an address", "https://a.b](https://evil.example)", `https://a.b\](https://evil.example)`, "https://a.b](https://evil.example)"},
		{"a reference is no link", "[Kild][1]\n[1]: https://evil.example", "\\[Kild\\]\\[1\\]\n\\[1\\]: https://evil.example", "[Kild][1]\n[1]: https://evil.example"},
		{"nobody is mentioned", "<!channel> <@U1>", `\<!channel> \<@U1>`, "&lt;!channel&gt; &lt;@U1&gt;"},
		{"code keeps its characters", "`a*b<c`\n```sh\nx ** <y>\n```", "`a*b<c`\n```\nx ** <y>\n```", "`a*b&lt;c`\n```\nx ** &lt;y&gt;\n```"},
		{"an open code block is closed", "```\nx", "```\nx\n```", "```\nx\n```"},
		{"table", "| Service | State | RAM |\n|---|:-:|---|\n| **api** | up | 1 |\n| web |  | 2 |\nend", "- **api** · State: up · RAM: 1\n- **web** · RAM: 2\nend", "• *api* · State: up · RAM: 1\n• *web* · RAM: 2\nend"},
		{"escaped marks", `\*a\* \_b\_`, `\*a\* _b_`, "*a* _b_"},
	} {
		if got := Markdown(c.in, 4096, testDiscord); got != c.discord {
			t.Errorf("%s, Discord:\n got %q\nwant %q", c.name, got, c.discord)
		}
		if got := Markdown(c.in, 3000, testSlack); got != c.slack {
			t.Errorf("%s, Slack:\n got %q\nwant %q", c.name, got, c.slack)
		}
	}
}

func TestMarkdownFits(t *testing.T) {
	for _, s := range []string{strings.Repeat("**&<é>** ", 500), "```\n" + strings.Repeat("&", 4000) + "\n```", "x" + strings.Repeat("*", 4095), strings.Repeat("[", 4096), strings.Repeat("`a", 2048)} {
		got := Markdown(s, 300, testSlack)
		if n := utf8.RuneCountInString(got); n > 300 || n < 200 || strings.Count(got, "```")%2 != 0 {
			t.Errorf("%.12q: %d characters, want at most 300 and nearly that many, its code block closed", s, n)
		}
	}
	if got := Markdown("abc", 0, testSlack); got != "" {
		t.Errorf("no room: %q", got)
	}
}

func FuzzMarkdown(f *testing.F) {
	f.Add("**a** `b` [c](https://d) | e\n|-|\n~~~\n<\\")
	f.Fuzz(func(t *testing.T, s string) {
		if utf8.ValidString(s) && utf8.RuneCountInString(Markdown(s, 100, testDiscord)) > 100 {
			t.Fatalf("%q does not fit", s)
		}
	})
}

import { expect, test } from "bun:test";
import { md } from "./md";

test("md escapes everything the model writes", () => {
  expect(md("<img src=x onerror=alert(1)>")).toBe("<p>&lt;img src=x onerror=alert(1)&gt;</p>");
  expect(md("[x](javascript:alert(1))")).toBe("<p>[x](javascript:alert(1))</p>");
  expect(md('`<b>"`')).toBe("<p><code>&lt;b&gt;&quot;</code></p>");
});

test("md blocks: paragraphs, headings, lists and fenced code", () => {
  expect(md("one\ntwo\n\nthree")).toBe("<p>one<br>two</p><p>three</p>");
  expect(md("## Done")).toBe('<p class="h">Done</p>');
  expect(md("- a\n- **b**\n\n1. c")).toBe("<ul><li>a</li><li><strong>b</strong></li></ul><ol><li>c</li></ol>");
  expect(md("```ts\nconst a = 1 < 2;\n```")).toBe('<pre class="code-block" data-lang="ts"><code>const a = 1 &lt; 2;</code></pre>');
  expect(md("```\nnot closed")).toBe('<pre class="code-block"><code>not closed</code></pre>');
});

test("md inline: emphasis, links, and code naming a file opens it", () => {
  expect(md("an *a* and snake_case_name")).toBe("<p>an <em>a</em> and snake_case_name</p>");
  expect(md("[docs](https://kild.dev/x)")).toBe('<p><a href="https://kild.dev/x" title="https://kild.dev/x">docs</a></p>');
  expect(md("see `index.ts:12`", new Set(["index.ts"]))).toBe('<p>see <button type="button" class="code file-link" data-open="index.ts" data-line="12" title="Open index.ts">index.ts:12</button></p>');
  expect(md("see `other.ts`", new Set(["index.ts"]))).toBe("<p>see <code>other.ts</code></p>");
});

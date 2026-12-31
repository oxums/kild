import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";
import { Markdown, settle } from "./Markdown";

vi.mock("@/explorer/QueryBlock", () => ({ QueryBlock: () => null }));
vi.mock("@/panel/CopyButton", () => ({ CopyButton: () => null }));

const dom = (text: string, streaming = false) => {
  const el = document.createElement("div");
  el.innerHTML = renderToStaticMarkup(<Markdown text={text} streaming={streaming} />);
  return el;
};
const links = (text: string) => [...dom(text).querySelectorAll("a")].map((a) => [a.textContent, a.getAttribute("href"), a.target, a.rel]);

describe("Markdown links", () => {
  it("renders links and bare addresses, in lists, bold and with code in the text", () => {
    expect(links("See [c/container reference](https://kild.dev/ref).")).toEqual([["c/container reference", "https://kild.dev/ref", "_blank", "noreferrer"]]);
    expect(links("- **[`a_b` *x*](https://x.dev/a_(b))**\n- at https://x.dev/y_z?a=1, or (https://x.dev/q).").map((l) => l.slice(0, 2))).toEqual([
      ["a_b x", "https://x.dev/a_(b)"],
      ["https://x.dev/y_z?a=1", "https://x.dev/y_z?a=1"],
      ["https://x.dev/q", "https://x.dev/q"],
    ]);
    expect(dom("**[a](https://x.dev)**").querySelector("strong > a")).toBeTruthy();
  });
  it("opens a page of this Kild in the app", () => {
    expect(links(`[here](${window.location.origin}/settings)`)[0]![2]).toBe("");
    expect(links(`[api](${window.location.origin}/v1/health)`)[0]![2]).toBe("_blank");
  });
  it("never links anything but http and https, and never makes HTML", () => {
    for (const t of ["[x](javascript:alert(1))", "[x](data:text/html,hi)", "[x](//evil.example)", "`[x](https://x.dev)`", "[x](http://)"]) expect(links(t)).toEqual([]);
    expect(dom("<img src=x onerror=alert(1)>").querySelector("img")).toBeNull();
  });
});

describe("Markdown text", () => {
  it("renders headings, italic and rules, and leaves globs, products and snake_case alone", () => {
    const el = dom("## Fix *it*\n---\n_so_ and *this*, not *.js and *.ts, 2 * 3 * 4, my_snake_case");
    expect(el.querySelector("h4")?.textContent).toBe("Fix it");
    expect(el.querySelector("hr")).toBeTruthy();
    expect([...el.querySelectorAll("p em")].map((e) => e.textContent)).toEqual(["so", "this"]);
    expect(el.querySelector("p")?.textContent).toBe("so and this, not *.js and *.ts, 2 * 3 * 4, my_snake_case");
  });
});

describe("Markdown blocks", () => {
  const html = (text: string) => dom(text).firstElementChild!.innerHTML.replace(/ (class|style|start|viewBox|xmlns|width|height|fill|stroke[\w-]*|scope)="[^"]*"/g, "").replace(/<svg[^>]*aria-label="(\w+):"[^>]*>.*?<\/svg>/g, "($1)");
  it("renders tables, with what a cell may have", () => {
    const el = dom("Before:\n| Name | n |\n|:--|--:|\n| `a\\|b` | **1** |\n| one<br>two\n\nAfter a | b.");
    expect([...el.querySelectorAll("th")].map((c) => [c.textContent, c.style.textAlign])).toEqual([["Name", ""], ["n", "right"]]);
    expect([...el.querySelectorAll("tr")].map((r) => [...r.children].map((c) => c.innerHTML.replace(/ class="[^"]*"/g, "")))).toEqual([["Name", "n"], ["<code>a|b</code>", "<strong>1</strong>"], ["one<br>two", ""]]);
    expect([...dom("a|b|c\n-|-|-\n1|\n1|2|3|4").querySelectorAll("tbody tr")].map((r) => [...r.querySelectorAll("td")].map((c) => [c.textContent, c.colSpan]))).toEqual([[["1", 1], ["", 2]], [["1", 1], ["2", 1], ["3", 1]]]);
    expect([...el.querySelectorAll("p")].map((p) => p.textContent)).toEqual(["Before:", "After a | b."]);
    expect(dom("| no table |\nbut words").querySelector("table")).toBeNull();
    expect(dom("a|b\n-|").querySelector("table")).toBeNull(); // as many cells under the head as in it
    const row = (n: number, cell: string) => Array.from({ length: n }, () => cell).join("|");
    expect([100, 101].map((n) => !!dom(`${row(n, "a")}\n${row(n, "-")}`).querySelector("table"))).toEqual([true, false]);
  });
  it("renders lists in lists, their code and their checkboxes, and goes on counting after a break", () => {
    expect(html("- a\n  - b\n    1. c\n- d\n\n- e")).toBe("<ul><li><div><p>a</p><ul><li><div><p>b</p><ol><li>c</li></ol></div></li></ul></div></li><li>d</li><li>e</li></ul>");
    const el = dom("1. Run it:\n   ```sh\n   make\n     all\n   ```\n\n   Then wait.\n2. Look.\n\nWords.\n3. Go.");
    expect([...el.querySelectorAll("ol")].map((l) => [l.start, l.children.length])).toEqual([[1, 2], [3, 1]]);
    expect(el.querySelector("ol li pre")!.textContent).toBe("make\n  all");
    expect(el.querySelector("ol li")!.textContent).toContain("Then wait.");
    expect(html("- [ ] tests\n- [x] ~~docs~~ [y]")).toBe("<ul><li>(Open)tests</li><li>(Done)<del>docs</del> [y]</li></ul>");
  });
  it("renders quotes, and fences of any length", () => {
    expect(html("> so *he*\n> - said\n\nme")).toBe("<blockquote><p>so <em>he</em></p><ul><li>said</li></ul></blockquote><p>me</p>");
    expect([...dom("````md\n```js\n1\n```\n````\n~~~\n2\n~~~").querySelectorAll("pre")].map((p) => p.textContent)).toEqual(["```js\n1\n```", "2"]);
    expect(html("---\n* * *\n-1 is less")).toBe("<hr><hr><p>-1 is less</p>");
  });
  it("takes any text in no time", () => {
    const from = performance.now();
    for (const text of [">".repeat(20_000), "- ".repeat(20_000), Array.from({ length: 2_000 }, (_, i) => `${" ".repeat(i)}- x`).join("\n"), `a|b\n---${" ".repeat(50_000)}|x`, `# ${" ".repeat(50_000)}x`, `\`\`\`${" ".repeat(50_000)}\``, "[".repeat(9_000), "**a`".repeat(2_400), "~~a ".repeat(2_400), "|".repeat(9_000) + "\n|-|", `${"a|".repeat(1_000)}\n|-|${"\n|".repeat(1_000)}`, "~".repeat(100_000) + "x", `${"[x](".repeat(25_000)})y`, `- ${" ".repeat(50_000)}a\rb`, `# ${" ".repeat(50_000)}a\rb`]) for (const live of [false, true]) dom(text, live);
    expect(performance.now() - from).toBeLessThan(4_000);
  });
});

describe("while the answer streams", () => {
  it("only ever adds to what is shown: no raw marks that vanish later", () => {
    for (const full of [
      "See **the [c/container `x` ref](https://kild.dev/a_b)** and *more* of `it`.",
      "- a [b](https://x.dev) c",
      "## Head",
      "So:\n| a | `b` |\n|---|:-:|\n| **1** | 2<br>3 |\n\nEnd",
      "- [ ] one\n  - [x] two\n- [see](https://x.dev)\n1. ~~no~~ `src/**` a ~ b\n   ```\n   x`y\n   ```\n> a\n> - b\n\n---\nc",
    ]) {
      let before = "";
      for (let n = 1; n <= full.length; n++) {
        const now = dom(full.slice(0, n), true).textContent!;
        expect(now.startsWith(before.trimEnd()), `${full.slice(0, n)} → ${now}`).toBe(true);
        before = now;
      }
      expect(before).toBe(dom(full).textContent);
    }
  });
  it("does not touch an array index", () => expect(settle("read a[0")).toBe("read a[0"));
});

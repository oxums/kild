import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";
import { Markdown, settle } from "./Markdown";

vi.mock("@/explorer/QueryBlock", () => ({ QueryBlock: () => null }));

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

describe("while the answer streams", () => {
  it("only ever adds to what is shown: no raw marks that vanish later", () => {
    for (const full of ["See **the [c/container `x` ref](https://kild.dev/a_b)** and *more* of `it`.", "- a [b](https://x.dev) c", "## Head"]) {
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

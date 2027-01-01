import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { colorize } from "./colorize";
import { Highlighted } from "./Highlighted";

const html = (text: string, ranges: [number, number][], current = -1) => {
  const el = document.createElement("div");
  el.innerHTML = renderToStaticMarkup(<Highlighted text={text} tints={colorize(text, "stdout")} ranges={ranges} current={current} />);
  return el;
};

describe("Highlighted", () => {
  it("nests a match inside the method pill instead of splitting it", () => {
    const el = html("HTTP POST /fn → 200 in 3 ms", [[6, 8]], 0);
    const pills = [...el.querySelectorAll("span.rounded-\\[3px\\]")];
    expect(pills.map((p) => p.textContent)).toEqual(["POST"]);
    expect(pills[0]!.querySelector("mark")?.textContent).toBe("OS");
    expect(el.textContent).toBe("HTTP POST /fn → 200 in 3 ms");
  });
});

import { readFileSync } from "node:fs";
import { expect, it } from "vitest";

// jsdom does not animate: what can be pinned is that the light moves by distance on a path, not by an angle that repaints.
it("the working light runs along the border by distance", () => {
  const css = readFileSync("src/ui/ui.css", "utf8");
  expect(css).toMatch(/@keyframes k-spark-run \{\s*from \{ offset-distance: 0%; \}\s*to \{ offset-distance: 100%; \}/);
  expect(css).not.toContain("--k-spark-angle");
});

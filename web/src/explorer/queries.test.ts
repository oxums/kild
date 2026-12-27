import { expect, it } from "vitest";
import type { Diagnostic } from "./api";
import { placeAgain } from "./queries";

it("keeps a problem under its own words while the text around it changes", () => {
  const was = "http{colour=red} rollup conut";
  const of = (words: string, fix = "x"): Diagnostic => ({ code: "E", severity: "error", message: "", start: was.indexOf(words), end: was.indexOf(words) + words.length, fixes: [{ label: "", query: fix }] });
  const both = [of("colour"), of("conut")];
  const under = (now: string) => placeAgain(both, was, now).map((d) => now.slice(d.start, d.end));
  expect(placeAgain(both, was, was)).toBe(both);
  expect(under(`my ${was}`)).toEqual(["colour", "conut"]);
  expect(under(`${was} | rate`)).toEqual(["colour", "conut"]);
  expect(under("http{colour=blue} rollup conut")).toEqual(["colour", "conut"]);
  // the words themselves were edited: whatever was wrong with them is checked again
  expect(under("http{colour=red} rollup count")).toEqual(["colour"]);
  expect(under("")).toEqual([]);
  // a fix is the whole text as it was: running it would take back what was typed since
  expect(placeAgain(both, was, `${was} | rate`).some((d) => d.fixes)).toBe(false);
});

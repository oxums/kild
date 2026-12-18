// Guard: nothing renders from a plain read of a mutable store. The React
// Compiler memoizes such a call by its arguments, so the value sticks until a
// remount ("doesn't update until refresh"). tools/store-reads/scan.ts has the
// rule, what it follows and what it can't see.
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";
import { scan } from "../tools/store-reads/scan";

const dir = (rel: string) => fileURLToPath(new URL(rel, import.meta.url));

describe("render-time store reads", () => {
  it("finds the shapes it is meant to (fixtures)", () => {
    expect(scan(dir("../tools/store-reads/fixtures")).map((r) => r.fn)).toEqual(["BadDirect", "BadHelper", "BadDefaultInMap", "useBadGetterDefault", "BadLocalHelper"]);
  });

  it("finds none in src", { timeout: 120_000 }, () => {
    const found = scan(dir(".")).map((r) => `src/${r.file}:${r.line} ${r.fn} → ${r.callee}()`);
    expect(
      found,
      "Read through a subscribing hook (useSetting, useSettingDef, useAllDefs, useSettingReader, useTheme, useBrandColors…) and pass its value to the helper, or mark a deliberate snapshot with `store-read-ok: <why>`",
    ).toEqual([]);
  });
});

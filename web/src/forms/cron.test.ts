import { describe, expect, it } from "vitest";
import { nextRuns, parseCron, type Cron } from "./cron";

const ok = (e: string) => {
  const c = parseCron(e);
  if ("error" in c) throw new Error(c.error);
  return c as Cron;
};
const iso = (d: Date[]) => d.map((x) => x.toISOString().slice(0, 16));

describe("nextRuns", () => {
  const from = new Date("2026-12-13T10:20:30Z");
  it("matches either day field when both are restricted (crontab(5))", () => {
    // The 15th, or any Monday: Mon 14 Dec comes first, then Tue 15 Dec.
    expect(iso(nextRuns(ok("0 0 15 * 1"), from, 2))).toEqual(["2026-12-14T00:00", "2026-12-15T00:00"]);
  });
  it("gives up on impossible dates", () => {
    expect(nextRuns(ok("0 0 31 2 *"), from, 1)).toEqual([]);
  });
});

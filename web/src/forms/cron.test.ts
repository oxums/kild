import { describe, expect, it } from "vitest";
import { describeCron, explainCron, nextRuns, parseCron, type Cron } from "./cron";

const ok = (e: string) => {
  const c = parseCron(e);
  if ("error" in c) throw new Error(c.error);
  return c as Cron;
};
const iso = (d: Date[]) => d.map((x) => x.toISOString().slice(0, 16));

describe("parseCron", () => {
  it("reads lists, ranges, steps, names and macros", () => {
    const c = ok("*/15 9-17 * jan-mar mon-fri");
    expect([...c.minute]).toEqual([0, 15, 30, 45]);
    expect(c.hour.size).toBe(9);
    expect([...c.month]).toEqual([1, 2, 3]);
    expect([...c.dow]).toEqual([1, 2, 3, 4, 5]);
    expect(ok("@daily").fields).toEqual(["0", "0", "*", "*", "*"]);
    expect([...ok("0 0 * * 7").dow]).toEqual([0]); // 7 = Sunday
    expect([...ok("10/20 * * * *").minute]).toEqual([10, 30, 50]); // a/n = a-max/n
  });
  it("says what is wrong", () => {
    expect(parseCron("")).toEqual({ error: "Empty schedule" });
    expect(parseCron("* * * *")).toHaveProperty("error", expect.stringContaining("5 fields"));
    expect(parseCron("60 * * * *")).toHaveProperty("error", expect.stringContaining("minute"));
    expect(parseCron("5-1 * * * *")).toHaveProperty("error", expect.stringContaining("backwards"));
    expect(parseCron("*/0 * * * *")).toHaveProperty("error");
    expect(parseCron("@sometimes")).toHaveProperty("error", expect.stringContaining("Unknown"));
    expect(parseCron("* * * foo *")).toHaveProperty("error");
  });
});

describe("describeCron", () => {
  const d = (e: string) => describeCron(ok(e));
  it("reads like a person wrote it", () => {
    expect(d("* * * * *")).toBe("Every minute");
    expect(d("*/5 * * * *")).toBe("Every 5 minutes");
    expect(d("0 * * * *")).toBe("Every hour");
    expect(d("30 * * * *")).toBe("Every hour at minute 30");
    expect(d("0 */6 * * *")).toBe("Every 6 hours");
    expect(d("0 3 * * *")).toBe("Every day at 03:00 UTC");
    expect(d("@daily")).toBe("Every day at 00:00 UTC");
    expect(d("0 3 * * 1")).toBe("Every Monday at 03:00 UTC");
    expect(d("0 9 * * 1-5")).toBe("Every weekday at 09:00 UTC");
    expect(d("0 3 1 * *")).toBe("Every month on the 1st at 03:00 UTC");
    expect(d("0 0 1 1 *")).toBe("At 00:00 UTC on the 1st in January");
  });
  it("explains errors through explainCron", () => {
    expect(explainCron("nope")).toMatchObject({ ok: false });
    expect(explainCron("0 3 * * *")).toMatchObject({ ok: true, text: "Every day at 03:00 UTC" });
  });
});

describe("nextRuns", () => {
  const from = new Date("2026-12-13T10:20:30Z");
  it("steps to the next matching minutes", () => {
    expect(iso(nextRuns(ok("*/15 * * * *"), from, 3))).toEqual(["2026-12-13T10:30", "2026-12-13T10:45", "2026-12-13T11:00"]);
    expect(iso(nextRuns(ok("0 3 * * *"), from, 2))).toEqual(["2026-12-14T03:00", "2026-12-15T03:00"]);
  });
  it("crosses months and years", () => {
    expect(iso(nextRuns(ok("0 0 1 * *"), from, 2))).toEqual(["2027-01-01T00:00", "2027-02-01T00:00"]);
    expect(iso(nextRuns(ok("0 0 29 2 *"), from, 1))).toEqual(["2028-02-29T00:00"]);
  });
  it("matches either day field when both are restricted (crontab(5))", () => {
    // The 15th, or any Monday: Mon 14 Dec comes first, then Tue 15 Dec.
    expect(iso(nextRuns(ok("0 0 15 * 1"), from, 2))).toEqual(["2026-12-14T00:00", "2026-12-15T00:00"]);
  });
  it("gives up on impossible dates", () => {
    expect(nextRuns(ok("0 0 31 2 *"), from, 1)).toEqual([]);
  });
});

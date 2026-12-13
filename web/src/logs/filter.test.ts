import { describe, expect, it } from "vitest";
import fixture from "../../../core/api/testdata/log-levels.json";
import type { LogEntry } from "@/live/logs";
import { applyFilter, compileQuery, decodeFilter, detectLevel, EMPTY_FILTER, encodeFilter, matchRanges, parseDuration, resolveTime, type LogFilter } from "./filter";

const line = (seq: number, text: string, timeMs = seq * 1000, stream = "stdout"): LogEntry => ({ seq, timeMs, stream, text, deploymentId: "d1" });
const opts = { now: 100_000, stderrLevel: "error", maxMatches: 1000 };

describe("detectLevel", () => {
  it("agrees with the server on the shared fixture", () => {
    for (const c of fixture as { stream: string; text: string; level: string }[]) {
      expect(detectLevel(c.stream, c.text, "error"), `${c.stream} ${c.text}`).toBe(c.level);
    }
  });
  it("uses the stderr setting for plain stderr lines", () => {
    expect(detectLevel("stderr", "npm notice", "warn")).toBe("warn");
    expect(detectLevel("stdout", "npm notice", "warn")).toBe("info");
  });
});

describe("search", () => {
  it("escapes plain text and honours case", () => {
    expect(matchRanges("a.b axb A.B", compileQuery("a.b", false, false).re!)).toEqual([[0, 3], [8, 11]]);
    expect(matchRanges("a.b A.B", compileQuery("a.b", false, true).re!)).toEqual([[0, 3]]);
  });
  it("runs regexes and caps matches", () => {
    expect(matchRanges("200 404 500", compileQuery("\\d{3}", true, false).re!)).toEqual([[0, 3], [4, 7], [8, 11]]);
    expect(matchRanges("200 404 500", compileQuery("\\d{3}", true, false).re!, 2)).toHaveLength(2);
  });
  it("reports an invalid regex without throwing", () => {
    const q = compileQuery("(", true, false);
    expect(q.re).toBeNull();
    expect(q.error).toBeTruthy();
    expect(compileQuery("(", false, false).re).not.toBeNull();
  });
  it("skips empty matches instead of looping", () => {
    expect(matchRanges("abc", compileQuery("x*", true, false).re!)).toEqual([]);
  });
});

describe("applyFilter", () => {
  const lines = [line(1, "GET / 200"), line(2, "ERROR db down"), line(3, "GET /x 404"), line(4, "WARN slow", 4000, "stdout")];
  const run = (f: Partial<LogFilter>) => {
    const full = { ...EMPTY_FILTER, ...f };
    return applyFilter(lines, full, compileQuery(full.q, full.regex, full.caseSensitive), opts);
  };

  it("highlights in place, or shows only matches", () => {
    const inPlace = run({ q: "get" });
    expect(inPlace.lines).toHaveLength(4);
    expect(inPlace.matches).toEqual([[0, 0], [2, 0]]);
    expect(run({ q: "get", only: true }).lines.map((l) => l.seq)).toEqual([1, 3]);
  });
  it("filters levels and counts every level", () => {
    const r = run({ levels: ["error", "warn"] });
    expect(r.lines.map((l) => l.seq)).toEqual([2, 4]);
    expect(r.counts).toEqual({ error: 1, warn: 1, info: 2, debug: 0 });
  });
  it("filters time ranges, presets and the deployment", () => {
    expect(run({ time: { kind: "range", from: 2000, until: 4000 } }).lines.map((l) => l.seq)).toEqual([2, 3]);
    expect(resolveTime({ kind: "preset", preset: "15m" }, 1_000_000)).toEqual({ from: 1_000_000 - 900_000 });
    expect(resolveTime({ kind: "preset", preset: "deployment" }, 0, 3000)).toEqual({ from: 3000 });
    expect(applyFilter(lines, { ...EMPTY_FILTER, time: { kind: "preset", preset: "deployment" } }, { re: null }, { ...opts, deploymentStart: 3000 }).lines).toHaveLength(2);
  });
});

describe("URL form", () => {
  it("round-trips", () => {
    const f: LogFilter = { q: "a&b=c", regex: true, caseSensitive: true, only: true, levels: ["error", "warn"], time: { kind: "range", from: 5, until: undefined } };
    expect(decodeFilter(encodeFilter(f))).toEqual(f);
    expect(decodeFilter(encodeFilter({ ...EMPTY_FILTER, time: { kind: "preset", preset: "1h" } })).time).toEqual({ kind: "preset", preset: "1h" });
    expect(decodeFilter("lv=loud,error&t=nonsense")).toEqual({ ...EMPTY_FILTER, levels: ["error"] });
  });
  it("parses durations", () => {
    expect(parseDuration("5m")).toBe(300_000);
    expect(parseDuration("24h")).toBe(86_400_000);
    expect(parseDuration("soon")).toBeNaN();
  });
});

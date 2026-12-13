import { describe, expect, it } from "vitest";
import { blank, changeKind, describe as describeMonitor, draftErrors, fmtSeconds, isSilenced, parseSeconds, sortMonitors, unitOf } from "./logic";
import type { Monitor } from "./types";

const mon = (name: string, state: Monitor["state"] extends infer S ? (S extends { state: infer T } ? T : never) : never, o: Partial<Monitor> = {}): Monitor => ({
  id: name,
  projectId: "p",
  name,
  kind: "metric",
  enabled: true,
  notify: true,
  createdAt: "",
  updatedAt: "",
  state: { state, since: "", value: 0, hasValue: true },
  ...o,
});

describe("monitor logic", () => {
  it("sorts firing first, then by name", () => {
    expect(sortMonitors([mon("b", "ok"), mon("a", "paused"), mon("z", "firing"), mon("c", "pending"), mon("d", "resolving")]).map((m) => m.name)).toEqual(["z", "d", "c", "b", "a"]);
  });
  it("parses and prints durations", () => {
    expect(parseSeconds("5m")).toBe(300);
    expect(parseSeconds("1h30m")).toBe(5400);
    expect(parseSeconds("90")).toBe(90);
    expect(parseSeconds("")).toBeUndefined();
    expect(parseSeconds("5 minutes")).toBeNaN();
    expect(fmtSeconds(5400)).toBe("1h30m");
    expect(fmtSeconds(0)).toBe("");
  });
  it("describes rules", () => {
    expect(describeMonitor({ ...blank("metric"), query: "cpu", threshold: 0.8, windowSeconds: 300 })).toBe("cpu avg > 0.8 over 5m");
    expect(describeMonitor({ ...blank("uptime"), url: "https://x.dev", threshold: 500 })).toBe("GET https://x.dev slower than 500ms");
  });
  it("validates drafts", () => {
    expect(draftErrors({ ...blank("metric"), name: "", query: "service=x" })).toMatchObject({ name: expect.any(String), query: expect.any(String) });
    expect(draftErrors({ ...blank("uptime"), name: "up", url: "ftp://x" }).url).toBeTruthy();
    expect(draftErrors({ ...blank("logs"), name: "x", windowSeconds: Number.NaN }).windowSeconds).toBeTruthy();
    expect(draftErrors({ ...blank("logs"), name: "x" })).toEqual({});
  });
  it("keeps shared fields when the kind changes", () => {
    const d = changeKind({ ...blank("metric", { serviceId: "res_1" }), name: "n", severity: "critical", windowSeconds: 60 }, "logs");
    expect(d).toMatchObject({ kind: "logs", name: "n", severity: "critical", windowSeconds: 60, serviceId: "res_1", query: "level>=error service=res_1" });
  });
  it("knows silences and units", () => {
    expect(isSilenced(mon("a", "firing", { state: { state: "firing", since: "", value: 0, hasValue: true, silencedUntil: new Date(Date.now() + 1000).toISOString() } }))).toBe(true);
    expect(isSilenced(mon("a", "firing"))).toBe(false);
    expect(unitOf({ kind: "metric", query: "memory service=x" })).toBe("bytes");
    expect(unitOf({ kind: "logs" })).toBe("count");
  });
});

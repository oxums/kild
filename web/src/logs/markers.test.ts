import { describe, expect, it } from "vitest";
import type { LogEntry } from "@/live/logs";
import { formatElapsed, formatLeft, markerEnds, markerState, parseMarker, splitMarker } from "./markers";

const line = (seq: number, timeMs: number, marker?: string, stream = "system", deploymentId = "d1"): LogEntry => ({ seq, timeMs, stream, text: `line ${seq}`, deploymentId, marker });

describe("parseMarker", () => {
  it("reads every marker the server sends", () => {
    expect(parseMarker("blue")).toEqual({ kind: "color", color: "blue" });
    expect(parseMarker("step")).toEqual({ kind: "step" });
    expect(parseMarker("killed")).toEqual({ kind: "killed" });
    expect(parseMarker("done")).toEqual({ kind: "done" });
    expect(parseMarker("estimated_wait:30")).toEqual({ kind: "wait", seconds: 30 });
    expect(parseMarker("estimated_wait:1.5")).toEqual({ kind: "wait", seconds: 1.5 });
    expect(parseMarker("healthcheck")).toEqual({ kind: "healthcheck" });
    expect(parseMarker("healthcheck:300")).toEqual({ kind: "healthcheck", left: 300, total: 300 });
    expect(parseMarker("healthcheck:240/300")).toEqual({ kind: "healthcheck", left: 240, total: 300 });
  });

  it("ignores what core/logmark rejects", () => {
    for (const m of ["", "magenta", "step:3", "done:1", "estimated_wait", "estimated_wait:", "estimated_wait:-1", "estimated_wait:1e3", "healthcheck:a", "healthcheck:1/b", "red:1", "toString", "__proto__"])
      expect(parseMarker(m), m).toBeUndefined();
  });

  it("splits a raw line like the server", () => {
    expect(splitMarker("[kild:step] Pulling nginx")).toEqual({ marker: "step", text: "Pulling nginx" });
    expect(splitMarker("[kild:red]x")).toEqual({ marker: "red", text: "x" });
    expect(splitMarker("[kild:ci]job build of pipeline #7 · running · https://g/p/7")).toEqual({ marker: "ci", text: "job build of pipeline #7 · running · https://g/p/7" });
    expect(splitMarker("[kild:ci:x]y")).toEqual({ text: "[kild:ci:x]y" });
    expect(splitMarker("[kild:nope]x")).toEqual({ text: "[kild:nope]x" });
    expect(splitMarker(" [kild:red]x")).toEqual({ text: " [kild:red]x" });
  });
});

describe("markerEnds", () => {
  it("ends a timed line at the next line of its stream and deployment", () => {
    const step = line(1, 1000, "step");
    const other = line(2, 1500, undefined, "stdout"); // another stream: does not end it
    const otherDep = line(3, 1600, undefined, "system", "d2");
    const next = line(4, 4200);
    const wait = line(5, 5000, "estimated_wait:10");
    const ends = markerEnds([step, other, otherDep, next, wait]);
    expect(ends.get(step)).toBe(4200);
    expect(ends.get(wait)).toBe(Infinity); // nothing after it: still running
    expect(ends.has(other)).toBe(false);
    expect(ends.has(next)).toBe(false);
  });

  it("ends every open line of the deployment at a done line, in any stream", () => {
    const build = line(1, 1000, "step", "build");
    const system = line(2, 1500, "step");
    const otherDep = line(3, 1600, "step", "system", "d2");
    const ends = markerEnds([build, system, otherDep, line(4, 4200, "done", "build")]);
    expect(ends.get(build)).toBe(4200);
    expect(ends.get(system)).toBe(4200);
    expect(ends.get(otherDep)).toBe(Infinity);
    expect(ends.size).toBe(3); // the done line has no timer of its own
  });

  it("freezes the last step at the deployment's end", () => {
    const step = line(1, 1000, "step");
    expect(markerEnds([step], 9000).get(step)).toBe(9000);
    expect(markerEnds([step], 500).get(step)).toBe(1000); // never before the line itself
  });

  it("keeps colour and killed lines out", () => {
    expect(markerEnds([line(1, 0, "red"), line(2, 0, "killed")]).size).toBe(0);
  });
});

describe("markerState", () => {
  it("runs a step's stopwatch, then freezes it at the next line", () => {
    const step = parseMarker("step")!;
    expect(markerState(step, 1000, Infinity, 3500)).toEqual({ show: "stopwatch", ms: 2500, running: true });
    expect(markerState(step, 1000, 4200, 99_000)).toEqual({ show: "stopwatch", ms: 3200, running: false });
    expect(markerState(step, 1000, Infinity, 900)).toEqual({ show: "stopwatch", ms: 0, running: true }); // clock skew
  });

  it("counts a wait down, spins past zero and hides once a line follows", () => {
    const wait = parseMarker("estimated_wait:5")!;
    expect(markerState(wait, 0, Infinity, 1200)).toEqual({ show: "countdown", ms: 3800 });
    expect(markerState(wait, 0, Infinity, 5000)).toEqual({ show: "spinner" });
    expect(markerState(wait, 0, 2000, 3000)).toEqual({ show: "none" });
  });

  it("drains a health check's bar from its budget", () => {
    expect(markerState(parseMarker("healthcheck:300")!, 0, Infinity, 150_000)).toEqual({ show: "bar", left: 150_000, fraction: 0.5 });
    expect(markerState(parseMarker("healthcheck:240/300")!, 0, Infinity, 0)).toEqual({ show: "bar", left: 240_000, fraction: 0.8 });
    expect(markerState(parseMarker("healthcheck:10")!, 0, Infinity, 60_000)).toEqual({ show: "bar", left: 0, fraction: 0 });
    expect(markerState(parseMarker("healthcheck:10")!, 0, 5000, 6000)).toEqual({ show: "none" });
    expect(markerState(parseMarker("healthcheck")!, 0, Infinity, 1)).toEqual({ show: "none" });
  });
});

describe("format", () => {
  it("formats stopwatches and countdowns", () => {
    expect(formatElapsed(400)).toBe("0.4s");
    expect(formatElapsed(65_000)).toBe("1m 05s");
    expect(formatElapsed(3_720_000)).toBe("1h 02m");
    expect(formatLeft(4100)).toBe("5s");
    expect(formatLeft(65_000)).toBe("1m 05s");
  });
});

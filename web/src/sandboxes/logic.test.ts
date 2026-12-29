import { describe, expect, it } from "vitest";
import type { Sandbox } from "./api";
import { ndjson } from "./api";
import { addedLabel, can, clip, LOST, messageParts, minutesLabel, parseMinutes, pushHistory, sandboxLeft, sandboxTone, spanText, timeLeft, timeSplit } from "./logic";
import { fakeRun } from "./mock";

const sb = (p: Partial<Sandbox>): Sandbox =>
  ({ id: "sandbox_1", environmentId: "env_1", projectId: "prj_1", name: "a", image: "ubuntu", state: "running", backend: "c/gvisor", cpu: 1, memoryBytes: 1, network: "isolated", canCheckpoint: true, deleteOnTimeout: false, snapshotBeforeDelete: false, timeoutAt: "", createdAt: "", updatedAt: "", ...p }) as Sandbox;

describe("sandboxes logic", () => {
  it("counts down", () => {
    const now = Date.parse("2026-12-16T10:00:00Z");
    expect(timeLeft("2026-12-16T10:00:42Z", now).text).toBe("42s");
    expect(timeLeft("2026-12-16T10:58:12Z", now).text).toBe("58m 12s");
    expect(timeLeft("2026-12-16T12:05:00Z", now).text).toBe("2h 05m");
    expect(timeLeft("2026-12-19T13:00:00Z", now).text).toBe("3d 3h");
    expect(timeLeft("2026-12-16T09:00:00Z", now)).toEqual({ ms: 0, text: "timing out" });
  });
  it("parses the extension choices", () => {
    expect(parseMinutes("15, 60,240, x, -5, 60")).toEqual([15, 60, 240]);
    expect(minutesLabel(15)).toBe("15 min");
    expect(minutesLabel(60)).toBe("1 hour");
    expect(minutesLabel(240)).toBe("4 hours");
    expect(minutesLabel(90)).toBe("1h 30m");
  });
  it("says why an action is unavailable", () => {
    expect(can(sb({})).pause).toBe(false);
    expect(can(sb({ canCheckpoint: false })).pause).toMatch(/c\/gvisor/);
    expect(can(sb({ state: "paused" })).resume).toBe(false);
    expect(can(sb({ state: "paused" })).exec).toBe("Resume it first");
    expect(can(sb({ state: "creating" })).snapshot).toBe("It is booting");
    expect(can(sb({ metadata: { "kild.devbox": "devbox_1" } })).snapshot).toMatch(/A dev box has none/);
    expect(can(sb({ state: "failed" })).extend).toMatch(/Delete/);
    expect(sandboxTone("creating")).toBe("building");
    expect(sandboxTone("failed")).toBe("crashed");
  });
  it("says that a lost sandbox was left running, not that its node was away", () => {
    expect(LOST).toMatch(/without stopping it.*sudo kild agent leave.*Forget/);
    expect(LOST).not.toMatch(/reach/);
  });
  it("keeps a short history and clips output", () => {
    expect(pushHistory(["a", "b"], " b ", 10)).toEqual(["a", "b"]);
    expect(pushHistory(["a", "b"], "c", 2)).toEqual(["b", "c"]);
    expect(pushHistory(["a"], "  ", 5)).toEqual(["a"]);
    expect(clip("one\ntwo\nthree\n", 9)).toBe("three\n");
    expect(clip("short", 10)).toBe("short");
  });
  it("splits NDJSON across reads", () => {
    const a = ndjson('{"stdout":"hi\\n"}\n{"std');
    expect(a.lines).toEqual([{ stdout: "hi\n" }]);
    const b = ndjson(a.rest + 'err":"x"}\n{"exitCode":2}\n');
    expect(b.lines).toEqual([{ stderr: "x" }, { exitCode: 2 }]);
    expect(b.rest).toBe("");
    expect(ndjson('{"error":{"title":"T","detail":"D"}}\n').error).toEqual({ title: "T", detail: "D" });
  });
  it("splits a message into prose and its commands", () => {
    expect(messageParts("It died. To test, run `sudo sh -c 'runsc do true'`. runsc said: reset")).toEqual([
      { text: "It died. To test, run" },
      { text: "sudo sh -c 'runsc do true'", command: true },
      { text: "runsc said: reset" },
    ]);
    expect(messageParts("Set `sandbox.command` back, or raise sandbox.create_timeout.")).toEqual([{ text: "Set `sandbox.command` back, or raise sandbox.create_timeout." }]);
    expect(messageParts("an unclosed ` quote stays")).toEqual([{ text: "an unclosed ` quote stays" }]);
    expect(messageParts("")).toEqual([]);
  });
  it("mock commands answer like a shell", () => {
    expect(fakeRun("echo hi there", "a")).toEqual({ out: "hi there\n", code: 0 });
    expect(fakeRun("nope", "a").code).toBe(127);
  });
});

describe("sandboxLeft (D151)", () => {
  const now = Date.parse("2026-12-16T10:00:00Z");
  const timer = (state: "ticking" | "terminal" | "held" | "off", leftMs: number) => ({ state, baseMs: 1_200_000, baseLeftMs: leftMs, extraLeftMs: 0, leftMs, at: "2026-12-16T09:00:00Z", holdIdleMs: 3_600_000 });
  it("counts down only while ticking", () => {
    expect(sandboxLeft({ timeoutAt: "2026-12-16T10:20:00Z", timer: timer("ticking", 0) }, now).text).toBe("20m 00s");
    expect(sandboxLeft({ timeoutAt: "2026-12-16T10:20:00Z" }, now).text).toBe("20m 00s");
    expect(sandboxLeft({ timeoutAt: "2026-12-16T09:00:00Z", timer: timer("terminal", 28 * 60_000) }, now)).toEqual({ ms: 28 * 60_000, text: "28m 00s", why: "Terminal attached" });
    expect(sandboxLeft({ timeoutAt: "2026-12-16T09:00:00Z", timer: timer("held", 60_000) }, now).why).toBe("Held, resumes after 1 hour without requests");
  });
  it("stands at forever, also while it is paused", () => {
    const s = { timeoutAt: "2026-12-16T09:00:00Z", timer: timer("off", 0), runForever: true };
    expect(sandboxLeft(s, now)).toEqual({ ms: Infinity, text: "Forever", why: "No timeout, until you delete it" });
  });
  it("says when the cap cut an addition", () => {
    expect(addedLabel({ addedMs: 600_000, clipped: false, maxMs: 86_400_000 }, 10)).toBe("Added 10 min");
    expect(addedLabel({ addedMs: 300_000, clipped: true, maxMs: 86_400_000 }, 10)).toBe("Added 5 min, not 10 min: added time stops at 24 hours (sandbox.extra_max)");
    expect(addedLabel({ addedMs: 0, clipped: true, maxMs: 86_400_000 }, 10)).toBe("Nothing added: it already has the most added time, 24 hours (sandbox.extra_max)");
  });
});

describe("timeSplit (D151)", () => {
  it("runs the added time down first", () => {
    const at = Date.parse("2026-12-16T10:00:00Z");
    const s = { timeoutAt: "2026-12-16T10:28:00Z", timer: { state: "ticking" as const, baseMs: 1_200_000, baseLeftMs: 1_200_000, extraLeftMs: 480_000, leftMs: 1_680_000, at: "2026-12-16T10:00:00Z", holdIdleMs: 3_600_000 } };
    expect(timeSplit(s, at)).toEqual({ baseMs: 1_200_000, extraMs: 480_000 });
    expect(timeSplit(s, at + 300_000)).toEqual({ baseMs: 1_200_000, extraMs: 180_000 });
    expect(timeSplit(s, at + 600_000)).toEqual({ baseMs: 1_080_000, extraMs: 0 });
    expect(timeSplit({ timeoutAt: "", timer: { ...s.timer, state: "held" } }, at + 600_000)).toEqual({ baseMs: 1_200_000, extraMs: 480_000 });
    expect(spanText(0)).toBe("0s");
  });
});

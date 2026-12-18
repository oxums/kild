import { describe, expect, it } from "vitest";
import type { Sandbox } from "./api";
import { ndjson } from "./api";
import { can, clip, messageParts, minutesLabel, parseMinutes, pushHistory, sandboxTone, timeLeft } from "./logic";
import { fakeRun } from "./mock";

const sb = (p: Partial<Sandbox>): Sandbox =>
  ({ id: "sandbox_1", environmentId: "env_1", projectId: "prj_1", name: "a", image: "ubuntu", state: "running", backend: "c/gvisor", cpu: 1, memoryBytes: 1, network: "isolated", canCheckpoint: true, timeoutAt: "", createdAt: "", updatedAt: "", ...p }) as Sandbox;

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
    expect(can(sb({ state: "failed" })).extend).toMatch(/Delete/);
    expect(sandboxTone("creating")).toBe("building");
    expect(sandboxTone("failed")).toBe("crashed");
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

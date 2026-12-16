import { describe, expect, it } from "vitest";
import { flagCommand, flagSource } from "./api";
import { mockFlags } from "./mock";

describe("feature flags", () => {
  it("a project override wins, and reset makes the project inherit again", async () => {
    const api = mockFlags();
    await api.set("sandbox.enabled", false, "p1");
    const p1 = (await api.list("p1")).find((f) => f.key === "sandbox.enabled")!;
    const p2 = (await api.list("p2")).find((f) => f.key === "sandbox.enabled")!;
    expect([p1.enabled, p1.project, p1.instance]).toEqual([false, false, true]);
    expect(flagSource(p1, "p1")).toBe("Set for this project");
    expect(p2.enabled).toBe(true);
    const back = await api.reset("sandbox.enabled", "p1");
    expect([back.enabled, back.project]).toEqual([true, undefined]);
  });

  it("refuses what the scope can't change, saying why", async () => {
    const api = mockFlags();
    await expect(api.set("flags.native_components", false)).rejects.toThrow("Set outside Kild");
    await expect(api.set("flags.native_components", false, "p1")).rejects.toThrow("Instance only");
    await expect(api.set("nope", true)).rejects.toThrow("No such flag");
  });

  it("copies the matching CLI line", async () => {
    const f = (await mockFlags().list()).find((x) => x.key === "flags.assistant")!;
    expect(flagCommand(f, true, "p1")).toBe("kild flags on flags.assistant --project p1");
    expect(flagCommand(f, "reset")).toBe("kild flags reset flags.assistant");
  });
});

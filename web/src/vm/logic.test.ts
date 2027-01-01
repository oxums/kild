import { describe, expect, it } from "vitest";
import { emptyDraft } from "@/canvas/add/plan";
import type { Resource } from "@/api/types";
import { awayWhy, cannot, keyError, machineOf, sameKey } from "./logic";
import { noWayIn, vmDraftOf, vmPlan } from "./plan";

const status = (state: string, extra = {}) => ({ state, deploymentId: "d", since: "", ...extra }) as Resource["status"];

describe("a machine's state", () => {
  it("says why something can't be done", () => {
    const m = (s: string) => machineOf(status(s));
    expect(cannot("start", m("active"))).toMatch(/runs already/);
    expect(cannot("start", m("failed"))).toMatch(/deploy it again/);
    expect(cannot("stop", m("active"))).toBe(false);
    expect(cannot("stop", m("paused"))).toMatch(/is off/);
    // The way out of a shutdown that hangs.
    expect(cannot("forceOff", machineOf(status("active"), undefined, "stop"), "stop")).toBe(false);
    expect(cannot("snapshot", m("paused"))).toBe(false);
    expect(cannot("snapshot", m("active"), "snapshot")).toMatch(/being taken/);
    // Without an answer it is neither off nor failed.
    for (const a of ["start", "stop", "restart", "forceOff", "snapshot"] as const) expect(cannot(a, machineOf(status("active"), { state: "unknown" }))).toMatch(/does not answer/);
    const hung = machineOf(status("active"), { state: "unknown", name: "kild-1" });
    expect([cannot("stop", hung), cannot("forceOff", hung)]).toEqual(["It does not answer: force it off, then start it", false]);
    expect(awayWhy({ message: "What runs this machine does not answer: Incus hangs. Restart it" })).toBe("Incus hangs. Restart it");
  });
});

describe("the form", () => {
  const key = `ssh-ed25519 ${"A".repeat(60)} me@laptop`;
  const draft = (vm: object) => ({ ...emptyDraft(), vm: { ...vmDraftOf(emptyDraft()), ...vm } });
  it("checks a pasted key and never takes a private one", () => {
    expect(keyError(key)).toBeUndefined();
    expect(keyError("-----BEGIN OPENSSH PRIVATE KEY-----")).toMatch(/private key/);
    expect(keyError("hello")).toMatch(/not a public key/);
    expect(sameKey(key, `ssh-ed25519 ${"A".repeat(60)} other`)).toBe(true);
  });
  it("leaves out what a system without cloud-init can't take, and says nobody could sign in", () => {
    const d = draft({ image: "archlinux/current", cloud: false, keys: [key], cloudInit: "#!/bin/sh", staticAddress: true });
    expect(vmPlan(d, {}).items[0]!.config).toEqual({ cpuLimit: 2, memoryLimit: 2 ** 31, sizeBytes: 20 * 2 ** 30 });
    expect(noWayIn(vmDraftOf(d))).toBe(true);
  });
});

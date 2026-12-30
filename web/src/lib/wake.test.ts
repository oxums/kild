import { describe, expect, it } from "vitest";
import type { ImagePull } from "@/api/types";
import { isWakingMessage, wakeFailure, wakeLabel, wakeStep } from "./wake";

const pull = (over: Partial<ImagePull>): ImagePull => ({
  deploymentId: "d", resourceId: "r", image: "grafana/grafana", phase: "downloading", doneBytes: 42 * 2 ** 20, totalBytes: 100 * 2 ** 20,
  layersUnknown: 0, bytesPerSec: 0, etaMs: -1, layers: [], cached: false, startedAtMs: 0, ...over,
});

describe("a wake in the dashboard", () => {
  it("names each step", () => {
    expect(wakeLabel("Waking up: starting", undefined)).toBe("Waking…");
    expect(wakeLabel("Waking up: waiting for its health check", undefined)).toBe("Waking…");
    expect(wakeLabel("Waking up: waiting for a machine that can run it", undefined)).toBe("Waiting for room…");
    expect(wakeLabel("Waking up: pulling its image", undefined)).toBe("Pulling…");
    expect(wakeLabel("Waking up: pulling its image", pull({}))).toBe("Pulling 42%");
    expect(wakeStep("Waking up: pulling its image", pull({}))).toMatch(/^Pulling 42/);
    expect(wakeStep("Waking up: waiting for a machine that can run it", undefined)).toMatch(/machine/);
    // Short steps say nothing: also while it is looked up whether the image is there.
    expect(wakeStep("Waking up: waiting for its health check", pull({ phase: "done" }))).toBe("");
    expect(wakeStep("Waking up: starting", pull({ phase: "resolving" }))).toBe("");
  });
  it("tells a failed wake from one that goes on and from sleep", () => {
    expect(wakeFailure("sleeping", "Could not wake up: the disk filled up")).toBe("The disk filled up");
    expect(wakeFailure("crashed", "Could not wake up: exited with code 1")).toBeUndefined();
    expect(wakeFailure("sleeping", "Sleeping: no traffic for 10m0s")).toBeUndefined();
    expect(isWakingMessage("sleeping", "Waking up: starting")).toBe(true);
    expect(isWakingMessage("active", "Waking up: starting")).toBe(false);
  });
});

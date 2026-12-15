import { describe, expect, it } from "vitest";
import type { ImagePull } from "@/api/types";
import { etaLabel, failureTitle, layerFraction, layersDone, pullFraction, pullPercent, pullSize, pullStatusLabel, pullVisible } from "./pull-format";

const pull = (o: Partial<ImagePull> = {}): ImagePull => ({
  deploymentId: "d1",
  resourceId: "r1",
  image: "gitlab/gitlab-ce:19.6.4-ce.0",
  phase: "downloading",
  doneBytes: 0,
  totalBytes: 0,
  layersUnknown: 0,
  bytesPerSec: 0,
  etaMs: -1,
  layers: [],
  cached: false,
  startedAtMs: 0,
  ...o,
});

describe("pull formatting", () => {
  it("is indeterminate until a size is known, and never says 100% early", () => {
    expect(pullFraction(pull())).toBeUndefined();
    expect(pullStatusLabel(pull({ phase: "resolving" }))).toBe("Pulling…");
    expect(pullStatusLabel(pull({ doneBytes: 42, totalBytes: 100 }))).toBe("Pulling 42%");
    expect(pullPercent(0.999, false)).toBe(99);
    expect(pullPercent(1, true)).toBe(100);
    expect(pullStatusLabel(pull({ phase: "extracting" }))).toBe("Extracting…");
    expect(pullStatusLabel(pull({ phase: "done" }))).toBeUndefined();
    expect(pullFraction(pull({ phase: "extracting", doneBytes: 1, totalBytes: 2 }))).toBe(1);
  });

  it("marks a total that is still a lower bound", () => {
    expect(pullSize(pull({ doneBytes: 640 * 2 ** 20, totalBytes: 1.6 * 2 ** 30, layersUnknown: 2 }))).toBe("640mb of ≥1.6gb");
    expect(pullSize(pull({ doneBytes: 2 ** 20, totalBytes: 2 ** 21 }))).toBe("1.0mb of 2.0mb");
  });

  it("coarsens the time left and rounds it up", () => {
    expect(etaLabel(-1)).toBeUndefined();
    expect(etaLabel(Number.NaN)).toBeUndefined();
    expect(etaLabel(3000)).toBe("a few seconds left");
    expect(etaLabel(41_000)).toBe("45s left");
    expect(etaLabel(125_000)).toBe("2m 10s left");
    expect(etaLabel(30 * 60_000 + 1)).toBe("31m 00s left");
  });

  it("draws layers and counts them", () => {
    expect(layerFraction({ id: "a", status: "waiting", current: 0, total: 0 })).toBe(0);
    expect(layerFraction({ id: "a", status: "downloading", current: 5, total: 0 })).toBeUndefined();
    expect(layerFraction({ id: "a", status: "downloading", current: 5, total: 20 })).toBe(0.25);
    expect(layerFraction({ id: "a", status: "exists", current: 0, total: 0 })).toBe(1);
    const p = pull({
      layers: [
        { id: "a", status: "exists", current: 0, total: 0 },
        { id: "b", status: "done", current: 1, total: 1 },
        { id: "c", status: "extracting", current: 1, total: 4 },
      ],
    });
    expect(layersDone(p)).toBe("2 of 3 layers");
  });

  it("shows while pulling or failed, never for an image already here", () => {
    expect(pullVisible(undefined)).toBe(false);
    expect(pullVisible(pull())).toBe(true);
    expect(pullVisible(pull({ phase: "failed", reason: "auth" }))).toBe(true);
    expect(pullVisible(pull({ phase: "done" }))).toBe(false);
    expect(pullVisible(pull({ phase: "done", cached: true }))).toBe(false);
    expect(failureTitle(pull({ phase: "failed", reason: "not_found" }))).toBe("Image not found");
    expect(failureTitle(pull({ phase: "failed" }))).toBe("The pull failed");
  });
});

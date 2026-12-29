import { describe, expect, it } from "vitest";
import type { ImagePull } from "@/api/types";
import { bootLabel, bootProgress, bootTime, etaLabel, failureTitle, layerFraction, layersDone, pullFraction, pullPercent, pullSize, pullStatusLabel, pullTitle, pullVisible } from "./pull-format";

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
  });

  it("calls an image Kild built sent, and leaves it to the build log why one did not come", () => {
    const sent = (p: Partial<ImagePull> = {}) => pull({ image: "", to: "the server", ...p });
    expect(pullStatusLabel(sent({ doneBytes: 42, totalBytes: 100 }))).toBe("Sending 42%");
    expect(pullStatusLabel(sent())).toBe("Sending…");
    expect([sent({ phase: "downloading" }), sent({ phase: "extracting" }), sent({ phase: "done" }), pull({ phase: "done" })].map(pullTitle)).toEqual(["Sending", "Extracting", "Sent", "Pulled"]);
    expect(pullVisible(sent({ doneBytes: 1, totalBytes: 2 }))).toBe(true);
    expect(pullVisible(sent({ phase: "failed", reason: "other" }))).toBe(false);
    expect(pullVisible(sent({ phase: "failed", reason: "network", image: "registry.internal/web:1", to: "node-1" }))).toBe(true);
    expect(failureTitle(pull({ phase: "failed", reason: "not_found" }))).toBe("Image not found");
    expect(failureTitle(pull({ phase: "failed" }))).toBe("The pull failed");
  });
});

describe("a starting sandbox", () => {
  it("fills the trace only while downloading with every size known", () => {
    expect(bootProgress(undefined)).toBeUndefined();
    expect(bootProgress(pull({ doneBytes: 100, totalBytes: 400 }))).toBe(0.25);
    expect(bootProgress(pull({ doneBytes: 100, totalBytes: 400, layersUnknown: 1 }))).toBeUndefined();
    expect(bootProgress(pull({ phase: "resolving" }))).toBeUndefined();
    expect(bootProgress(pull({ phase: "extracting", doneBytes: 400, totalBytes: 400 }))).toBeUndefined();
    expect(bootProgress(pull({ cached: true, doneBytes: 1, totalBytes: 2 }))).toBeUndefined();
  });
  it("says bytes and speed in the total's unit, then what follows", () => {
    expect(bootLabel(pull({ doneBytes: 142e6, totalBytes: 380e6, bytesPerSec: 12e6 }))).toBe("142/380 MB · 12 MB/s");
    expect(bootLabel(pull({ doneBytes: 0.8e9, totalBytes: 1.2e9, bytesPerSec: 12e6 }))).toBe("0.8/1.2 GB · 12 MB/s");
    expect(bootLabel(pull({ doneBytes: 5e6, totalBytes: 380e6, layersUnknown: 2 }))).toBe("5/≥380 MB");
    expect(bootLabel(pull({ phase: "resolving" }))).toBe("Pulling the image…");
    expect(bootLabel(pull({ phase: "extracting" }))).toBe("Extracting…");
    expect(bootLabel(pull({ phase: "done" }))).toBe("Starting…");
    expect(bootLabel(pull({ phase: "resolving", cached: true }))).toBe("Starting…");
    expect(bootLabel(undefined)).toBe("Starting…");
  });
  it("formats boot times", () => {
    expect(bootTime(40)).toBe("40 ms");
    expect(bootTime(99)).toBe("99 ms");
    expect(bootTime(100)).toBe("0.1 s");
    expect(bootTime(1400)).toBe("1.4 s");
    expect(bootTime(38_000)).toBe("38 s");
    expect(bootTime(125_000)).toBe("2m 05s");
  });
});

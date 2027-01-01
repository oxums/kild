import { describe, expect, it } from "vitest";
import type { ImagePull } from "@/api/types";
import { bootLabel } from "./pull-format";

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

describe("a starting sandbox", () => {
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
});

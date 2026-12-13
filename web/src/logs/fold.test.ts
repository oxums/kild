import { describe, expect, it } from "vitest";
import { foldProgress } from "./fold";

const L = (text: string, stream = "build") => ({ text, stream, deploymentId: "d" });

describe("foldProgress", () => {
  it("folds mise's two-line progress block into its latest state", () => {
    const lines = [
      L("mise rust@1.84.0 info: downloading 6 components"),
      L("mise ██████████░░░░ 0/1 · 3.0s"),
      L("  rust@1.84.0  Downloading rustup-init  2.8s  30/30 kB · 11 kB/s"),
      L("mise ██████████░░░░ 0/1 · 6.0s"),
      L("  rust@1.84.0  Downloading rustup-init  5.8s  30/30 kB · 5 kB/s"),
      L("mise ███████████████ 1/1 · 9.0s"),
      L("error: failed to parse manifest"),
    ];
    expect(foldProgress(lines).map((l) => l.text)).toEqual([
      "mise rust@1.84.0 info: downloading 6 components",
      "mise ███████████████ 1/1 · 9.0s",
      "  rust@1.84.0  Downloading rustup-init  5.8s  30/30 kB · 5 kB/s",
      "error: failed to parse manifest",
    ]);
  });

  it("keeps repeated lines that are not progress", () => {
    const lines = [L("Compiling serde v1.0.1"), L("Compiling serde v1.0.2"), L("GET /health 200")];
    expect(foldProgress(lines)).toHaveLength(3);
  });

  it("never folds across streams", () => {
    expect(foldProgress([L("50% done", "build"), L("60% done", "system")])).toHaveLength(2);
  });
});

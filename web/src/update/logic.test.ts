import { describe, expect, it } from "vitest";
import { bareVersion, commandOf, digestOf, notesPreview, previousVersion, progressOf, stepIndex, viewOf } from "./logic";
import type { UpdateStatus } from "./types";

const base: UpdateStatus = {
  current: "0.2.0",
  channel: "stable",
  checkEnabled: true,
  available: false,
  history: [],
  dashboard: { enabled: true },
  source: "https://cdn.lu2000luk.com/kild",
  signature: "auto",
};

describe("update logic", () => {
  it("leads with the right view", () => {
    expect(viewOf(undefined)).toBe("unknown");
    expect(viewOf(base)).toBe("unknown");
    expect(viewOf({ ...base, checkedAt: "2026-12-13T10:00:00Z" })).toBe("uptodate");
    expect(viewOf({ ...base, available: true })).toBe("available");
    expect(viewOf({ ...base, pending: { id: "p", action: "update", requestedBy: "u", at: "" } })).toBe("running");
    const run = { id: "r", action: "update" as const, from: "0.2.0", step: "server" as const, startedAt: "", updatedAt: "", log: [] };
    expect(viewOf({ ...base, run: { ...run, phase: "running" } })).toBe("running");
    expect(viewOf({ ...base, run: { ...run, phase: "running" }, stale: true, available: true })).toBe("available");
    expect(viewOf({ ...base, run: { ...run, phase: "rolled_back" } })).toBe("failed");
    expect(viewOf({ ...base, run: { ...run, phase: "rolled_back" }, available: true }, "r")).toBe("available");
  });

  it("orders steps", () => {
    expect(stepIndex("preflight")).toBe(0);
    expect(stepIndex("swap")).toBe(4);
    expect(stepIndex("done")).toBe(7);
  });

  it("computes progress", () => {
    expect(progressOf(undefined)).toBeUndefined();
    const run = { id: "r", action: "update" as const, from: "a", step: "download" as const, phase: "running" as const, startedAt: "", updatedAt: "", log: [] };
    expect(progressOf({ ...run, progress: { done: 5 } })).toBeUndefined();
    expect(progressOf({ ...run, progress: { done: 5, total: 10 } })).toBe(0.5);
  });

  it("finds the command in a fix", () => {
    expect(commandOf("go back instead: sudo kild update rollback. To downgrade anyway: …")).toBe("sudo kild update rollback");
    expect(commandOf("enable it: sudo systemctl enable --now kild-update.path  (if it does not exist, rerun)")).toBe("sudo systemctl enable --now kild-update.path");
    expect(commandOf("nothing was lost. Read why (journalctl -u kild -n 100 --no-pager), report it")).toBe("journalctl -u kild -n 100 --no-pager");
    // Other init systems (D194).
    expect(commandOf("check it: rc-service kild status; then retry: sudo kild update")).toBe("rc-service kild status");
    expect(commandOf("start it: sudo sv up kild-update (if it does not exist, rerun the installer)")).toBe("sudo sv up kild-update");
    expect(commandOf("check for updates first")).toBeUndefined();
  });

  it("previews notes", () => {
    expect(notesPreview("## 0.3.0\n\n- a\n- b\n- c", 2)).toEqual({ lines: ["0.3.0", "- a"], more: true });
    expect(notesPreview(undefined, 3)).toEqual({ lines: [], more: false });
  });

  it("knows the rollback target", () => {
    const h = { id: "x", action: "update" as const, from: "0.1.0", to: "0.2.0", phase: "done" as const, startedAt: "" };
    expect(previousVersion({ ...base, history: [h] })).toBe("0.1.0");
    expect(previousVersion({ ...base, current: "0.3.0", history: [h] })).toBeUndefined();
  });
});

describe("versions", () => {
  it("drops the build digest for display", () => {
    expect(bareVersion("0.1.3-nightly.20261219+abc1234")).toBe("0.1.3-nightly.20261219");
    expect(digestOf("0.1.3+abc1234")).toBe("abc1234");
    expect(digestOf("0.1.3")).toBeUndefined();
  });
});

import { describe, expect, it } from "vitest";
import { branchOk, can, cutOff, defaultName, fromGiB, idleOf, leftText, logTone, nameOk, parsePositive, portHint, quotaBlock, quotaFill, quotaOf, quotaText, spinnerOf, stateLabel, stateTone, stepLabel, toGiB, type BoxLike } from "./logic";

const box = (p: Partial<BoxLike> = {}): BoxLike => ({
  state: "running",
  ownerId: "u1",
  sandboxId: "sbx_1",
  diskBytes: 10 * 1024 ** 3,
  ports: [{ editor: true, url: "https://e.example", openUrl: "https://e.example/?kild_token=t", state: "ready" }],
  ...p,
});
const owner = { id: "u1", manager: false };
const admin = { id: "u2", manager: true };
const other = { id: "u3", manager: false };

describe("dev box states", () => {
  it("labels and tones every state", () => {
    expect(stateLabel.setup_failed).toBe("Setup failed");
    expect(stateTone("running")).toBe("live");
    expect(stateTone("setting_up")).toBe("building");
    expect(stateTone("stopped")).toBe("paused");
    expect(stateTone("failed")).toBe("crashed");
  });
  it("draws trace while booting and classic while building an image", () => {
    expect(spinnerOf({ state: "creating", step: "boot" })).toBe("trace");
    expect(spinnerOf({ state: "setting_up", step: "clone" })).toBe("trace");
    expect(spinnerOf({ state: "setting_up", step: "build" })).toBe("classic");
    expect(spinnerOf({ state: "setting_up", step: "features" })).toBe("classic");
    expect(spinnerOf({ state: "stopping" })).toBe("classic");
    expect(spinnerOf({ state: "running" })).toBeNull();
    expect(spinnerOf({ state: "setup_failed" })).toBeNull();
  });
  it("tells the setup log's lines apart by the server's marks", () => {
    expect(["▸ Checking out acme/web.", "✓ Ready.", "✗ clone failed", "npm ERR! code ENOENT", "added 12 packages", "errors.go"].map(logTone)).toEqual(["step", "done", "error", "error", null, null]);
  });
  it("names setup steps", () => {
    expect(stepLabel("build")).toBe("Building the image");
    expect(stepLabel("postCreateCommand")).toBe("Running postCreateCommand");
    expect(stepLabel(undefined)).toBe("");
  });
});

describe("dev box actions", () => {
  it("lets the owner do everything on a running box", () => {
    const c = can(box(), owner);
    expect(c.open).toBe(false);
    expect(c.shell).toBe(false);
    expect(c.ssh).toBe(false);
    expect(c.stop).toBe(false);
    expect(c.rebuild).toBe(false);
    expect(c.delete).toBe(false);
    expect(c.start).toMatch(/not stopped/);
  });
  it("lets a project admin only stop and delete someone's box", () => {
    const c = can(box(), admin);
    expect(c.open).toMatch(/owner/);
    expect(c.shell).toMatch(/owner/);
    expect(c.start).toMatch(/owner/);
    expect(c.rebuild).toMatch(/owner/);
    expect(c.stop).toBe(false);
    expect(c.delete).toBe(false);
  });
  it("lets anyone else only look", () => {
    const c = can(box(), other);
    expect(Object.values(c).every((v) => typeof v === "string")).toBe(true);
  });
  it("follows the state", () => {
    expect(can(box({ state: "stopped" }), owner).start).toBe(false);
    expect(can(box({ state: "stopped" }), owner).open).toMatch(/Start it/);
    expect(can(box({ state: "stopped" }), owner).stop).toMatch(/not running/);
    expect(can(box({ state: "setting_up" }), owner).open).toMatch(/Wait/);
    expect(can(box({ state: "setup_failed" }), owner).start).toMatch(/Rebuild/);
    expect(can(box({ state: "setup_failed" }), owner).rebuild).toBe(false);
    // a failed setup keeps its sandbox: look inside, or stop it
    expect(can(box({ state: "setup_failed" }), owner)).toMatchObject({ shell: false, ssh: false, stop: false, open: expect.stringMatching(/Retry setup/) });
    expect(can(box({ state: "failed" }), owner)).toMatchObject({ shell: expect.any(String), ssh: expect.any(String), stop: expect.any(String) });
    expect(can(box({ state: "stopped" }), owner).ssh).toMatch(/Start it/);
    expect(can(box({ state: "stopping" }), owner).rebuild).toMatch(/Wait/);
    expect(can(box({ ports: [] }), owner).open).toMatch(/no port/);
    expect(can(box({ ports: [{ editor: true, state: "ready" }] }), owner).open).toMatch(/not ready/);
    const cut = box({ nodeName: "berlin", ports: [{ editor: true, url: "https://e", state: "error", message: "The server cannot reach berlin" }] });
    expect(can(cut, owner).open).toBe("The server cannot reach berlin");
    expect(can(cut, owner).shell).toBe(false);
    expect(cutOff(cut)).toBe("The server cannot reach berlin");
    expect(cutOff({ ...cut, state: "stopped" })).toBeUndefined();
    expect(can(box({ nodeName: "berlin" }), owner).open).toBe(false);
    expect(cutOff(box({ nodeName: "berlin" }))).toBeUndefined();
    // the list carries no openUrl (only GET /v1/devboxes/{id} does): the action fetches it
    expect(can(box({ ports: [{ editor: true, url: "https://e", state: "ready" }] }), owner).open).toBe(false);
  });
});

describe("idle countdown", () => {
  const now = Date.parse("2026-12-21T10:00:00Z");
  it("counts down to idleAt and warns when close", () => {
    const i = idleOf({ state: "running", idleAt: "2026-12-21T10:12:05Z" }, now, 5 * 60_000);
    expect(i).toEqual({ kind: "counting", ms: 725_000, text: "Stops in 12m 05s", soon: false });
    const s = idleOf({ state: "running", idleAt: "2026-12-21T10:04:00Z" }, now, 5 * 60_000);
    expect(s?.kind === "counting" && s.soon).toBe(true);
  });
  it("says stopping once past, and why it is not counting", () => {
    expect(idleOf({ state: "running", idleAt: "2026-12-21T09:59:00Z" }, now, 0)).toMatchObject({ text: "Stops in stopping", ms: 0 });
    expect(idleOf({ state: "running", idleReason: "terminal" }, now, 0)).toEqual({ kind: "kept", text: "Kept up: a terminal is open" });
    expect(idleOf({ state: "running", idleReason: "held" }, now, 0)?.text).toMatch(/held/);
    expect(idleOf({ state: "stopped", idleAt: "2026-12-21T10:12:05Z" }, now, 0)).toBeNull();
  });
  it("formats time left", () => {
    expect(leftText(45_000)).toBe("45s");
    expect(leftText(3_725_000)).toBe("1h 02m");
    expect(leftText(0)).toBe("stopping");
    expect(leftText(Number.NaN)).toBe("stopping");
  });
});

describe("quotas", () => {
  const items: BoxLike[] = [box(), box({ state: "stopped" }), box({ state: "setting_up" }), box({ ownerId: "u9" }), box({ state: "setup_failed" }), box({ state: "setup_failed", sandboxId: undefined })];
  it("counts only mine, like the server", () => {
    expect(quotaOf(items, "u1")).toEqual({ running: 3, total: 5, diskBytes: 50 * 1024 ** 3 });
  });
  it("says it as text and a fill", () => {
    expect(quotaText(1, 2, "running")).toBe("1 of 2 running");
    expect(quotaText(3, 0, "running")).toBe("3 running");
    expect(quotaFill(3, 2)).toBe(1);
    expect(quotaFill(1, 0)).toBe(0);
  });
  it("blocks a create with what, why and the fix", () => {
    expect(quotaBlock({ running: 2, total: 3, diskBytes: 0 }, { maxRunning: 2, maxTotal: 10 })).toMatch(/max_running.*Stop one/);
    expect(quotaBlock({ running: 0, total: 10, diskBytes: 0 }, { maxRunning: 2, maxTotal: 10 })).toMatch(/max_total.*Delete/);
    expect(quotaBlock({ running: 1, total: 1, diskBytes: 0 }, { maxRunning: 0, maxTotal: 0 })).toBeNull();
  });
});

describe("forms and ports", () => {
  it("parses sizes and names", () => {
    expect(toGiB(fromGiB(20))).toBe(20);
    expect(parsePositive("")).toBeUndefined();
    expect(parsePositive("2.5")).toBe(2.5);
    expect(parsePositive("-1")).toBe("bad");
    expect(parsePositive("x")).toBe("bad");
    expect(branchOk("feature/x")).toBe(true);
    expect(branchOk("a..b")).toBe(false);
    expect(branchOk("bad branch")).toBe(false);
    expect(nameOk("web main")).toBe(true);
    expect(nameOk("-bad")).toBe(false);
    expect(defaultName("acme/web", "main")).toBe("web main");
  });
  it("explains a port that is not listening", () => {
    expect(portHint("not_listening", 3000)).toMatch(/0\.0\.0\.0/);
  });
});

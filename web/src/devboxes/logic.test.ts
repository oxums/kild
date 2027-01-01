import { describe, expect, it } from "vitest";
import { can, type BoxLike } from "./logic";

const box = (p: Partial<BoxLike> = {}): BoxLike => ({
  state: "running",
  ownerId: "u1",
  sandboxId: "sbx_1",
  diskBytes: 10 * 1024 ** 3,
  ports: [{ editor: true, url: "https://e.example", openUrl: "https://e.example/?kild_token=t", state: "ready" }],
  ...p,
});
const admin = { id: "u2", manager: true };
const other = { id: "u3", manager: false };

describe("dev box actions", () => {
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
});

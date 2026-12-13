import { describe, expect, it } from "vitest";
import type { Volume } from "@/api/types";
import { attachRows, freeMountPath, mountPathError, nodeHeight } from "./attach";

const vol = (id: string): Volume => ({ id, name: id, usedBytes: 0, sizeBytes: 1, mountPath: `/${id}` });

describe("attachment tabs", () => {
  it("stacks one row per volume, in mount order", () => {
    const rows = attachRows([vol("a"), vol("b"), vol("c")], 0, 4);
    expect(rows.map((r) => (r.kind === "volume" ? r.volume.id : r.count))).toEqual(["a", "b", "c"]);
    expect(nodeHeight(108, 26, rows.length)).toBe(108 + 3 * 26);
  });
  it("collapses past the limit into one +N row (files from P2 count)", () => {
    const rows = attachRows([vol("a"), vol("b"), vol("c")], 3, 4);
    expect(rows.map((r) => (r.kind === "volume" ? r.volume.id : `+${r.count}`))).toEqual(["a", "b", "c", "+3"]);
    expect(attachRows([vol("a"), vol("b")], 0, 1)).toEqual([{ kind: "more", count: 2 }]);
  });
  it("height depends on the attachment list only, not on usage", () => {
    const loaded = attachRows([{ ...vol("a"), usedBytes: 9e9 }], 0, 4);
    expect(nodeHeight(108, 26, loaded.length)).toBe(nodeHeight(108, 26, attachRows([vol("a")], 0, 4).length));
    expect(nodeHeight(108, 26, 0)).toBe(108);
  });
  it("picks a free mount path", () => {
    expect(freeMountPath([], "/data")).toBe("/data");
    expect(freeMountPath(["/data", "/data-2"], "/data")).toBe("/data-3");
  });

  it("validates a mount path", () => {
    expect(mountPathError("/srv/media/", ["/data"], "web")).toBeUndefined();
    expect(mountPathError("data", [], "web")).toMatch(/Start the path with \//);
    expect(mountPathError("/", [], "web")).toMatch(/at \//);
    expect(mountPathError("/a/../etc", [], "web")).toMatch(/\.\./);
    expect(mountPathError("/data/", ["/data"], "web")).toBe("web already mounts a volume at /data");
  });
});

describe("volume sizes", () => {
  it("parses the setting, offers only growth and keeps the current pick", async () => {
    const { sizeChoices } = await import("./volume-sizes");
    const G = 2 ** 30;
    expect(sizeChoices("1, 5,10 x", 0)).toEqual([G, 5 * G, 10 * G]);
    expect(sizeChoices("1, 5, 10", 5 * G)).toEqual([10 * G]);
    expect(sizeChoices("1, 5", 0, 3 * G)).toEqual([G, 3 * G, 5 * G]);
  });
});

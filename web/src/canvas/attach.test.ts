import { describe, expect, it } from "vitest";
import type { FileView, Volume } from "@/api/types";
import { attachRows, freeMountPath, moreLabel, mountPathError, nodeHeight, usageLine, volumeUsage, type AttachRow } from "./attach";

const vol = (id: string): Volume => ({ id, name: id, usedBytes: 0, sizeBytes: 1, mountPath: `/${id}` });
const file = (id: string): FileView => ({ id, path: `/config/${id}`, name: id, source: "text", template: true, sealed: false, binary: false, mode: "0444", sizeBytes: 3 });
const label = (r: AttachRow) => (r.kind === "volume" ? r.volume.id : r.kind === "file" ? r.file.id : `+${r.count}`);

describe("attachment tabs", () => {
  it("stacks one row per volume, in mount order", () => {
    const rows = attachRows([vol("a"), vol("b"), vol("c")], 0, 4);
    expect(rows.map(label)).toEqual(["a", "b", "c"]);
    expect(nodeHeight(108, 26, rows.length)).toBe(108 + 3 * 26);
  });
  it("collapses past the limit into one +N row (files from P2 count)", () => {
    const rows = attachRows([vol("a"), vol("b"), vol("c")], 3, 4);
    expect(rows.map(label)).toEqual(["a", "b", "c", "+3"]);
    expect(attachRows([vol("a"), vol("b")], 0, 1)).toEqual([{ kind: "more", count: 2 }]);
  });
  it("stacks files after volumes and folds the rest into “+N files”", () => {
    const rows = attachRows([vol("a")], [file("x"), file("y"), file("z"), file("w")], 4);
    expect(rows.map(label)).toEqual(["a", "x", "y", "+2"]);
    expect(moreLabel(rows[3] as { count: number; files?: number })).toBe("+2 files");
    expect(attachRows([vol("a")], [file("x")], 4).map(label)).toEqual(["a", "x"]);
    expect(nodeHeight(108, 26, rows.length)).toBe(108 + 4 * 26);
  });
  it("says “more” when volumes are folded too", () => {
    const rows = attachRows([vol("a"), vol("b"), vol("c")], [file("x")], 2);
    expect(rows.map(label)).toEqual(["a", "+3"]);
    expect(moreLabel(rows[1] as { count: number; files?: number })).toBe("+3 more");
    expect(moreLabel({ count: 1, files: 1 })).toBe("+1 file");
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

describe("volume usage bar (Files tab)", () => {
  it("uses the volume's own size, or its group's shared max", () => {
    expect(volumeUsage({ usedBytes: 25, sizeBytes: 100 }, [])).toEqual({ used: 25, limit: 100, pct: 0.25, grouped: false, state: "measured" });
    expect(volumeUsage({ usedBytes: 5, sizeBytes: 0, sizeGroup: "g" }, [{ id: "g", usedBytes: 50, maxBytes: 200 }])).toEqual({ used: 50, limit: 200, pct: 0.25, grouped: true, state: "measured" });
    expect(volumeUsage({ usedBytes: 0, sizeBytes: 100, usage: "notDeployed" }, []).state).toBe("notDeployed");
    expect(volumeUsage({ usedBytes: 300, sizeBytes: 100 }, undefined).pct).toBe(1);
    expect(volumeUsage({ usedBytes: 3, sizeBytes: 0 }, undefined).pct).toBe(0);
  });
});

describe("volume usage line (canvas tab, Files tab)", () => {
  const G = 2 ** 30;
  it("shows measured usage against the limit, or the group", () => {
    expect(usageLine({ usedBytes: 2.7 * G, sizeBytes: 10 * G, usage: "measured" })).toEqual({ used: "2.7gb", rest: "/10gb", label: "2.7gb of 10gb used" });
    expect(usageLine({ usedBytes: 2.7 * G, sizeBytes: 10 * G })).toMatchObject({ used: "2.7gb", rest: "/10gb" }); // older servers: measured
    expect(usageLine({ usedBytes: 2.7 * G, sizeBytes: 0, usage: "measured" }, "media")).toMatchObject({ used: "2.7gb", rest: " · media" });
  });
  it("never shows a number for a volume with nothing on disk yet", () => {
    expect(usageLine({ usedBytes: 0, sizeBytes: 10 * G, usage: "notDeployed" })).toEqual({ used: "not deployed", rest: " · 10gb", label: "not deployed yet, 10gb limit" });
    expect(usageLine({ usedBytes: 0, sizeBytes: 0, usage: "notDeployed" }, "media").rest).toBe(" · media");
  });
  it("leaves the number out while measuring (a skeleton stands in)", () => {
    expect(usageLine({ usedBytes: 0, sizeBytes: 10 * G, usage: "unknown" })).toEqual({ used: null, rest: "/10gb", label: "measuring usage, 10gb limit" });
  });
});

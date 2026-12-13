import { describe, expect, it } from "vitest";
import { baseName, crumbs, emptySelection, filterRows, footer, joinKey, nameProblem, parentOf, parseExpiries, previewKind, select, selectAll, sortRows, step, toRows, type Row } from "./logic";
import type { BucketObject } from "./types";

const obj = (key: string, size = 1, lastModified = "2026-01-01T00:00:00Z"): BucketObject => ({ key, size, lastModified });
const names = (rows: Row[]) => rows.map((r) => r.name);

describe("prefixes", () => {
  it("builds breadcrumbs from the root", () => {
    expect(crumbs("")).toEqual([{ label: "", prefix: "" }]);
    expect(crumbs("a/b/")).toEqual([
      { label: "", prefix: "" },
      { label: "a", prefix: "a/" },
      { label: "b", prefix: "a/b/" },
    ]);
  });
  it("finds the parent and the base name", () => {
    expect(parentOf("a/b/")).toBe("a/");
    expect(parentOf("a/")).toBe("");
    expect(parentOf("")).toBe("");
    expect(baseName("a/b/c.txt")).toBe("c.txt");
    expect(baseName("a/b/")).toBe("b");
  });
  it("joins typed names and rejects bad ones", () => {
    expect(joinKey("a/", "new//", true)).toBe("a/new/");
    expect(joinKey("", " x.txt ")).toBe("x.txt");
    expect(nameProblem("  ")).toMatch(/Type a file name/);
    expect(nameProblem("/x")).toMatch(/leading/);
    expect(nameProblem("a//b")).toMatch(/Two slashes/);
    expect(nameProblem("a/../b")).toMatch(/can't be folder names/);
    expect(nameProblem("ok/name.txt")).toBeUndefined();
  });
});

describe("rows", () => {
  const rows = toRows("p/", ["p/img10/", "p/img2/", "p/img2/"], [obj("p/"), obj("p/b.txt", 30), obj("p/a.png", 10, "2026-02-01T00:00:00Z"), obj("p/C.json", 20)]);
  it("drops the folder's own marker and duplicates", () => {
    expect(names(rows)).toEqual(["img10", "img2", "b.txt", "a.png", "C.json"]);
  });
  it("sorts folders first, names naturally", () => {
    expect(names(sortRows(rows, { by: "name", dir: 1 }))).toEqual(["img2", "img10", "a.png", "b.txt", "C.json"]);
    expect(names(sortRows(rows, { by: "name", dir: -1 }))).toEqual(["img10", "img2", "C.json", "b.txt", "a.png"]);
    expect(names(sortRows(rows, { by: "size", dir: -1 }))).toEqual(["img2", "img10", "b.txt", "C.json", "a.png"]);
    expect(names(sortRows(rows, { by: "modified", dir: -1 })).slice(2)[0]).toBe("a.png");
    expect(names(sortRows(rows, { by: "type", dir: 1 })).slice(2)).toEqual(["C.json", "a.png", "b.txt"]);
  });
  it("filters by substring or glob, ignoring case", () => {
    expect(names(filterRows(rows, "IMG"))).toEqual(["img10", "img2"]);
    expect(names(filterRows(rows, "*.png"))).toEqual(["a.png"]);
    expect(names(filterRows(rows, "img?"))).toEqual(["img2"]);
    expect(filterRows(rows, " ")).toBe(rows);
  });
});

describe("selection", () => {
  const order = ["a", "b", "c", "d"];
  it("clicks, toggles and extends from the anchor", () => {
    let s = select(emptySelection(), order, "b", "only");
    s = select(s, order, "d", "range");
    expect([...s.keys]).toEqual(["b", "c", "d"]);
    s = select(s, order, "a", "range");
    expect([...s.keys]).toEqual(["a", "b"]);
    s = select(s, order, "d", "toggle");
    expect([...s.keys].sort()).toEqual(["a", "b", "d"]);
  });
  it("moves with arrows and clamps at the ends", () => {
    let s = step(emptySelection(), order, 1, false);
    expect(s.focus).toBe("a");
    s = step(s, order, -1, false);
    expect(s.focus).toBe("a");
    s = step(step(s, order, 1, true), order, 1, true);
    expect([...s.keys]).toEqual(["a", "b", "c"]);
    expect(selectAll(order).keys.size).toBe(4);
  });
});

describe("numbers and previews", () => {
  it("parses presign lifetimes", () => {
    expect(parseExpiries("15m, 1h, bad, 0d, 7D")).toEqual([
      { seconds: 900, label: "15 minutes" },
      { seconds: 3600, label: "1 hour" },
      { seconds: 604800, label: "7 days" },
    ]);
  });
  it("formats the canvas footer", () => {
    expect(footer({ objects: 3401, bytes: 1.2 * 2 ** 30, measuredAt: "" }, 10 * 2 ** 30)).toEqual({ used: "1.2gb", max: "/10gb", objects: "3,401 objects" });
    expect(footer({ objects: 1, bytes: 10, measuredAt: "" }, 0)).toEqual({ used: "10b", max: "", objects: "1 object" });
    expect(footer(undefined, 0).used).toBe("—");
  });
  it("picks a preview kind and refuses big files", () => {
    expect(previewKind("a.PNG", undefined, 1, 10)).toBe("image");
    expect(previewKind("x", "application/json", 1, 10)).toBe("json");
    expect(previewKind("notes.md", undefined, 1, 10)).toBe("text");
    expect(previewKind("a.png", undefined, 11, 10)).toBeNull();
    expect(previewKind("a.bin", "application/octet-stream", 1, 10)).toBeNull();
  });
});

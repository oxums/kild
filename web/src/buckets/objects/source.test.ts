import { describe, expect, it } from "vitest";
import type { ObjectPage } from "../types";
import { listFolder, reloadTargets, type ListPage } from "./source";

const obj = (key: string, size = 1) => ({ key, size, lastModified: "2026-01-01T00:00:00Z" });

describe("listFolder", () => {
  it("follows the cursor through every page and builds rows", async () => {
    const pages: Record<string, ObjectPage> = {
      "": { prefix: "a/", folders: ["a/x/"], objects: [obj("a/"), obj("a/1.txt")], next: "c1" },
      c1: { prefix: "a/", folders: ["a/y/", "a//"], objects: [obj("a/2.txt")] },
    };
    const calls: (string | undefined)[] = [];
    const list: ListPage = async (q) => (calls.push(q.after), pages[q.after ?? ""]!);
    const rows = await listFolder(list, "a/", 2);
    expect(calls).toEqual([undefined, "c1"]);
    // The folder's own marker and the empty-named "a//" are not rows.
    expect(rows.map((r) => [r.path, r.name, r.isDir])).toEqual([
      ["a/x/", "x", true],
      ["a/y/", "y", true],
      ["a/1.txt", "1.txt", false],
      ["a/2.txt", "2.txt", false],
    ]);
  });

  it("stops when aborted and refuses a cursor that doesn't move", async () => {
    const ctrl = new AbortController();
    const list: ListPage = async () => (ctrl.abort(), { prefix: "", folders: [], objects: [obj("x")], next: "n" });
    expect(await listFolder(list, "", 10, ctrl.signal)).toEqual([]);
    const stuck: ListPage = async () => ({ prefix: "", folders: [], objects: [], next: "same" });
    await expect(listFolder(stuck, "", 10)).rejects.toThrow(/repeated a page/);
  });
});

describe("reloadTargets", () => {
  it("re-lists each key's folder, or the nearest known one above", () => {
    const known = new Set(["a/", "a/b/"]);
    expect(reloadTargets(["a/b/c.txt", "a/b/d.txt", "x.txt", "a/new/deep/f", "a/b/"], (d) => known.has(d)).sort()).toEqual(["", "a/", "a/b/"]);
  });
});

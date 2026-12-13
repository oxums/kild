import { describe, expect, it } from "vitest";
import { uploadKey } from "../logic";
import { filesFromDrop } from "./upload";

// Minimal FileSystemEntry fakes: a directory's reader hands out its children once, then an empty batch.
const file = (name: string) => ({ isFile: true, isDirectory: false, name, file: (ok: (f: File) => void) => ok(new File(["x"], name)) });
const dir = (name: string, children: unknown[]) => ({
  isFile: false,
  isDirectory: true,
  name,
  createReader: () => {
    let done = false;
    return { readEntries: (ok: (e: unknown[]) => void) => ok(done ? [] : ((done = true), children)) };
  },
});
const drop = (entries: unknown[], files: File[] = []) =>
  ({ items: entries.map((e) => ({ kind: "file", webkitGetAsEntry: () => e })), files }) as unknown as DataTransfer;

describe("filesFromDrop", () => {
  it("walks dropped folders and keeps relative paths", async () => {
    const out = await filesFromDrop(drop([file("a.txt"), dir("site", [file("index.html"), dir("img", [file("logo.png")])])]));
    expect(out.map((f) => f.rel)).toEqual(["a.txt", "site/index.html", "site/img/logo.png"]);
    expect(out.map((f) => uploadKey("uploads/", f.file, f.rel))).toEqual(["uploads/a.txt", "uploads/site/index.html", "uploads/site/img/logo.png"]);
  });

  it("falls back to plain files when entries aren't available", async () => {
    const f = new File(["x"], "b.bin");
    const dt = { items: [{ kind: "file", webkitGetAsEntry: () => null }], files: [f] } as unknown as DataTransfer;
    expect((await filesFromDrop(dt)).map((x) => x.rel)).toEqual(["b.bin"]);
  });
});

import { describe, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import { baseName, cannotEdit, cannotOpen, clean, crumbs, filterEntries, foldersFor, join, nameProblem, octal, parentOf, parseOctal, previewKind, rwx, saveText, sortEntries, uploadChunked, type PutChunk } from "./logic";
import { mockFiles, resetMockFiles } from "./mock";
import { decorationOf, toItem } from "./rows";
import type { FileEntry } from "./types";

const fe = (name: string, o: Partial<FileEntry> = {}): FileEntry => ({ name, path: `/${name}`, size: 0, mode: 0o644, modeText: "-rw-r--r--", modifiedMs: 0, uid: 0, gid: 0, isDir: false, isLink: false, special: false, persistent: false, ...o });

describe("paths", () => {
  it("normalises", () => {
    expect(clean("")).toBe("/");
    expect(clean("a//b/./c/")).toBe("/a/b/c");
    expect(clean("/a/b/../../..")).toBe("/");
    expect(clean("\\app\\data")).toBe("/app/data");
    expect(join("/app", "x.txt")).toBe("/app/x.txt");
    expect(join("/", "../etc")).toBe("/etc");
    expect(parentOf("/a/b")).toBe("/a");
    expect(parentOf("/")).toBe("/");
    expect(baseName("/a/b.txt")).toBe("b.txt");
    expect(baseName("/")).toBe("/");
  });
  it("makes crumbs", () => {
    expect(crumbs("/app/data")).toEqual([
      { label: "/", path: "/" },
      { label: "app", path: "/app" },
      { label: "data", path: "/app/data" },
    ]);
  });
  it("checks names", () => {
    expect(nameProblem("")).toMatch(/Type/);
    expect(nameProblem("a/b")).toMatch(/“\/”/);
    expect(nameProblem("..")).toMatch(/reserved/);
    expect(nameProblem("x".repeat(256))).toMatch(/255/);
    expect(nameProblem("a", ["a"])).toMatch(/exists/);
    expect(nameProblem("a", ["a"], "a")).toBeUndefined();
    expect(nameProblem("ok.txt", ["a"])).toBeUndefined();
  });
  it("lists folders an upload needs, parents first", () => {
    expect(foldersFor("/app", ["x.txt", "site/css/a.css", "site/b.html"])).toEqual(["/app/site", "/app/site/css"]);
  });
});

describe("rows", () => {
  const rows = [fe("b10.log", { size: 5, modifiedMs: 3 }), fe("src", { isDir: true }), fe("b2.log", { size: 50, modifiedMs: 1 }), fe(".env", { size: 1, modifiedMs: 2 })];
  it("sorts folders first, names naturally", () => {
    expect(sortEntries(rows, { by: "name", dir: 1 }).map((r) => r.name)).toEqual(["src", ".env", "b2.log", "b10.log"]);
    expect(sortEntries(rows, { by: "name", dir: -1 }).map((r) => r.name)).toEqual(["src", "b10.log", "b2.log", ".env"]);
    expect(sortEntries(rows, { by: "size", dir: -1 }).map((r) => r.name)).toEqual(["src", "b2.log", "b10.log", ".env"]);
    expect(sortEntries(rows, { by: "modified", dir: 1 }).map((r) => r.name)).toEqual(["src", "b2.log", ".env", "b10.log"]);
  });
  it("filters by substring or glob, hiding dot files unless shown", () => {
    expect(filterEntries(rows, "", false).map((r) => r.name)).toEqual(["b10.log", "src", "b2.log"]);
    expect(filterEntries(rows, "", true)).toHaveLength(4);
    expect(filterEntries(rows, "B1", false).map((r) => r.name)).toEqual(["b10.log"]);
    expect(filterEntries(rows, "*.log", false).map((r) => r.name)).toEqual(["b10.log", "b2.log"]);
    expect(filterEntries(rows, "b?.log", false).map((r) => r.name)).toEqual(["b2.log"]);
  });
});

describe("permissions", () => {
  it("round-trips octal and rwx", () => {
    expect(octal(0o755)).toBe("755");
    expect(octal(0o4755)).toBe("4755");
    expect(parseOctal("0644")).toBe(0o644);
    expect(parseOctal("0o750")).toBe(0o750);
    expect(parseOctal("9")).toBeNull();
    expect(parseOctal("rwx")).toBeNull();
    expect(rwx(0o750)).toBe("rwxr-x---");
  });
});

describe("open and edit", () => {
  const t = { maxPreviewBytes: 100, maxEditBytes: 10, readOnly: false };
  it("knows what previews", () => {
    expect(previewKind("a.PNG")).toBe("image");
    expect(previewKind("doc.pdf")).toBe("pdf");
    expect(previewKind("Dockerfile")).toBe("text");
    expect(previewKind("nginx.conf")).toBe("text");
    expect(previewKind("app.bin")).toBeNull();
  });
  it("explains why not", () => {
    expect(cannotOpen(fe("mem", { special: true }), t)).toMatch(/never read/);
    expect(cannotOpen(fe("big.txt", { size: 101 }), t)).toMatch(/max_preview_bytes/);
    expect(cannotOpen(fe("a.txt", { size: 5 }), t)).toBeUndefined();
    expect(cannotEdit(fe("a.txt", { size: 11 }), t)).toMatch(/max_edit_bytes/);
    expect(cannotEdit(fe("a.txt"), { ...t, readOnly: true })).toMatch(/editor role/);
    expect(cannotEdit(fe("s", { sealed: true }), t)).toMatch(/sealed/);
    expect(cannotEdit(fe("a.txt", { size: 3 }), t)).toBeUndefined();
  });
});

describe("chunked upload", () => {
  const file = new Blob(["0123456789"]);
  const server = () => {
    let held = "";
    const calls: number[] = [];
    const put: PutChunk = async (body, o) => {
      calls.push(o.offset);
      if (o.offset !== held.length) throw Object.assign(new ApiError(409, "Resume", "", "offset_mismatch"), { uploadOffset: held.length });
      held = (o.offset ? held : "") + (await body.text());
      return fe("f", { size: held.length });
    };
    return { put, calls, held: () => held, setHeld: (s: string) => (held = s) };
  };

  it("sends every chunk in order", async () => {
    const s = server();
    const offsets: number[] = [];
    const e = await uploadChunked(s.put, file, { chunk: 4, overwrite: false, onOffset: (n) => offsets.push(n) });
    expect(s.calls).toEqual([0, 4, 8]);
    expect(offsets).toEqual([4, 8, 10]);
    expect(s.held()).toBe("0123456789");
    expect(e.size).toBe(10);
  });

  it("resumes from where the server is (Upload-Offset)", async () => {
    const s = server();
    s.setHeld("012345");
    // The client thinks it got to 4; the server has 6 bytes: carry on from 6.
    await uploadChunked(s.put, file, { chunk: 4, overwrite: false, start: 4 });
    expect(s.calls).toEqual([4, 6]);
    expect(s.held()).toBe("0123456789");
  });

  it("sends an empty file once", async () => {
    const s = server();
    await uploadChunked(s.put, new Blob([]), { chunk: 4, overwrite: true });
    expect(s.calls).toEqual([0]);
  });

  it("gives up on other errors and endless mismatches", async () => {
    await expect(uploadChunked(async () => Promise.reject(new ApiError(413, "Too large")), file, { chunk: 4, overwrite: false })).rejects.toThrow("Too large");
    const always = vi.fn(async () => Promise.reject(Object.assign(new ApiError(409, "Resume"), { uploadOffset: 0 })));
    await expect(uploadChunked(always, file, { chunk: 4, overwrite: false, maxResumes: 2 })).rejects.toThrow("Resume");
    expect(always).toHaveBeenCalledTimes(3);
  });
});

describe("save with conflict check (against the mock backend)", () => {
  it("saves, then reports a conflict when someone else wrote in between, and force overwrites", async () => {
    resetMockFiles();
    const api = mockFiles();
    const id = "res_web";
    const put = (body: Blob, o: { expectModifiedMs?: number; overwrite?: boolean }) => api.put(id, "/app/server.js", body, o);
    const first = await api.readText(id, "/app/server.js");
    const saved = await saveText(put, "mine 1", first.modifiedMs);
    expect(saved.kind).toBe("saved");
    // Someone else writes it.
    await api.put(id, "/app/server.js", new Blob(["theirs"]), { overwrite: true });
    const stale = saved.kind === "saved" ? saved.entry.modifiedMs : 0;
    const r = await saveText(put, "mine 2", stale);
    expect(r.kind).toBe("conflict");
    expect((await api.readText(id, "/app/server.js")).text).toBe("theirs");
    expect((await saveText(put, "mine 2", stale, true)).kind).toBe("saved");
    expect((await api.readText(id, "/app/server.js")).text).toBe("mine 2");
  });

  it("refuses to replace without overwrite, resumes chunked uploads, deletes with recursive", async () => {
    resetMockFiles();
    const api = mockFiles();
    const id = "vol_media";
    await expect(api.put(id, "/.keep", new Blob(["x"]))).rejects.toMatchObject({ status: 409, code: "exists" });
    await api.put(id, "/big.bin", new Blob(["abcd"]));
    await expect(api.put(id, "/big.bin", new Blob(["ef"]), { offset: 2 })).rejects.toMatchObject({ status: 409, uploadOffset: 4 });
    await uploadChunked((b, o) => api.put(id, "/big.bin", b, o), new Blob(["abcdefgh"]), { chunk: 3, overwrite: true, start: 4 });
    expect((await api.readText(id, "/big.bin")).text).toBe("abcdefgh");
    await expect(api.remove(id, "/uploads", false)).rejects.toMatchObject({ code: "not_empty" });
    await api.remove(id, "/uploads", true);
    expect((await api.list(id, "/")).entries.map((e) => e.name)).not.toContain("uploads");
  });
});

describe("tree rows", () => {
  it("makes paths relative to the browser's root, folders ending in /", () => {
    expect(toItem("/app", fe("data", { path: "/app/data", isDir: true })).path).toBe("data/");
    expect(toItem("/app", fe("x.ts", { path: "/app/src/x.ts" })).path).toBe("src/x.ts");
    expect(toItem("/", fe("etc", { path: "/etc", isDir: true })).path).toBe("etc/");
  });
  it("puts badges before size and age", () => {
    const d = decorationOf(fe("data", { isDir: true, mount: "volume", modifiedMs: Date.now(), persistent: true }));
    expect(d.text).toBe("volume · just now");
    expect(d.parts?.map((p) => p.text)).toEqual(["volume", "\u00a0·\u00a0", "just now"]);
    expect(d.title).toMatch(/survives redeploys/);
    expect(decorationOf(fe("a.txt", { size: 2048, modifiedMs: Date.now() })).text).toBe("2.0kb · just now");
  });
});

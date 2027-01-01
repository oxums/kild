import { describe, expect, it } from "vitest";
import type { Spec } from "./api";
import { addFiles, afterUpload, cleanSource, curlOf, fileBytes, fileOf, fileSize, isBinary, isDirty, removeFile, renameFile, switchSource } from "./logic";

const spec = (p: Partial<Spec> = {}): Spec => ({ http: { public: false }, limits: {}, permissions: {}, entry: "index.ts", files: [{ path: "index.ts", content: "x" }], ...p });

describe("functions logic", () => {
  it("tracks changes and moves the entry with renames", () => {
    const s = spec();
    expect(isDirty(s, { ...s, tier: "isolate", schedules: [] })).toBe(false);
    expect(isDirty({ ...s, http: { public: true } }, s)).toBe(true);
    const r = renameFile(s, "index.ts", "main.ts");
    expect(r.entry).toBe("main.ts");
    expect(removeFile({ ...r, files: [...r.files!, { path: "b.ts", content: "" }] }, "main.ts").entry).toBe("b.ts");
  });

  it("writes curl lines", () => {
    const fn = { spec: spec(), publicPath: "/fn/r1/", invokePath: "/v1/functions/r1/invoke/" };
    expect(curlOf(fn, "https://k.dev", "POST", "/x", "it's")).toBe(
      "curl -X POST -H \"Authorization: Bearer $KILD_TOKEN\" --data-raw 'it'\\''s' 'https://k.dev/v1/functions/r1/invoke/x'",
    );
    expect(curlOf({ ...fn, spec: spec({ http: { public: true } }) }, "https://k.dev")).toBe("curl 'https://k.dev/fn/r1/'");
  });

  it("keeps every kind's fields while switching, and saves only the chosen kind's", () => {
    const git = { kind: "git" as const, repo: "github.com/acme/edge", path: "app.wasm" };
    const oci = { ...switchSource(git, "oci"), ref: " ghcr.io/acme/hello:1 " };
    expect(cleanSource(oci)).toEqual({ kind: "oci", ref: "ghcr.io/acme/hello:1" });
    expect(cleanSource(switchSource(oci, "git"))).toEqual(git);
    expect(cleanSource(switchSource(oci, "manual"))).not.toHaveProperty("ref");
    expect(cleanSource(undefined)).toEqual({ kind: "manual" });
  });

  it("joins a new component to unsaved edits, unless more changed", () => {
    const wasm = (d: string, p: Partial<Spec> = {}) => spec({ files: undefined, entry: undefined, artifact: { digest: `sha256:${d}`, manifest: `sha256:m${d}` }, ...p });
    const draft = wasm("a", { schedules: [{ cron: "@daily" }] });
    const merged = afterUpload(draft, wasm("a"), wasm("b"));
    expect(merged?.artifact?.digest).toBe("sha256:b");
    expect(merged?.schedules).toEqual([{ cron: "@daily" }]);
    expect(afterUpload(draft, wasm("a"), wasm("b", { http: { public: true } }))).toBeUndefined();
    expect(afterUpload(draft, wasm("a"), wasm("a"))).toBe(draft); // the same bytes again
    // an upload that also took the function off its source, and one that replaced files
    expect(afterUpload(draft, spec({ files: undefined, entry: undefined, source: { kind: "git", repo: "a/b" } }), wasm("b"))?.source).toBeUndefined();
    expect(afterUpload(spec({ limits: { timeoutMs: 5 } }), spec(), wasm("b"))).toMatchObject({ limits: { timeoutMs: 5 }, files: undefined });
    // files edited by someone else are never merged
    expect(afterUpload(spec({ limits: { timeoutMs: 5 } }), spec(), spec({ files: [{ path: "index.ts", content: "y" }] }))).toBeUndefined();
  });

  it("keeps binary files as base64 and text as text", () => {
    const wasm = fileOf("add.wasm", new Uint8Array([0, 97, 115, 109, 1, 0, 0, 0]));
    expect(wasm).toEqual({ path: "add.wasm", content: "AGFzbQEAAAA=", encoding: "base64" });
    expect(isBinary(wasm)).toBe(true);
    expect([...fileBytes(wasm)]).toEqual([0, 97, 115, 109, 1, 0, 0, 0]);
    expect(fileSize(wasm)).toBe(8);
    expect(fileOf("a.ts", new TextEncoder().encode("é"))).toEqual({ path: "a.ts", content: "é" });
    expect(fileOf("x.bin", new Uint8Array([0xff, 0xfe])).encoding).toBe("base64");
    expect(fileSize({ path: "a.ts", content: "é" })).toBe(2);
  });

  it("adds uploads, replacing by path, and never makes a binary file the entry", () => {
    const wasm = { path: "add.wasm", content: "AA==", encoding: "base64" as const };
    const s = addFiles(spec({ entry: undefined, files: [] }), [wasm, { path: "index.ts", content: "y" }]);
    expect(s.entry).toBe("index.ts");
    expect(addFiles(spec(), [{ path: "index.ts", content: "z" }]).files).toEqual([{ path: "index.ts", content: "z" }]);
    expect(removeFile({ ...s, files: [wasm, ...s.files!], entry: "index.ts" }, "index.ts").entry).toBe("add.wasm");
    expect(removeFile({ ...s, files: [wasm, { path: "a.ts", content: "" }, { path: "index.ts", content: "" }] }, "index.ts").entry).toBe("a.ts");
  });
});

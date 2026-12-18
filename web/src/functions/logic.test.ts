import { describe, expect, it } from "vitest";
import type { Spec } from "./api";
import { addFiles, curlOf, fileBytes, fileOf, fileSize, freshName, isBinary, isDirty, langOf, originLabel, parseHeaders, parseMessages, pathError, prepend, queueNameError, removeFile, renameFile, sourceErrors, sourceKind, toneOf, triggersOf } from "./logic";

const spec = (p: Partial<Spec> = {}): Spec => ({ http: { public: false }, limits: {}, permissions: {}, entry: "index.ts", files: [{ path: "index.ts", content: "x" }], ...p });

describe("functions logic", () => {
  it("knows languages", () => {
    expect(langOf("a/b.mts")).toBe("ts");
    expect(langOf("main.py")).toBe("py");
    expect(langOf("package.json")).toBe("json");
    expect(langOf("README")).toBe("text");
  });

  it("checks file names like the server", () => {
    const files = spec().files!;
    expect(pathError("lib/util.ts", files)).toBeUndefined();
    expect(pathError("/abs.ts", files)).toMatch(/relative/);
    expect(pathError("a/../b.ts", files)).toMatch(/clean/);
    expect(pathError("a\\b.ts", files)).toMatch(/\//);
    expect(pathError("index.ts", files)).toMatch(/exists/);
    expect(pathError("index.ts", files, "index.ts")).toBeUndefined();
    expect(pathError("a b.ts", files)).toMatch(/letters/);
    expect(freshName(files, "main.py")).toBe("util.py");
    expect(freshName([...files, { path: "util.ts", content: "" }], "index.ts")).toBe("util-2.ts");
  });

  it("tracks changes and moves the entry with renames", () => {
    const s = spec();
    expect(isDirty(s, { ...s, tier: "isolate", schedules: [] })).toBe(false);
    expect(isDirty({ ...s, http: { public: true } }, s)).toBe(true);
    const r = renameFile(s, "index.ts", "main.ts");
    expect(r.entry).toBe("main.ts");
    expect(removeFile({ ...r, files: [...r.files!, { path: "b.ts", content: "" }] }, "main.ts").entry).toBe("b.ts");
  });

  it("parses test inputs", () => {
    expect(parseHeaders("A: 1\nnope\nB:  two ")).toEqual({ A: "1", B: "two" });
    expect(parseMessages('[{"a":1}, 2]').messages).toEqual([{ a: 1 }, 2]);
    expect(parseMessages('{"a":1}\nhello').messages).toEqual([{ a: 1 }, "hello"]);
    expect(parseMessages("[1,").error).toMatch(/JSON/);
    expect(parseMessages(" ").error).toBeTruthy();
  });

  it("tones, prepends and lists triggers", () => {
    expect(toneOf({ status: 200 })).toBe("ok");
    expect(toneOf({ status: 404 })).toBe("warn");
    expect(toneOf({ status: 200, error: "x" })).toBe("error");
    expect(toneOf({ status: 0 })).toBe("error");
    const inv = (id: string) => ({ id, functionId: "f", trigger: "http", status: 200, durationMs: 1, at: "" }) as never;
    expect(prepend([inv("a"), inv("b")], inv("b"), 5).map((x) => x.id)).toEqual(["b", "a"]);
    expect(prepend([inv("a")], inv("c"), 1).map((x) => x.id)).toEqual(["c"]);
    expect(triggersOf(spec({ queues: [{ queue: "q" }] }))).toEqual(["http", "queue"]);
    expect(queueNameError("Bad")).toBeTruthy();
    expect(queueNameError("email.send")).toBeUndefined();
  });

  it("writes curl lines", () => {
    const fn = { spec: spec(), publicPath: "/fn/r1/", invokePath: "/v1/functions/r1/invoke/" };
    expect(curlOf(fn, "https://k.dev", "POST", "/x", "it's")).toBe(
      "curl -X POST -H 'Authorization: Bearer $KILD_TOKEN' --data-raw 'it'\\''s' 'https://k.dev/v1/functions/r1/invoke/x'",
    );
    expect(curlOf({ ...fn, spec: spec({ http: { public: true } }) }, "https://k.dev")).toBe("curl 'https://k.dev/fn/r1/'");
  });

  it("checks function sources like the server (D121)", () => {
    expect(sourceKind(undefined)).toBe("manual");
    expect(sourceKind({ kind: "git" })).toBe("git");
    expect(sourceErrors({ kind: "manual" })).toEqual({});
    expect(sourceErrors({ kind: "git", repo: "" }).repo).toMatch(/repository/);
    expect(sourceErrors({ kind: "git", repo: "a/b", path: "src/../x.ts" }).path).toMatch(/clean/);
    expect(sourceErrors({ kind: "git", repo: "a/b", path: "/workers/hello.ts/" })).toEqual({});
    expect(sourceErrors({ kind: "git", repo: "a/b", path: "src/*.ts" }).path).toMatch(/\*/);
    expect(sourceErrors({ kind: "build", repo: "a/b" }).path).toMatch(/dist/);
    expect(sourceErrors({ kind: "build", repo: "a/b", path: "dist", entry: "../x.js" }).entry).toMatch(/relative/);
  });

  it("labels where fetched code came from", () => {
    const o = { kind: "git" as const, repo: "https://github.com/acme/edge", branch: "main", path: "workers/hello.ts", fetchedAt: "2026-01-01T00:00:00Z" };
    expect(originLabel({ ...o, commit: "1a2b3c4d5e6f" })).toBe("github.com/acme/edge@1a2b3c4: workers/hello.ts");
    expect(originLabel({ ...o, path: "" })).toBe("github.com/acme/edge@main: /");
  });

  it("treats a manual source as no source when comparing", () => {
    expect(isDirty(spec({ source: { kind: "manual" } }), spec())).toBe(false);
    expect(isDirty(spec({ source: { kind: "git", repo: "a/b" } }), spec())).toBe(true);
    expect(isDirty(spec({ origin: { kind: "git", repo: "a/b", fetchedAt: "" } }), spec())).toBe(false);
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

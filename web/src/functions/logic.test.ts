import { describe, expect, it } from "vitest";
import type { Spec } from "./api";
import { curlOf, freshName, isDirty, langOf, parseHeaders, parseMessages, pathError, prepend, queueNameError, removeFile, renameFile, toneOf, triggersOf } from "./logic";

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
});

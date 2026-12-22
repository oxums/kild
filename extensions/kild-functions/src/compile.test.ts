import { expect, test } from "bun:test";
import { CUT_OFF, filesNow, isCompiled, placeProblems, readCompile, resultLine, runningText, megabytes, type CompileEvent, type Diagnostic } from "./compile";

const stream = (...parts: string[]) =>
  new ReadableStream<Uint8Array>({
    start(c) {
      for (const p of parts) c.enqueue(new TextEncoder().encode(p));
      c.close();
    },
  });

test("readCompile: split chunks, blank lines, the result last", async () => {
  const seen: CompileEvent[] = [];
  const r = await readCompile(stream(`{"type":"state","sta`, `te":"building"}\n\n`, `{"type":"result","result":{"id":"1","outcome":"ok","diagnostics":null,"durationMs":3200,"artifact":{"size":1468006}}}`), (e) => seen.push(e));
  expect(seen).toEqual([{ type: "state", state: "building" }]);
  expect(resultLine(r, megabytes)).toEqual({ tone: "ok", text: "Compiled in 3.2 s, 1.4 MB" });
});

test("readCompile: a cut-off answer is a failed compile", async () => {
  const r = await readCompile(stream(`{"type":"log","text":"x"}\n{"type":"res`), () => {});
  expect(r).toMatchObject({ outcome: "failed", message: CUT_OFF });
});

test("isCompiled: files with a language on a runner of components", () => {
  const files = [{ path: "a", content: "" }];
  expect(isCompiled({ preset: "rust", files })).toBe(true);
  expect(isCompiled({ files })).toBe(false);
  expect(isCompiled({ preset: "go", tier: "process", files })).toBe(false);
  expect(isCompiled({ preset: "rust", artifact: { digest: "d" } })).toBe(false);
});

test("filesNow: unsaved text wins, binary files stay", () => {
  const saved = [
    { path: "a", content: "1" },
    { path: "b", content: "AA==", encoding: "base64" as const },
  ];
  expect(filesNow(saved, new Map([["a", "2"], ["b", "x"], ["new", "y"]]))).toEqual([{ path: "a", content: "2" }, saved[1]!]);
});

test("placeProblems: from 1 to 0, and the entry file for what has no place", () => {
  const e = (p: Partial<Diagnostic>): Diagnostic => ({ severity: "error", message: "bad", ...p });
  const got = placeProblems([e({ file: "b", line: 2, column: 3, endLine: 2, endColumn: 6 }), e({ file: "b", line: 4, column: 1 }), e({ file: "gen.rs", line: 9, generated: true }), e({})], ["a", "b"], "a");
  expect(got.get("b")!.map((p) => p.range)).toEqual([[1, 2, 1, 5], [3, 0, 3, 0]]);
  expect(got.get("a")!.map((p) => [p.message, p.range[0]])).toEqual([["In generated code: bad", 0], ["bad", 0]]);
});

test("runningText: percent only while it says something", () => {
  expect(runningText({}, 1500)).toBe("Compiling · 1 s");
  expect(runningText({ text: "Getting Rust", done: 42, total: 100 }, 61_000)).toBe("Getting Rust 42% · 1 min");
  expect(runningText({ text: "Getting Rust", done: 100, total: 100 }, 0)).toBe("Getting Rust · 0 s");
});

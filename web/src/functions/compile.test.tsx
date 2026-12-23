// Compiling from the editor: the stream, the words, where the problems are after
// more typing, and the Code tab as a person uses it on the mock.
import { forEachDiagnostic } from "@codemirror/lint";
import { EditorState } from "@codemirror/state";
import { QueryClientProvider } from "@tanstack/react-query";
import { MotionGlobalConfig } from "motion/react";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setApi, type KildApi } from "@/api/api";
import type { Resource } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { ConfirmHost } from "@/ui/confirm";
import { functionsApi, setFunctionsApi, type FunctionRunnerView, type Spec } from "./api";
import { cancelCompile, qkc, toolchainAction } from "./compile";
import { countsByFile, exportKeys, firstProblem, groupImports, groupProblems, progressOf, saveAction, toolchainLook, type Toolchain } from "./compile-logic";
import { CUT_OFF, diagnosticText, failedResult, jsonLines, readCompile, resultLine, seconds, type CompileEvent, type CompileResult, type Component, type Diagnostic } from "./compile-stream";
import { FunctionTab } from "./FunctionTab";
import { ImportsPanel } from "./ImportsPanel";
import { compiles, withComponent, withStarter } from "./logic";
import { changeBetween, placeIn, rangeOf, sentField, showMarks, startSince, type CompileMarks } from "./marks";
import { mockFunctions } from "./mock";
import { mockComponent } from "./mock-compile";
import { workcopyApi } from "./workcopy";

// CodeMirror measures its text, which jsdom can't: the marks are tested on its state below.
vi.mock("./CodeEditor", () => ({
  default: ({ path, value, onChange, jump }: { path: string; value: string; onChange(v: string): void; jump?: { to: Diagnostic } }) => (
    <textarea aria-label={path} data-jump={jump?.to.line} value={value} onChange={(e) => onChange(e.target.value)} />
  ),
}));
vi.mock("./ConnectionsPanel", () => ({ ConnectionsPanel: () => null }));
vi.mock("@/nodes/queries", async (original) => ({ ...(await original<object>()), useIsAdmin: () => true }));

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
MotionGlobalConfig.skipAnimations = true;

const error = (p: Partial<Diagnostic> = {}): Diagnostic => ({ severity: "error", message: "bad", ...p });
const done = (p: Partial<CompileResult> = {}): CompileResult => ({ id: "c", outcome: "ok", diagnostics: [], durationMs: 3200, ...p });
const mb = (n: number) => `${(n / 1e6).toFixed(1)} MB`;

describe("the stream", () => {
  const stream = (...parts: (string | Uint8Array)[]) =>
    new ReadableStream<Uint8Array>({
      start(c) {
        for (const p of parts) c.enqueue(typeof p === "string" ? new TextEncoder().encode(p) : p);
        c.close();
      },
    });

  it("reads lines that come in pieces, also through a letter, and skips empty ones", async () => {
    const bytes = new TextEncoder().encode(`{"type":"log","text":"größe"}\n\n{"type":"result","result":{"id":"1","outcome":"ok","diagnostics":null,"durationMs":5}}`);
    const cut = bytes.indexOf(0xc3) + 1; // inside the two bytes of ö
    const seen: CompileEvent[] = [];
    const r = await readCompile(stream(`{"type":"state","st`, `ate":"building"}\n`, "\n", bytes.slice(0, cut), bytes.slice(cut)), (e) => seen.push(e));
    expect(seen).toEqual([{ type: "state", state: "building" }, { type: "log", text: "größe" }]);
    expect(r).toMatchObject({ outcome: "ok", diagnostics: [] });
  });

  it("makes a cut-off answer a failed compile that says so", async () => {
    expect(await readCompile(stream(`{"type":"state","state":"building"}\n{"type":"resu`), () => {})).toMatchObject({ outcome: "failed", message: CUT_OFF });
    const broken = new ReadableStream<Uint8Array>({ start: (c) => c.error(new TypeError("network error")) });
    expect(await readCompile(broken, () => {})).toMatchObject({ outcome: "failed", message: CUT_OFF });
  });

  it("throws only when it was stopped", async () => {
    const stopped = new ReadableStream<Uint8Array>({ start: (c) => c.error(new DOMException("stopped", "AbortError")) });
    await expect(readCompile(stopped, () => {})).rejects.toMatchObject({ name: "AbortError" });
  });

  it("skips a line that is not JSON", () => {
    const got: unknown[] = [];
    const l = jsonLines((v) => got.push(v));
    l.push("<html>\n1\n2");
    l.end();
    expect(got).toEqual([1, 2]);
  });
});

describe("the result line", () => {
  it.each([
    [done({ artifact: { digest: "", manifest: "", size: 1.4e6 } }), "ok", "Compiled in 3.2 s, 1.4 MB"],
    [done({ cached: true }), "ok", "Nothing changed since the last compile"],
    [done({ diagnostics: [{ severity: "warning", message: "" }] }), "warning", "Compiled in 3.2 s, 1 warning"],
    [done({ outcome: "errors", diagnostics: [error(), error(), { severity: "warning", message: "" }] }), "error", "2 errors, 1 warning"],
    [done({ outcome: "errors", diagnostics: [error()], more: 7 }), "error", "1 error, 7 more"],
    [failedResult("No memory. Raise the limit."), "error", "No memory. Raise the limit."],
    [done({ outcome: "superseded" }), "quiet", "A newer compile took over"],
    [done({ outcome: "cancelled" }), "quiet", "Stopped"],
  ])("%#", (r, tone, text) => expect(resultLine(r, mb)).toEqual({ tone, text }));

  it("writes time and a problem to paste", () => {
    expect([40, 9949, 9960, 42_400, 125_000].map(seconds)).toEqual(["0.0 s", "9.9 s", "10 s", "42 s", "2 min 5 s"]);
    expect(diagnosticText(error({ file: "src/lib.rs", line: 4, column: 9, code: "E0425", hint: "Import it." }))).toBe("src/lib.rs:4:9: error E0425: bad\n  Import it.");
    expect(diagnosticText(error({ file: "gen.rs", line: 1, generated: true }))).toBe("in generated code: error: bad");
  });
});

describe("the marks", () => {
  const text = "let a = 1;\nlet b = oops;\nend\n";
  const d = error({ file: "a.ts", line: 2, column: 9, endLine: 2, endColumn: 13 });
  const sent = new Map([["a.ts", text]]);
  const marks = (s: EditorState) => {
    const out: string[] = [];
    forEachDiagnostic(s, (_, from, to) => out.push(s.sliceDoc(from, to)));
    return out;
  };
  const started: CompileMarks = { seq: 1, sent };
  const ended = (diagnostics: Diagnostic[]): CompileMarks => ({ seq: 1, sent, shown: { seq: 1, sent, diagnostics } });
  const editor = (doc = text) => {
    const s = EditorState.create({ doc, extensions: [sentField] });
    return s.update(startSince(s, "a.ts", started)).state;
  };

  it("follow their code through edits made while it compiled, and after", () => {
    let s = editor();
    s = s.update({ changes: { from: 0, insert: "// new\n" } }).state;
    s = s.update({ changes: { from: s.doc.toString().indexOf("let b"), insert: "  " } }).state;
    s = s.update(showMarks(s, "a.ts", ended([d]))).state;
    expect(marks(s)).toEqual(["oops"]);
    s = s.update({ changes: { from: 0, insert: "more\n" } }).state;
    expect(marks(s)).toEqual(["oops"]);
    expect(placeIn(s, d)).toBe(s.doc.toString().indexOf("oops"));
  });

  it("go with code that was deleted, and are replaced by the next result", () => {
    let s = editor();
    const from = text.indexOf("oops");
    s = s.update({ changes: { from, to: from + 4 } }).state;
    expect(marks(s.update(showMarks(s, "a.ts", ended([d]))).state)).toEqual([]);
    s = editor();
    s = s.update(showMarks(s, "a.ts", ended([d]))).state;
    s = s.update(showMarks(s, "a.ts", ended([error({ file: "a.ts", line: 1, column: 5 })]))).state;
    expect(marks(s)).toEqual(["a"]);
    expect(marks(s.update(showMarks(s, "a.ts", ended([error({ file: "a.ts", line: 1, generated: true }), error()]))).state)).toEqual([]);
  });

  it("take text that was already changed when its editor opened", () => {
    let s = EditorState.create({ doc: `x\n${text}`, extensions: [sentField] });
    s = s.update(startSince(s, "a.ts", ended([d]))).state;
    expect(marks(s.update(showMarks(s, "a.ts", ended([d]))).state)).toEqual(["oops"]);
  });

  it("count columns in UTF-16 units and stay inside the text", () => {
    const at = (doc: string, p: Partial<Diagnostic>) => {
      const s = EditorState.create({ doc });
      const r = rangeOf(s.doc, error(p));
      return r && s.sliceDoc(r.from, r.to);
    };
    expect(at('"😀" + x1y', { line: 1, column: 8 })).toBe("x1y");
    expect(at("  a b", { line: 1 })).toBe("a b");
    expect(at("ab", { line: 1, column: 99 })).toBe("b");
    expect(at("ab", { line: 99, column: 1 })).toBe("ab");
    expect(at("ab\ncd", { line: 1, column: 2, endLine: 2, endColumn: 2 })).toBe("b\nc");
    expect(at("", { line: 1, column: 1 })).toBe("");
    expect(at("ab", {})).toBeUndefined();
  });

  it("finds the one change between two texts, whatever their line breaks", () => {
    expect(changeBetween("a\r\nb\r\n", "a\nb\n").empty).toBe(true);
    const doc = EditorState.create({ doc: "aXb" }).doc;
    expect(changeBetween("aXb", "aYYb").apply(doc).toString()).toBe("aYYb");
    expect(changeBetween("aa", "aaa").newLength).toBe(3);
  });
});

describe("the rules", () => {
  it("picks what Ctrl+S does", () => {
    expect(saveAction(false, true, true)).toBe("compile");
    expect(saveAction(true, true, true)).toBe("deploy");
    expect(saveAction(false, true, false)).toBe("deploy");
    expect(saveAction(false, false, true)).toBe("deploy");
    expect(saveAction(true, false, true)).toBe("deploy");
  });

  it("says what a toolchain is doing", () => {
    const t = (p: Partial<Toolchain>): Toolchain => ({ language: "rust", label: "Rust", runtime: "rust 1.100", state: "missing", sizeBytes: 100 << 20, ...p });
    expect(toolchainLook(t({}))).toEqual({ status: "About 100mb to download, once", action: "Get" });
    expect(toolchainLook(t({ state: "getting", doneBytes: 0 }))).toMatchObject({ status: "Starting the download", spoken: "Starting the download" });
    expect(toolchainLook(t({ state: "getting", doneBytes: 0 })).progress).toBeUndefined();
    expect(toolchainLook(t({ state: "getting", doneBytes: 25 << 20, totalBytes: 100 << 20 }))).toMatchObject({ progress: 0.25, spoken: "25 percent" });
    expect(toolchainLook(t({ state: "getting", doneBytes: 100 << 20, totalBytes: 100 << 20 }))).toMatchObject({ status: "Setting it up" });
    expect(toolchainLook(t({ state: "ready" })).status).toBe("Ready, 100mb on the disk");
    expect(toolchainLook(t({ state: "failed" })).action).toBe("Retry");
    expect(progressOf(5, 0)).toBeUndefined();
  });

  it("groups problems by file in the list's order, and what has no place last", () => {
    const ds = [error(), error({ file: "b.ts" }), error({ file: "a.ts", severity: "warning" }), error({ file: "gen.ts", generated: true }), error({ file: "b.ts", severity: "warning" })];
    expect(groupProblems(ds, ["a.ts", "b.ts"]).map((g) => [g.title, g.items.length])).toEqual([["a.ts", 1], ["b.ts", 2], ["The component", 1], ["In generated code", 1]]);
    expect([...countsByFile(ds)]).toEqual([["b.ts", { errors: 1, warnings: 1 }], ["a.ts", { errors: 0, warnings: 1 }]]);
    expect(firstProblem(ds)).toBe(ds[1]);
    expect(firstProblem([error()])).toBeUndefined();
  });

  it("groups imports in plain words, what is missing first", () => {
    const c = mockComponent([{ path: "a", content: "missing import" }]);
    expect(groupImports(c).map((g) => [g.label, g.state, g.names.length])).toEqual([["Machine learning", "missing", 1], ["HTTP requests", "ok", 1], ["Clock", "ok", 2], ["Random numbers", "ok", 1], ["Files", "denied", 1]]);
    expect(exportKeys(c)).toEqual(["http", "schedule"]);
  });

  it("knows which functions Kild compiles", () => {
    const wasm = { artifacts: true, presets: ["rust"] } as FunctionRunnerView;
    const spec = { preset: "rust", entry: "a", files: [{ path: "a", content: "" }] } as Spec;
    expect(compiles(wasm, spec)).toBe(true);
    expect(compiles(undefined, spec)).toBe(false);
    expect(compiles({ ...wasm, presets: undefined }, spec)).toBe(false);
    expect(compiles(wasm, { ...spec, tier: "process" })).toBe(false); // a container's Rust is another program
    const up = withComponent(spec, { digest: "d", manifest: "m" });
    expect(compiles(wasm, up)).toBe(false);
    expect(compiles(wasm, withStarter({ ...up, tier: "process" }, "rust", { entry: "b", files: [{ path: "b", content: "" }] }))).toBe(true);
  });
});

describe("the Code tab", { timeout: 20_000 }, () => {
  let api: ReturnType<typeof mockFunctions>;
  let el: HTMLDivElement;
  let root: Root;
  const settle = async (ms = 0) => act(async () => new Promise((r) => setTimeout(r, ms)));
  /** In steps: React draws only when an act ends. */
  const until = async (f: () => void) => {
    for (let n = 0; ; n++) {
      try {
        return f();
      } catch (e) {
        if (n > 100) throw e;
      }
      await settle(50);
    }
  };
  const button = (name: string) => [...document.querySelectorAll("button")].filter((b) => b.textContent === name || b.getAttribute("aria-label") === name).at(-1);
  const click = async (name: string) => {
    await until(() => expect(button(name)).toBeDefined());
    await act(async () => button(name)!.click());
    await settle();
  };
  const text = () => el.textContent ?? "";
  /** The editor, named by its file; the Test part has a text box too, and is there first. */
  const area = () => el.querySelector<HTMLTextAreaElement>("textarea[aria-label*='.']")!;
  const type = (v: string) =>
    act(async () => {
      Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value")!.set!.call(area(), v);
      area().dispatchEvent(new Event("input", { bubbles: true }));
    });
  const key = async (shiftKey = false) => {
    await act(async () => void area().dispatchEvent(new KeyboardEvent("keydown", { key: shiftKey ? "S" : "s", ctrlKey: true, shiftKey, bubbles: true, cancelable: true })));
  };
  const open = async (p: object = { preset: "javascript" }) => {
    setFunctionsApi((api = mockFunctions()));
    const { function: fn } = await functionsApi.create("env_prod", { name: "hello", runner: "cmp_wasm", ...p });
    await settle(1600); // the mock's deploy
    await act(async () =>
      root.render(
        <QueryClientProvider client={queryClient}>
          <FunctionTab envId="env_prod" resource={{ id: fn.id, kind: "function", name: "hello" } as Resource} />
          <ConfirmHost />
        </QueryClientProvider>,
      ),
    );
    await until(() => expect(button("Deploy")).toBeDefined());
    return fn.id;
  };

  beforeEach(() => {
    vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
    Element.prototype.scrollIntoView ??= () => {};
    setApi({ settings: async () => ({ defs: [], values: [] }) } as unknown as KildApi);
    vi.spyOn(workcopyApi, "get").mockRejectedValue(new Error("no working copy"));
    vi.spyOn(workcopyApi, "discard").mockRejectedValue(new Error("no working copy"));
    el = document.createElement("div");
    document.body.append(el);
    root = createRoot(el);
  });
  afterEach(() => {
    act(() => root.unmount());
    el.remove();
    queryClient.clear();
    setFunctionsApi(null);
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it("compiles what is in the editor on Ctrl+S, shows the problem in its file, and goes to it", async () => {
    const id = await open();
    await until(() => expect(area()).not.toBeNull());
    const save = vi.spyOn(api, "save");
    expect(text()).toContain("Not compiled yet");
    await type("const a = 1;\nsyntax error\n");
    await key();
    await until(() => expect(button("Cancel")).toBeDefined()); // it runs for longer than a moment
    await until(() => expect(text()).toContain("1 error"));
    expect(save).not.toHaveBeenCalled();
    expect((await functionsApi.get(id)).spec.files![0]!.content).not.toContain("syntax error");
    expect(text()).toContain("This name is not known here");
    expect(text()).toContain("Declare it first, or import it.");
    await act(async () => [...el.querySelectorAll("button")].find((b) => b.textContent === "1 error")!.click());
    expect(area().dataset.jump).toBe("2");
  });

  it("stops quietly, keeps what it knew, and deploys on Ctrl+Shift+S", async () => {
    const id = await open();
    await until(() => expect(area()).not.toBeNull());
    await key();
    await until(() => expect(text()).toMatch(/Compiled in \d/));
    expect(text()).toContain("What it uses");
    await type("// slow\n");
    await key();
    await until(() => expect(button("Cancel")).toBeDefined());
    await click("Cancel");
    await until(() => expect(text()).toMatch(/Compiled in \d/));
    expect(el.querySelector("[role=alert]")).toBeNull();
    await key(true);
    await settle(20);
    expect((await functionsApi.get(id)).spec.files![0]!.content).toBe("// slow\n");
    cancelCompile(id);
  });

  it("starts the code here in place of an uploaded component, without deploying it", async () => {
    const id = await open({});
    await until(() => expect(text()).toContain("HTTP requests, Clock")); // what the component uses
    expect(text()).toContain("starter.wasm");
    await click("Write the code here instead");
    await until(() => expect(el.querySelector("[role=radio]")).not.toBeNull());
    await act(async () => [...el.querySelectorAll<HTMLElement>("[role=radio]")].find((r) => r.textContent!.includes("Python"))!.click());
    await click("Start in Python");
    await click("Start writing");
    await until(() => expect(area()?.value).toContain("def fetch"));
    const now = await functionsApi.get(id);
    expect(now.spec).toMatchObject({ preset: "python", entry: "main.py" });
    expect(now.spec.artifact).toBeUndefined();
    expect(now.latest?.id).toBe(now.serving?.id);
    expect((button("Deploy") as HTMLButtonElement).disabled).toBe(false); // it still has to go live
    await until(() => expect(text()).toContain("About 67.7mb to download")); // Python's toolchain is not here
  });

  it("shows a download's row at once, and goes back when the server refuses it", async () => {
    setFunctionsApi({ toolchainGet: () => Promise.reject(new Error("no")) } as never);
    const t: Toolchain = { language: "go", label: "Go", runtime: "go 1.26", state: "missing", sizeBytes: 1 };
    queryClient.setQueryData(qkc.toolchains, [t]);
    const asked = toolchainAction(t, "toolchainGet");
    expect(queryClient.getQueryData<Toolchain[]>(qkc.toolchains)![0]!.state).toBe("getting");
    await asked;
    expect(queryClient.getQueryData(qkc.toolchains)).toEqual([t]);
  });

  it("opens by itself on what the runner lacks, with cause and fix, and says why nothing is known", async () => {
    const draw = (uses: Parameters<typeof ImportsPanel>[0]["uses"]) => act(async () => root.render(<ImportsPanel uses={uses} empty="Compile once to see it" />));
    const component: Component = mockComponent([{ path: "a", content: "missing import" }]);
    await draw({ component });
    expect(text()).toContain("This runner doesn't have: Machine learning");
    expect(text()).toContain("This runner has no wasi:nn. Remove the crate that needs it");
    await draw({});
    expect(text()).toContain("Compile once to see it");
    const refetch = vi.fn();
    await draw({ error: new Error("offline"), refetch });
    await click("Try again");
    expect(refetch).toHaveBeenCalled();
  });
});

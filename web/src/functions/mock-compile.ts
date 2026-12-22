// Compiling and the toolchains in the mock, shaped like
// core/api/ops_function_compile.go (D363). JavaScript's toolchain is here,
// Rust's and Python's are not, Go's fails once.
// What the code contains decides the result:
//   "syntax error"   an error with a hint, on that line; "unused": a warning
//   "many errors"    more problems than are sent
//   "missing import" the component wants something the runner lacks
//   "generated"      an error in generated code
//   "build breaks"   a failed compile; "cut off": the connection drops
//   "superseded"     another tab's compile took over; "slow": takes 12 s
import { ApiError } from "@/api/api";
import type { CompileInput } from "./compile-api";
import type { FnFile, FunctionView } from "./api";
import type { Toolchain } from "./compile-logic";
import { CUT_OFF, failedResult, type CompileEvent, type CompileResult, type Component, type Diagnostic } from "./compile-stream";

/** How long a mock toolchain takes to arrive, then to set up; and a mock compile. */
const GET_MS = 4000;
const SETUP_MS = 1200;
const COMPILE_MS = 1400;
const SLOW_MS = 12_000;
const STEPS = 20;
const MAX = 5;

const row = (language: string, label: string, runtime: string, mb: number, state: Toolchain["state"] = "missing"): Toolchain => ({ language, label, runtime, state, sizeBytes: mb << 20, image: `mock/${language}` });

const STARTERS: Record<string, { entry: string; files: (name: string) => FnFile[] }> = {
  rust: {
    entry: "src/lib.rs",
    files: (name) => [
      { path: "src/lib.rs", content: `use kild::{Request, Response};\n\n/// Answers every request to ${name}.\npub fn fetch(req: Request) -> Response {\n    Response::json(&format!("Hello from {}", req.path()))\n}\n` },
      { path: "Cargo.toml", content: `[package]\nname = "${name}"\nedition = "2024"\n\n[lib]\ncrate-type = ["cdylib"]\n` },
    ],
  },
  go: { entry: "main.go", files: (name) => [{ path: "main.go", content: `package main\n\nimport "net/http"\n\n// Handle answers every request to ${name}.\nfunc Handle(w http.ResponseWriter, r *http.Request) {\n\tw.Write([]byte("Hello from " + r.URL.Path))\n}\n` }, { path: "go.mod", content: `module ${name}\n\ngo 1.26\n` }] },
  javascript: { entry: "index.ts", files: (name) => [{ path: "index.ts", content: `// Answers every request to ${name}.\nexport default {\n  async fetch(req: Request): Promise<Response> {\n    return Response.json({ hello: "world", path: new URL(req.url).pathname });\n  },\n};\n` }] },
  python: { entry: "app.py", files: (name) => [{ path: "app.py", content: `# Answers every request to ${name}.\ndef fetch(request):\n    return {"hello": "world", "path": request.path}\n` }] },
};
export const wasmStarter = (language: string, name: string) => {
  const s = STARTERS[language];
  if (!s) throw new ApiError(404, "No such language", `Kild doesn't compile ${language} for f/wasm. Pick one of: ${Object.keys(STARTERS).join(", ")}.`, "not_found");
  return { entry: s.entry, files: s.files(name) };
};

/** What the component of these files (none: an uploaded one) uses. */
export function mockComponent(files: readonly FnFile[] = []): Component {
  const missing = files.some((f) => f.content.includes("missing import"));
  return {
    imports: [
      { name: "wasi:http/outgoing-handler@0.2.6", label: "HTTP requests", detail: "to anywhere the network rules allow", state: "ok" },
      { name: "wasi:clocks/wall-clock@0.2.6", label: "Clock", state: "ok" },
      { name: "wasi:clocks/monotonic-clock@0.2.6", label: "Clock", state: "ok" },
      { name: "wasi:random/random@0.2.6", label: "Random numbers", state: "ok" },
      { name: "wasi:filesystem/types@0.2.6", label: "Files", state: "denied", cause: "A function has no disk. Every call is answered with: not allowed." },
      ...(missing ? [{ name: "wasi:nn/inference@0.2.0-rc", label: "Machine learning", state: "missing" as const, cause: "This runner has no wasi:nn.", fix: "Remove the crate that needs it, or call a model over HTTP." }] : []),
    ],
    exports: [
      { name: "wasi:http/incoming-handler@0.2.6", label: "HTTP", state: "ok" },
      { name: "kild:function/schedule@0.1.0", label: "Schedule", state: "ok" },
    ],
    missing: missing ? 1 : 0,
  };
}

function problemsOf(files: readonly FnFile[]): Diagnostic[] {
  const out: Diagnostic[] = [];
  for (const f of files)
    f.content.split("\n").forEach((text, i) => {
      const at = (word: string, d: Omit<Diagnostic, "file" | "line">) => {
        const column = text.indexOf(word) + 1;
        if (column) out.push({ file: f.path, line: i + 1, column, endLine: i + 1, endColumn: column + word.length, ...d });
      };
      at("syntax error", { severity: "error", code: "E0425", message: "This name is not known here", hint: "Declare it first, or import it." });
      at("unused", { severity: "warning", code: "unused_variables", message: "This is never used" });
      if (text.includes("many errors")) for (let n = 1; n <= MAX + 7; n++) at("many errors", { severity: "error", message: `Problem ${n} with this line` });
      if (text.includes("generated")) out.push({ file: "bindings.rs", line: 12, severity: "error", message: "The handler has another shape than expected", generated: true });
    });
  if (files.some((f) => f.content.includes("missing import"))) out.push({ severity: "error", message: "The component needs machine learning (wasi:nn), which this runner doesn't have", hint: "Remove the crate that needs it, or call a model over HTTP." });
  return out;
}

export function mockCompile(view: (id: string) => FunctionView, publish: (language: string, row: Toolchain) => void) {
  const tools = [row("rust", "Rust", "rust 1.100", 640), row("go", "Go", "go 1.26", 310), row("javascript", "JavaScript", "node 24", 180, "ready"), row("python", "Python", "python 3.14", 220)];
  const timers = new Map<string, ReturnType<typeof setTimeout>>();
  const failed = new Set<string>();
  const last = new Map<string, string>();
  const find = (language: string) => {
    const t = tools.find((x) => x.language === language);
    if (!t) throw new ApiError(404, "No such language", `Kild has no toolchain for ${language}. Pick one of: ${tools.map((x) => x.language).join(", ")}.`, "not_found");
    return t;
  };
  const set = (t: Toolchain, p: Partial<Toolchain>) => {
    Object.assign(t, p);
    publish(t.language, structuredClone(t));
    return structuredClone(t);
  };
  const stop = (t: Toolchain) => {
    clearTimeout(timers.get(t.language));
    timers.delete(t.language);
  };
  const get = (language: string) => {
    const t = find(language);
    if (t.state === "ready" || t.state === "getting") return structuredClone(t);
    const step = (n: number) => {
      if (n === STEPS / 2 && language === "go" && !failed.has(language)) {
        failed.add(language);
        set(t, { state: "failed", doneBytes: undefined, totalBytes: undefined, error: "The download stopped halfway: the registry closed the connection. Check that the server can reach the internet, then try again." });
        return;
      }
      if (n > STEPS) return void set(t, { state: "ready", doneBytes: undefined, totalBytes: undefined });
      set(t, { doneBytes: Math.round((t.sizeBytes * n) / STEPS), totalBytes: t.sizeBytes });
      timers.set(language, setTimeout(() => step(n + 1), n === STEPS ? SETUP_MS : GET_MS / STEPS));
    };
    timers.set(language, setTimeout(() => step(1), GET_MS / STEPS));
    return set(t, { state: "getting", doneBytes: 0, totalBytes: 0, error: undefined });
  };
  /** Waits, or throws like fetch once the request is closed. */
  const wait = (ms: number, signal?: AbortSignal) =>
    new Promise<void>((ok, no) => {
      const gone = () => no(new DOMException("The compile was stopped", "AbortError"));
      if (signal?.aborted) return gone();
      const t = setTimeout(() => {
        signal?.removeEventListener("abort", gone);
        ok();
      }, ms);
      signal?.addEventListener("abort", () => (clearTimeout(t), gone()), { once: true });
    });

  return {
    toolchains: async () => structuredClone(tools),
    toolchainGet: async (language: string) => get(language),
    toolchainCancel: async (language: string) => {
      const t = find(language);
      if (t.state !== "getting") return structuredClone(t);
      stop(t);
      return set(t, { state: "missing", doneBytes: undefined, totalBytes: undefined });
    },
    toolchainRemove: async (language: string) => set(find(language), { state: "missing" }),
    starter: async (language: string, name: string) => wasmStarter(language, name),
    component: async (id: string) => {
      const f = view(id);
      if (!f.serving) throw new ApiError(404, "Not deployed yet", `${f.name} runs no component yet. Deploy it, then look again.`, "not_deployed");
      return { component: mockComponent(f.spec.files ?? []) };
    },
    compile: async (id: string, body: CompileInput, on: (e: CompileEvent) => void, signal?: AbortSignal): Promise<CompileResult> => {
      const files = body.files ?? view(id).spec.files ?? [];
      const language = body.language ?? "javascript";
      const has = (word: string) => files.some((f) => f.content.includes(word));
      const t = find(language);
      if (t.state !== "ready") {
        get(language);
        on({ type: "state", state: "toolchain", text: `Getting ${t.label}` });
        // oxlint-disable-next-line no-unmodified-loop-condition -- a timer changes it
        while (find(language).state === "getting") {
          on({ type: "progress", doneBytes: t.doneBytes ?? 0, totalBytes: t.totalBytes ?? 0 });
          await wait(GET_MS / STEPS, signal);
        }
        if (find(language).state !== "ready") return failedResult(`Kild couldn't get ${t.label}. ${t.error ?? "Someone stopped the download. Compile again to start it again."}`);
      }
      const started = Date.now();
      on({ type: "state", state: "building", text: `Compiling ${files.length} ${files.length === 1 ? "file" : "files"}` });
      on({ type: "log", text: `compiling ${body.entry ?? ""}` });
      const key = JSON.stringify([language, body.entry, files]);
      const cached = last.get(id) === key;
      await wait(cached ? 120 : has("slow") ? SLOW_MS : COMPILE_MS, signal);
      const result = (p: Partial<CompileResult>): CompileResult => ({ id: `cpl_${started}`, outcome: "ok", diagnostics: [], durationMs: Date.now() - started, ...p });
      if (has("superseded")) return result({ outcome: "superseded" });
      if (has("cut off")) return failedResult(CUT_OFF);
      if (has("build breaks")) return result({ outcome: "failed", message: "The compiler ran out of memory: it may use 2 GB. Remove a dependency you don't need, or raise functions.wasm.build.memory in the settings, then compile again." });
      on({ type: "state", state: "reading", text: "Reading what it uses" });
      const all = problemsOf(files);
      const diagnostics = all.slice(0, MAX);
      for (const d of diagnostics) on({ type: "log", text: `${d.severity}: ${d.message}` });
      const component = mockComponent(files);
      if (all.some((d) => d.severity === "error")) return result({ outcome: "errors", diagnostics, more: all.length - diagnostics.length || undefined, component: component.missing ? component : undefined });
      last.set(id, key);
      return result({ diagnostics, cached: cached || undefined, component, artifact: { digest: `sha256:${"ab".repeat(32)}`, manifest: `sha256:${"cd".repeat(32)}`, size: 1_430_000 } });
    },
  };
}

// What POST /v1/functions/{id}/compile answers (D363): one JSON object per
// line, sent as it happens, the result last. Copied to the VS Code extension
// (extensions/kild-functions/src/compile.ts), which shares no code with the
// dashboard: change both.

export interface Diagnostic {
  /** The user's path; none: it is about no file of theirs. */
  file?: string;
  /** From 1; columns count UTF-16 units. 0 or none: unknown. The end is where the code stops being meant. */
  line?: number;
  column?: number;
  endLine?: number;
  endColumn?: number;
  severity: "error" | "warning";
  code?: string;
  message: string;
  /** How to fix it, when that is known. */
  hint?: string;
  /** The place is in code Kild or a tool generated. */
  generated?: boolean;
}

export interface ComponentImport {
  name: string;
  label: string;
  detail?: string;
  /** denied: the runner has it and always answers "not allowed"; missing: it does not have it, so a deploy is refused. */
  state: "ok" | "denied" | "missing";
  cause?: string;
  fix?: string;
}
export interface ComponentExport {
  name: string;
  label: string;
  state: "ok" | "unused";
}
/** What a component asks of its runner, and what it answers. */
export interface Component {
  imports: ComponentImport[];
  exports: ComponentExport[];
  missing: number;
}

export interface CompileResult {
  id: string;
  outcome: "ok" | "errors" | "failed" | "superseded" | "cancelled";
  /** failed: what happened, why, and the fix. */
  message?: string;
  diagnostics: Diagnostic[];
  /** Diagnostics left out. */
  more?: number;
  artifact?: { digest: string; size: number; manifest: string; name?: string };
  component?: Component;
  durationMs: number;
  /** Nothing changed since the last compile. */
  cached?: boolean;
}

export type CompilePhase = "waiting" | "toolchain" | "building" | "reading";
export type CompileEvent =
  | { type: "state"; state: CompilePhase; text?: string }
  | { type: "progress"; doneBytes: number; totalBytes: number }
  | { type: "log"; text: string }
  | { type: "result"; result: CompileResult };

/** A compile that ended without the server's own result. */
export const failedResult = (message: string): CompileResult => ({ id: "", outcome: "failed", message, diagnostics: [], durationMs: 0 });

export const CUT_OFF = "The connection to Kild closed before the compile finished, so there is no result. Check that you are online and that the server runs, then compile again.";

/** Takes the text in pieces of any size and hands on whole lines; empty ones and ones that are not JSON (a proxy's page) are skipped. */
export function jsonLines(on: (v: unknown) => void) {
  let rest = "";
  const take = (line: string) => {
    if (!line.trim()) return;
    let v: unknown;
    try {
      v = JSON.parse(line);
    } catch {
      return;
    }
    on(v);
  };
  return {
    push(text: string) {
      const lines = (rest + text).split("\n");
      rest = lines.pop()!;
      lines.forEach(take);
    },
    /** The last line may come without its line break. */
    end() {
      take(rest);
      rest = "";
    },
  };
}

/** Reads the answer to its result. One that is cut off is a failed compile; only an abort throws. */
export async function readCompile(body: ReadableStream<Uint8Array>, on: (e: CompileEvent) => void): Promise<CompileResult> {
  const reader = body.getReader();
  const decoder = new TextDecoder();
  let result: CompileResult | undefined;
  const lines = jsonLines((v) => {
    const e = v as CompileEvent | null;
    if (e?.type === "result") result = e.result;
    else if (e?.type) on(e);
  });
  try {
    // oxlint-disable-next-line no-unmodified-loop-condition -- a line sets it
    while (!result) {
      const { done, value } = await reader.read();
      if (done) {
        lines.push(decoder.decode());
        lines.end();
        break;
      }
      lines.push(decoder.decode(value, { stream: true }));
    }
  } catch (e) {
    if ((e as Error | undefined)?.name === "AbortError") throw e;
  }
  void reader.cancel().catch(() => undefined);
  return tidy(result ?? failedResult(CUT_OFF));
}

/** An empty list may come as null. */
export function tidy(r: CompileResult): CompileResult {
  const c = r.component;
  return { ...r, diagnostics: r.diagnostics ?? [], component: c && { ...c, imports: c.imports ?? [], exports: c.exports ?? [] } };
}

// ---- the result in words ----

const plural = (n: number, one: string) => `${n} ${one}${n === 1 ? "" : "s"}`;

/** "3.2 s", "42 s", "2 min 5 s". */
export function seconds(ms: number): string {
  if (ms < 9950) return `${(Math.max(0, ms) / 1000).toFixed(1)} s`;
  const s = Math.round(ms / 1000);
  return s < 60 ? `${s} s` : `${Math.floor(s / 60)} min ${s % 60} s`;
}

/** "2 errors, 1 warning"; empty when there are none. */
export function countText(ds: readonly Pick<Diagnostic, "severity">[], more = 0): string {
  const errors = ds.filter((d) => d.severity === "error").length;
  const warnings = ds.length - errors;
  return [errors && plural(errors, "error"), warnings && plural(warnings, "warning"), more && `${more} more`].filter(Boolean).join(", ");
}

export type ResultTone = "ok" | "warning" | "error" | "quiet";

/** The one line about a result. size: how the caller writes bytes. */
export function resultLine(r: CompileResult, size: (n: number) => string): { tone: ResultTone; text: string } {
  const count = countText(r.diagnostics, r.more);
  switch (r.outcome) {
    case "superseded":
      return { tone: "quiet", text: "A newer compile took over" };
    case "cancelled":
      return { tone: "quiet", text: "Stopped" };
    case "failed":
      return { tone: "error", text: r.message || "The compile failed and Kild has no reason for it. Compile again; if it stays, look at the server's log." };
    case "errors":
      return { tone: "error", text: count || "It didn't compile" };
    case "ok": {
      const done = r.cached ? "Nothing changed since the last compile" : `Compiled in ${seconds(r.durationMs)}${r.artifact ? `, ${size(r.artifact.size)}` : ""}`;
      return { tone: count ? "warning" : "ok", text: count ? `${done}, ${count}` : done };
    }
  }
}

/** One problem to paste somewhere: "src/lib.rs:4:9: error E0425: message", its hint under it. */
export function diagnosticText(d: Diagnostic): string {
  const place = d.generated ? "in generated code: " : d.file ? `${d.file}${d.line ? `:${d.line}${d.column ? `:${d.column}` : ""}` : ""}: ` : "";
  return `${place}${d.severity}${d.code ? ` ${d.code}` : ""}: ${d.message}${d.hint ? `\n  ${d.hint}` : ""}`;
}

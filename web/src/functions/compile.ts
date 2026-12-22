// Compiling a function from the editor (D363): the compile that runs for each
// function, its last result, and the languages' toolchains. A compile lives
// here and not in the tab, so it goes on when the tab or the panel closes.
// One per function: a new one closes the old one's request, which stops it.
import { useQuery } from "@tanstack/react-query";
import { useCallback, useSyncExternalStore } from "react";
import { queryClient } from "@/app/queryClient";
import { parseJsonBytes } from "@/live/frames";
import { useTopic } from "@/live/LiveProvider";
import { errorText } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { toast } from "@/ui/toast";
import { functionsApi, type FunctionView, type Spec } from "./api";
import type { Toolchain } from "./compile-logic";
import { failedResult, type CompilePhase, type CompileResult, type Diagnostic } from "./compile-stream";
import type { Sent } from "./marks";

const ON_SAVE = "ui.functions.compile_on_save";
const POLL = "ui.functions.toolchain_poll";

export const useCompileOnSave = () => useSetting(ON_SAVE) !== false;

export interface CompileRun {
  startedAt: number;
  phase?: CompilePhase;
  /** The server's words for it. */
  text?: string;
  doneBytes?: number;
  totalBytes?: number;
}
export interface Shown {
  seq: number;
  sent: Sent;
  result: CompileResult;
  diagnostics: readonly Diagnostic[];
  /** What the compiler printed. */
  log: string;
}
export interface CompileState {
  /** The newest compile, and what it was given. */
  seq: number;
  sent: Sent;
  run?: CompileRun;
  /** The last result that says something about the code. */
  shown?: Shown;
  /** The newest one ended without one. */
  quiet?: CompileResult;
}

const states = new Map<string, CompileState>();
const running = new Map<string, AbortController>();
const watchers = new Map<string, Set<() => void>>();
const put = (id: string, s: CompileState) => {
  states.set(id, s);
  watchers.get(id)?.forEach((f) => f());
};

export function useCompile(id: string): CompileState | undefined {
  const subscribe = useCallback(
    (f: () => void) => {
      const set = watchers.get(id) ?? new Set();
      watchers.set(id, set.add(f));
      return () => void set.delete(f);
    },
    [id],
  );
  return useSyncExternalStore(subscribe, () => states.get(id));
}

/** Compiles the code as it is in the editor now, saved or not. Never throws: the result line says what went wrong. */
export async function startCompile(id: string, spec: Spec): Promise<void> {
  running.get(id)?.abort();
  const ac = new AbortController();
  running.set(id, ac);
  const files = spec.files ?? [];
  const before = states.get(id);
  const seq = (before?.seq ?? 0) + 1;
  put(id, { seq, sent: new Map(files.map((f) => [f.path, f.content])), run: { startedAt: Date.now() }, shown: before?.shown });
  const newest = () => running.get(id) === ac;
  const set = (p: Partial<CompileRun>) => {
    const s = states.get(id)!;
    if (newest() && s.run) put(id, { ...s, run: { ...s.run, ...p } });
  };
  let log = "";
  let result: CompileResult;
  try {
    result = await functionsApi.compile(
      id,
      { language: spec.preset, entry: spec.entry, files },
      (e) => {
        if (e.type === "state") set({ phase: e.state, text: e.text });
        else if (e.type === "progress") set({ doneBytes: e.doneBytes, totalBytes: e.totalBytes });
        else if (e.type === "log") log += e.text.endsWith("\n") ? e.text : `${e.text}\n`;
      },
      ac.signal,
    );
  } catch (e) {
    result = ac.signal.aborted ? { ...failedResult(""), outcome: "cancelled" } : failedResult(errorText(e));
  }
  if (!newest()) return;
  running.delete(id);
  const s = states.get(id)!;
  if (result.outcome === "superseded" || result.outcome === "cancelled") return put(id, { ...s, run: undefined, quiet: result });
  put(id, { ...s, run: undefined, quiet: undefined, shown: { seq, sent: s.sent, result, diagnostics: result.diagnostics, log } });
}

/** Closes the request, which stops the compile. */
export const cancelCompile = (id: string) => running.get(id)?.abort();

// ---- toolchains ----

export const qkc = {
  toolchains: ["function-toolchains"] as const,
  component: (id: string, deployment: string) => ["function-component", id, deployment] as const,
};

const putToolchain = (t: Toolchain) => queryClient.setQueryData<Toolchain[]>(qkc.toolchains, (l) => l?.map((x) => (x.language === t.language ? t : x)));

/** Every language's toolchain, kept current by function.toolchain events; asks again now and then while one is on its way, in case an event is lost. */
export function useToolchains(enabled = true) {
  const poll = Number(useSetting(POLL) ?? 5000);
  useTopic(enabled ? "instance" : null, (ev) => {
    if (ev.kind === "function.toolchain" && ev.payload.case === "json") putToolchain(parseJsonBytes<Toolchain>(ev.payload.value));
  });
  return useQuery({
    queryKey: qkc.toolchains,
    queryFn: functionsApi.toolchains,
    enabled,
    staleTime: 10_000,
    refetchInterval: (q) => (poll > 0 && q.state.data?.some((t) => t.state === "getting") ? poll : false),
  });
}

/** Runs one action on a toolchain; the answer is its row. The ring shows at once, and goes back when the server says no. */
export async function toolchainAction(t: Toolchain, action: "toolchainGet" | "toolchainCancel" | "toolchainRemove") {
  if (action === "toolchainGet") putToolchain({ ...t, state: "getting", doneBytes: 0, error: undefined });
  try {
    putToolchain(await functionsApi[action](t.language));
  } catch (e) {
    if (action === "toolchainGet") putToolchain(t);
    const what = { toolchainGet: `Couldn't get ${t.label}`, toolchainCancel: "Couldn't stop the download", toolchainRemove: `Couldn't remove ${t.label}` }[action];
    toast({ title: what, description: errorText(e), tone: "danger" });
  }
}

/** What the deployed component uses. Read again with every deployment. */
export function useComponent(fn: FunctionView, enabled = true) {
  const at = fn.serving?.id ?? "";
  return useQuery({ queryKey: qkc.component(fn.id, at), queryFn: async () => (await functionsApi.component(fn.id)).component, enabled: enabled && !!at, staleTime: Infinity, retry: false });
}

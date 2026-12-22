// A function's code as one WebAssembly component (f/wasm): checking a picked
// file before it is sent, the upload line for CI, and the uploads that run now.
// An upload lives here and not in the card, so it goes on (and can still be
// tried again) when the tab or the panel closes, and the Add form can start one.
//
// Patterns: the file is checked when it is picked, can be cancelled while it is
// sent and tried again in place (Visa "File upload",
// https://design.visa.com/patterns/file-upload/usage/); replacing the code is
// one upload that deploys, with earlier versions kept (AWS Lambda
// UpdateFunctionCode, https://docs.aws.amazon.com/lambda/latest/api/API_UpdateFunctionCode.html).
import { useCallback, useSyncExternalStore } from "react";
import { queryClient } from "@/app/queryClient";
import { canvasHandle } from "@/canvas/handle";
import { bytes } from "@/lib/format";
import { errorText } from "@/panel/ops";
import { openDeployment } from "@/panel/panel-store";
import { toast } from "@/ui/toast";
import { functionsApi, type FnArtifact, type FunctionSaved, type FunctionView } from "./api";
import { shellQuote, sourceKind, TOKEN_HEADER, withComponent } from "./logic";
import { putFunction, qkf } from "./queries";

/**
 * Why a file can't be a function's component, from its first 8 bytes and its
 * size (undefined: it can). The server checks the same (core/registry/wasm.go
 * componentKind); asking here saves sending 60 MB to be told so.
 */
export function componentError(name: string, head: Uint8Array, size: number, max?: number): string | undefined {
  const starts = (...b: number[]) => b.every((x, i) => head[i] === x);
  if (!size) return `${name} is empty. Build the component again and pick the .wasm file it wrote.`;
  if (starts(0x7f, 0x45, 0x4c, 0x46)) return `${name} is native code (a precompiled .cwasm file), which Kild can't check, so it doesn't run it. Pick the .wasm file it was compiled from: Kild compiles it itself.`;
  if (starts(0x1f, 0x8b)) return `${name} is gzip-compressed. Unpack it (gunzip), then pick the .wasm file.`;
  if (starts(0x50, 0x4b)) return `${name} is a zip archive. Unpack it, then pick the .wasm file inside.`;
  if (head.every((b) => b < 127 && (b >= 32 || (b >= 9 && b <= 13))))
    return `${name} is text, not a compiled component. Pick the .wasm file your build wrote; a .wat source becomes one with: wasm-tools parse app.wat -o app.wasm`;
  if (size < 8) return `${name} has only ${size} bytes, so it was cut short. Build or copy it again.`;
  if (!starts(0x00, 0x61, 0x73, 0x6d)) return `${name} doesn't start like a WebAssembly file. Pick the .wasm file your build wrote.`;
  if (starts(0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00))
    return `${name} is a core WebAssembly module, and Kild runs components. In Rust build it with: cargo build --release --target wasm32-wasip2. Any other module becomes one with: wasm-tools component new app.wasm -o component.wasm`;
  if (!starts(0x00, 0x61, 0x73, 0x6d, 0x0d, 0x00, 0x01, 0x00)) return `${name} was built with a WebAssembly toolchain this Kild doesn't know. Update the toolchain and Kild, then build it again.`;
  if (max && size > max)
    return `${name} is ${bytes(size, 1)}, and this runner takes at most ${bytes(max, 1)}. Build it optimized and without debug information (wasm-tools strip app.wasm -o small.wasm), or raise functions.artifact.max_bytes and the runner's maxArtifactBytes (Settings → Components).`;
  return undefined;
}

export async function fileProblem(file: File, max?: number): Promise<string | undefined> {
  try {
    return componentError(file.name, new Uint8Array(await file.slice(0, 8).arrayBuffer()), file.size, max);
  } catch {
    return `The browser couldn't read ${file.name}. Check that it still exists and that you may open it, then pick it again.`;
  }
}

/** The line that uploads and deploys a component from CI. */
export function uploadLine(id: string, origin: string, name = "app.wasm"): string {
  return `curl --fail-with-body -T ${shellQuote(name)} -H ${TOKEN_HEADER} ${shellQuote(`${origin}/v1/functions/${encodeURIComponent(id)}/artifact?name=${encodeURIComponent(name)}`)}`;
}

export interface Upload {
  file: File;
  /** The runner it is for, when that one is only picked: it joins the unsaved edits, and Deploy sends both. Without it, arriving deploys it. */
  runner?: string;
  /** With runner: it arrived, and waits for the Code tab to put it in the draft. */
  artifact?: FnArtifact;
  /** Bytes the server has. */
  sent: number;
  /** sending; saving: all of it arrived, the server checks and deploys it; failed: error says why. */
  state: "sending" | "saving" | "failed";
  error?: string;
  /** The file itself is wrong, so sending it again can't work. */
  badFile?: boolean;
  /** Stops it, or clears a failed one. */
  cancel(): void;
}

const uploads = new Map<string, Upload>();
const watchers = new Map<string, Set<() => void>>();
const put = (id: string, u: Upload | undefined) => {
  if (u) uploads.set(id, u);
  else uploads.delete(id);
  watchers.get(id)?.forEach((f) => f());
};

/** The function's upload while it runs, waits for the draft, or has failed. */
export function useUpload(id: string): Upload | undefined {
  const subscribe = useCallback(
    (f: () => void) => {
      const set = watchers.get(id) ?? new Set();
      watchers.set(id, set.add(f));
      return () => void set.delete(f);
    },
    [id],
  );
  return useSyncExternalStore(subscribe, () => uploads.get(id));
}

/** Forgets an upload for a runner that is only picked, as another way was taken. One that deploys goes on. */
export function dropUpload(id: string) {
  const u = uploads.get(id);
  if (u?.runner) u.cancel();
}

/** Uploads file as the function's code and deploys it, or keeps it for the draft when `runner` is only picked. One at a time per function; never throws: the card shows what went wrong, or a toast when it isn't open. */
export async function startUpload(fn: FunctionView, file: File, max?: number, runner?: string): Promise<void> {
  const id = fn.id;
  if (uploads.has(id) && uploads.get(id)!.state !== "failed") return;
  const ac = new AbortController();
  const set = (p: Partial<Upload>) => {
    const u = uploads.get(id);
    if (u) put(id, { ...u, ...p });
  };
  put(id, { file, runner, sent: 0, state: "sending", cancel: () => ac.abort() });
  const action = { label: "Open its code", onClick: () => canvasHandle.get()?.openResource(id, "code") };
  const fail = (error: string, badFile = false) => {
    set({ state: "failed", error, badFile, cancel: () => put(id, undefined) });
    if (watchers.get(id)?.size) return;
    toast({
      title: `Couldn't upload ${file.name}`,
      description: `${error} ${fn.latest ? `${fn.name} keeps the code it has.` : `${fn.name} exists, but nothing is deployed yet.`}`,
      tone: "danger",
      duration: Infinity,
      action,
    });
  };

  const bad = await fileProblem(file, max);
  if (bad) return fail(bad, true);
  try {
    const opt = { signal: ac.signal, onProgress: (sent: number, total: number) => set(sent < total ? { sent } : { sent: file.size, state: "saving" }) };
    if (runner) {
      const artifact = await functionsApi.uploadArtifact(id, file, { ...opt, runner });
      if (!watchers.get(id)?.size)
        toast({ title: `Uploaded ${file.name}`, description: `Nothing is deployed yet: it waits with your unsaved edits of ${fn.name}. Open its code and press Deploy.`, tone: "success", duration: Infinity, action });
      return set({ artifact, cancel: () => put(id, undefined) });
    }
    // The one-call upload keeps the saved source and files, so it only fits a function that has neither.
    const direct = sourceKind(fn.spec.source) === "manual" && !fn.spec.files?.length;
    const res = direct ? await functionsApi.putArtifact(id, file, opt) : await saveWith(id, fn, await functionsApi.uploadArtifact(id, file, opt));
    put(id, undefined);
    putFunction(res.function);
    const d = res.deployment;
    toast({
      title: `Deploying ${file.name}`,
      description: fn.latest ? "To go back, roll back to an earlier deployment: each one keeps its own component." : undefined,
      tone: "success",
      ...(d ? { action: { label: "Open", onClick: () => openDeployment(id, d.id, "build") } } : {}),
    });
    for (const w of res.warnings ?? []) toast({ title: "Deployed with a warning", description: w, tone: "info" });
  } catch (e) {
    if (ac.signal.aborted) return put(id, undefined);
    fail(errorText(e));
  }
}

/** Saves the function as it is now with the component in place of its source and files. */
function saveWith(id: string, before: FunctionView, artifact: FnArtifact): Promise<FunctionSaved> {
  const now = queryClient.getQueryData<FunctionView>(qkf.fn(id)) ?? before;
  return functionsApi.save(id, { spec: withComponent(now.spec, artifact), baseRevision: now.revision, deploy: true });
}

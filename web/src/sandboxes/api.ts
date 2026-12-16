// The sandboxes REST seam (core/api/ops_sandbox.go, D90): list, create, run
// commands (one-shot or streamed NDJSON), pause, resume, timeouts, snapshots,
// delete. Live changes arrive as sandbox.updated / sandbox.deleted and
// sandbox.snapshot.updated / sandbox.snapshot.deleted on env.<id>. ?mock=1
// uses ./mock.ts, loaded on first use.
import { toApiError } from "@/api/http";
import * as sdk from "@/gen/api/sdk.gen";
import type { Sandbox, SandboxCreate, SandboxExec, SandboxExecResult, SandboxSnapshot } from "@/gen/api/types.gen";
import { arr, backendOf, o } from "@/traces/http";

export type { Sandbox, SandboxCreate, SandboxExec, SandboxExecResult, SandboxSnapshot };
export type SandboxState = Sandbox["state"];

/** One piece of a streamed command: output as it comes, then the exit. */
export type ExecChunk = { stdout: string } | { stderr: string } | { exitCode: number; timedOut?: boolean };

export interface SandboxesApi {
  list(envId: string): Promise<Sandbox[]>;
  /** wait=false answers at once with state "creating"; the rest arrives as sandbox.updated. */
  create(envId: string, body: SandboxCreate, wait?: boolean): Promise<Sandbox>;
  remove(id: string): Promise<void>;
  pause(id: string): Promise<Sandbox>;
  resume(id: string, timeoutSeconds?: number): Promise<Sandbox>;
  setTimeout(id: string, timeoutSeconds: number): Promise<Sandbox>;
  run(id: string, body: SandboxExec): Promise<SandboxExecResult>;
  /** Streams a command's output; resolves when it ended. Abort the signal to stop waiting. */
  stream(id: string, body: SandboxExec, onChunk: (c: ExecChunk) => void, signal?: AbortSignal): Promise<void>;
  snapshots(envId: string): Promise<SandboxSnapshot[]>;
  snapshot(id: string, name?: string): Promise<SandboxSnapshot>;
  removeSnapshot(id: string): Promise<void>;
}

/** Splits an NDJSON stream into chunks; `rest` is an unfinished last line. */
export function ndjson(buf: string): { lines: ExecChunk[]; rest: string; error?: { title?: string; detail?: string } } {
  const parts = buf.split("\n");
  const rest = parts.pop() ?? "";
  const lines: ExecChunk[] = [];
  let error: { title?: string; detail?: string } | undefined;
  for (const p of parts) {
    if (!p.trim()) continue;
    const v = JSON.parse(p) as Record<string, unknown>;
    if (v.error) error = v.error as { title?: string; detail?: string };
    else lines.push(v as ExecChunk);
  }
  return { lines, rest, error };
}

const enc = encodeURIComponent;

const live: SandboxesApi = {
  list: async (env) => arr((await sdk.listSandboxes({ ...o, path: { id: env } })).data.items),
  create: async (env, body, wait = true) => (await sdk.createSandbox({ ...o, path: { id: env }, query: { wait }, body })).data,
  remove: async (id) => void (await sdk.deleteSandbox({ ...o, path: { id } })),
  pause: async (id) => (await sdk.pauseSandbox({ ...o, path: { id } })).data,
  resume: async (id, timeoutSeconds) => (await sdk.resumeSandbox({ ...o, path: { id }, body: { timeoutSeconds } })).data,
  setTimeout: async (id, timeoutSeconds) => (await sdk.setSandboxTimeout({ ...o, path: { id }, body: { timeoutSeconds } })).data,
  run: async (id, body) => (await sdk.execSandbox({ ...o, path: { id }, body })).data,
  async stream(id, body, onChunk, signal) {
    let res: Response;
    try {
      res = await fetch(`/v1/sandboxes/${enc(id)}/exec/stream`, {
        method: "POST",
        credentials: "include",
        headers: { "Content-Type": "application/json", Accept: "application/x-ndjson, application/problem+json" },
        body: JSON.stringify(body),
        signal,
      });
    } catch (e) {
      if ((e as Error).name === "AbortError") return;
      throw toApiError(e, undefined);
    }
    if (!res.ok || !res.body) {
      const text = await res.text();
      let data: unknown = text;
      try {
        data = JSON.parse(text);
      } catch {
        // the text is the problem
      }
      throw toApiError(data, res);
    }
    const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
    let buf = "";
    try {
      for (;;) {
        const { value, done } = await reader.read();
        if (done) break;
        const r = ndjson(buf + value);
        buf = r.rest;
        r.lines.forEach(onChunk);
        if (r.error) throw toApiError(r.error, new Response(null, { status: 502 }));
      }
    } catch (e) {
      if ((e as Error).name === "AbortError") return;
      throw e;
    }
  },
  snapshots: async (env) => arr((await sdk.listSandboxSnapshots({ ...o, path: { id: env } })).data.items),
  snapshot: async (id, name) => (await sdk.snapshotSandbox({ ...o, path: { id }, body: { name } })).data,
  removeSnapshot: async (id) => void (await sdk.deleteSandboxSnapshot({ ...o, path: { id } })),
};

const b = backendOf<SandboxesApi>(live, () => import("./mock").then((m) => m.mockSandboxes()));
/** Use this, never `live` or the mock directly. */
export const sandboxesApi = b.api;
/** The terminal socket's path (the shell's protocol; the mock socket reads the id from it too). */
export const terminalPath = (id: string) => `/v1/sandboxes/${enc(id)}/terminal`;
/** Tests: replace the backend. */
export const setSandboxesApi = b.setOverride;

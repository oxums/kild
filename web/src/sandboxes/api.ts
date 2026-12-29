// The sandboxes REST seam (core/api/ops_sandbox.go, D90): list, create, run
// commands (one-shot or streamed NDJSON), pause, resume, timeouts, snapshots,
// delete. Live changes arrive as sandbox.updated / sandbox.deleted and
// sandbox.snapshot.updated / sandbox.snapshot.deleted on env.<id>. ?mock=1
// uses ./mock.ts, loaded on first use.
import { toApiError } from "@/api/http";
import * as sdk from "@/gen/api/sdk.gen";
import type { ListeningPort, PortExpose, Sandbox, SandboxCreate, SandboxExec, SandboxExecResult, SandboxPort, SandboxPortExposed, SandboxPortList, SandboxSnapshot, TimeAdded, Timer } from "@/gen/api/types.gen";
import type { Option, SandboxMetrics } from "@/gen/api/types.gen";
import { arr, backendOf, o } from "@/traces/http";

export type { ListeningPort, PortExpose, Sandbox, SandboxCreate, SandboxExec, SandboxExecResult, SandboxPort, SandboxPortExposed, SandboxPortList, SandboxSnapshot, TimeAdded, Timer };
export type SandboxState = Sandbox["state"];
export type { SandboxMetrics };
export type SandboxMetricsRange = "1m" | "5m" | "10m" | "30m" | "1h";
/** What a create that names nothing gets in an environment (its sandbox.* settings). node and nodes only while there is more than one machine. */
export type SandboxDefaults = { presets: { name: string; image: string }[]; morePresets?: { name: string; image: string }[]; image: string; cpu: number; memoryBytes: number; network: string; timeoutSeconds: number; timeoutAction?: "pause" | "delete"; runForever?: boolean; node?: string; nodes?: Option[] };

/** One piece of a streamed command: output as it comes, then the exit. */
export type ExecChunk = { stdout: string } | { stderr: string } | { exitCode: number; timedOut?: boolean };

export interface SandboxesApi {
  /** The answer also has the defaults: onDefaults gets them, so New sandbox needs no request of its own. */
  list(envId: string, onDefaults?: (d: SandboxDefaults) => void): Promise<Sandbox[]>;
  defaults(envId: string): Promise<SandboxDefaults>;
  /** wait=false answers at once with state "creating"; the rest arrives as sandbox.updated. */
  create(envId: string, body: SandboxCreate, wait?: boolean): Promise<Sandbox>;
  /** force: forget it even when its backend cannot delete it (after a delete answered delete_failed). */
  remove(id: string, force?: boolean): Promise<void>;
  pause(id: string): Promise<Sandbox>;
  /** filesOnly: start it anew on its saved files, without its memory (backends with warm starts). */
  resume(id: string, timeoutSeconds?: number, filesOnly?: boolean): Promise<Sandbox>;
  setTimeout(id: string, timeoutSeconds: number): Promise<Sandbox>;
  /** Its timeout (D151): refill the base, add extra time (capped by sandbox.extra_max), hold it, release the hold. */
  keepAlive(id: string): Promise<Sandbox>;
  addTime(id: string, seconds: number): Promise<TimeAdded>;
  hold(id: string): Promise<Sandbox>;
  release(id: string): Promise<Sandbox>;
  /** No timeout pauses or deletes it until it is switched off (its time is full then) or somebody deletes it. */
  runForever(id: string, on: boolean): Promise<Sandbox>;
  run(id: string, body: SandboxExec): Promise<SandboxExecResult>;
  /** Streams a command's output; resolves when it ended. Abort the signal to stop waiting. */
  stream(id: string, body: SandboxExec, onChunk: (c: ExecChunk) => void, signal?: AbortSignal): Promise<void>;
  snapshots(envId: string): Promise<SandboxSnapshot[]>;
  snapshot(id: string, name?: string): Promise<SandboxSnapshot>;
  removeSnapshot(id: string): Promise<void>;
  /** Metric history over a range (GET /v1/sandboxes/{id}/metrics); live samples ride env.<id>.metrics. */
  metrics(id: string, range: SandboxMetricsRange): Promise<SandboxMetrics>;
  /** Exposed ports (D119): the list with the access token, expose (answers once the router serves it), remove, and what listens inside. */
  ports(id: string): Promise<SandboxPortList>;
  expose(id: string, body: PortExpose): Promise<SandboxPortExposed>;
  unexpose(id: string, port: number): Promise<void>;
  listening(id: string): Promise<ListeningPort[]>;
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
  list: async (env, onDefaults) => {
    const { items, defaults } = (await sdk.listSandboxes({ ...o, path: { id: env } })).data;
    onDefaults?.(defaults as SandboxDefaults);
    return arr(items);
  },
  defaults: async (env) => (await sdk.listSandboxes({ ...o, path: { id: env } })).data.defaults as SandboxDefaults,
  create: async (env, body, wait = true) => (await sdk.createSandbox({ ...o, path: { id: env }, query: { wait: wait ? "true" : "false" }, body })).data,
  remove: async (id, force) => void (await sdk.deleteSandbox({ ...o, path: { id }, query: force ? { force: true } : undefined })),
  pause: async (id) => (await sdk.pauseSandbox({ ...o, path: { id } })).data,
  resume: async (id, timeoutSeconds, filesOnly) => (await sdk.resumeSandbox({ ...o, path: { id }, body: { timeoutSeconds, filesOnly } })).data,
  setTimeout: async (id, timeoutSeconds) => (await sdk.setSandboxTimeout({ ...o, path: { id }, body: { timeoutSeconds } })).data,
  keepAlive: async (id) => (await sdk.keepSandboxAlive({ ...o, path: { id } })).data,
  addTime: async (id, seconds) => (await sdk.addSandboxTime({ ...o, path: { id }, body: { seconds } })).data,
  hold: async (id) => (await sdk.holdSandbox({ ...o, path: { id } })).data,
  release: async (id) => (await sdk.releaseSandbox({ ...o, path: { id } })).data,
  runForever: async (id, on) => (await (on ? sdk.runSandboxForever : sdk.stopRunningSandboxForever)({ ...o, path: { id } })).data,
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
  metrics: async (id, range) => (await sdk.sandboxMetrics({ ...o, path: { id }, query: { range } })).data,
  ports: async (id) => (await sdk.listSandboxPorts({ ...o, path: { id } })).data,
  expose: async (id, body) => (await sdk.exposeSandboxPort({ ...o, path: { id }, body })).data,
  unexpose: async (id, port) => void (await sdk.unexposeSandboxPort({ ...o, path: { id, port } })),
  listening: async (id) => arr((await sdk.listSandboxListeningPorts({ ...o, path: { id } })).data.items),
};

const b = backendOf<SandboxesApi>(live, () => import("./mock").then((m) => m.mockSandboxes()));
/** Use this, never `live` or the mock directly. */
export const sandboxesApi = b.api;
/** The terminal socket's path (the shell's protocol; the mock socket reads the id from it too). */
export const terminalPath = (id: string) => `/v1/sandboxes/${enc(id)}/terminal`;
/** Tests: replace the backend. */
export const setSandboxesApi = b.setOverride;

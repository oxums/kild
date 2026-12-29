// The in-browser sandboxes backend (?mock=1), faithful to core/sandbox: the
// same states and transitions (creating → running → pausing → paused →
// resuming → running), limits and errors (what/why/fix), and the live
// events on env.<id>. Commands answer a few shell builtins. The first sandbox
// of an image starts cold, the next ones from its template (D359). One with
// "kernel" in its name cannot resume its memory, to try that path.
import { ApiError } from "@/api/api";
import { jsonBytes } from "@/live/frames";
import { mockServer } from "@/mock/index";
import type { MockServer } from "@/mock/server";
import { mockNodes } from "@/nodes/mock";
import type { ExecChunk, Sandbox, SandboxCreate, SandboxesApi, SandboxExec, SandboxExecResult, SandboxMetrics, SandboxMetricsRange, SandboxSnapshot } from "./api";
import { mockPorts, refreshPorts } from "./ports-mock";

const HOUR = 3_600_000;
const MAX_PER_ENV = 20; // sandbox.max_per_environment
const MAX_TIMEOUT_S = 24 * 3600; // sandbox.timeout_max
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;
const rid = (p: string) => `${p}_${Math.random().toString(36).slice(2, 12)}`;

let instance: SandboxesApi | null = null;
export function mockSandboxes(): SandboxesApi {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  return (instance = createMockSandboxes(server));
}

/** Pretend output of a command line. */
export function fakeRun(cmd: string, name: string): { out: string; code: number } {
  const [word, ...args] = cmd.trim().split(/\s+/);
  switch (word) {
    case "echo":
      return { out: args.join(" ") + "\n", code: 0 };
    case "pwd":
      return { out: "/root\n", code: 0 };
    case "whoami":
      return { out: "root\n", code: 0 };
    case "hostname":
      return { out: name + "\n", code: 0 };
    case "uname":
      return { out: "Linux\n", code: 0 };
    case "ls":
      return { out: "bin  etc  home  root  tmp  usr  var\n", code: 0 };
    case "python3":
    case "python":
      return { out: "42\n", code: 0 };
    case "true":
    case "":
      return { out: "", code: 0 };
    case "false":
      return { out: "", code: 1 };
  }
  return { out: `sh: ${word}: not found\n`, code: 127 };
}

export function createMockSandboxes(server: MockServer, opts: { latency?: number; boot?: number } = {}): SandboxesApi {
  const holder = server.state as typeof server.state & { sandboxes?: Sandbox[]; sandboxSnapshots?: SandboxSnapshot[] };
  const sbs = () => (holder.sandboxes ??= []);
  const snaps = () => (holder.sandboxSnapshots ??= []);
  const wait = () => sleep(opts.latency ?? 60 + Math.random() * 80);
  const boot = opts.boot ?? 1600;
  const env = (envId: string) => {
    const e = server.state.environments.find((x) => x.id === envId);
    if (!e) throw new ApiError(404, "Environment not found", `No environment ${envId}. It may have been deleted.`, "not_found");
    return e;
  };
  const emit = (envId: string, kind: string, id: string, body: unknown) =>
    server.publish(`env.${envId}`, kind, id, body === null ? { case: undefined } : { case: "json", value: jsonBytes(body) });
  const find = (id: string) => {
    const s = sbs().find((x) => x.id === id);
    if (!s) throw new ApiError(404, "No such sandbox", `${id} does not exist: it was deleted, or its timeout deleted it (sandbox.timeout_action).`, "not_found");
    return s;
  };
  const save = (s: Sandbox) => {
    s.updatedAt = new Date().toISOString();
    refreshPorts(s); // exposed ports follow the sandbox (ports-mock.ts)
    emit(s.environmentId, "sandbox.updated", s.id, s);
    return clone(s);
  };
  const conflict = (title: string, detail: string) => new ApiError(409, title, detail, "conflict");
  const ttl = (seconds?: number) => {
    if (seconds && seconds > MAX_TIMEOUT_S) throw new ApiError(422, "Timeout too long", `Asked for ${seconds}s; sandbox.timeout_max allows 24h here.`, "too_long");
    return new Date(Date.now() + (seconds ? seconds * 1000 : HOUR)).toISOString();
  };
  const running = (id: string) => {
    const s = find(id);
    if (s.state === "paused") throw new ApiError(409, "The sandbox is paused", `Resume it first (POST /v1/sandboxes/${id}/resume).`, "paused");
    if (s.state !== "running") throw new ApiError(409, "The sandbox is not running", `It is ${s.state}.`, "not_running");
    return s;
  };
  const after = (ms: number, f: () => void) => setTimeout(f, ms);

  return {
    ...mockPorts({ find, save, wait }),
    async defaults(envId) {
      await wait();
      env(envId);
      const box = (tag: string) => `cr.hf.co/lu2000luk/boxes:${tag}`;
      return {
        presets: [
          { name: "Alpine", image: box("base-alpine") },
          { name: "Ubuntu", image: box("base-ubuntu") },
          { name: "Debian", image: box("base-debian") },
          { name: "Nix", image: box("base-nix") },
        ],
        morePresets: [
          { name: "AI · Ubuntu", image: box("ai-ubuntu") },
          { name: "AI · Debian", image: box("ai-debian") },
          { name: "AI · NixOS", image: box("ai-nixos") },
          { name: "Build · Debian", image: box("build-debian") },
        ],
        image: box("base-alpine"),
        cpu: 1,
        memoryBytes: 2 ** 30,
        network: "isolated",
        timeoutSeconds: 3600,
        timeoutAction: "pause",
        runForever: true,
        ...mockNodes().options(),
      };
    },
    async list(envId) {
      await wait();
      env(envId);
      return clone(sbs().filter((s) => s.environmentId === envId)).reverse();
    },
    async create(envId, body: SandboxCreate, waitRun = true) {
      await wait();
      const e = env(envId);
      if (sbs().filter((s) => s.environmentId === envId).length >= MAX_PER_ENV)
        throw new ApiError(409, "Too many sandboxes", `This environment has ${MAX_PER_ENV} sandboxes, the most sandbox.max_per_environment allows. Delete some, or raise the setting.`, "limit");
      const snap = body.snapshot ? snaps().find((x) => x.id === body.snapshot) : undefined;
      if (body.snapshot && !snap) throw new ApiError(404, "No such snapshot", `${body.snapshot} does not exist (it was deleted).`, "not_found");
      const now = new Date().toISOString();
      const id = rid("sandbox");
      const node = snap?.node ? { id: snap.node, name: snap.nodeName } : mockNodes().options().nodes?.find((n) => n.id !== "server" && (n.id === body.node || n.name === body.node)); // shortcut: auto is the server here
      const s: Sandbox = {
        id,
        environmentId: envId,
        projectId: e.projectId,
        name: body.name || id.slice(-6),
        image: snap?.image ?? (body.image || "cr.hf.co/lu2000luk/boxes:base-alpine"),
        state: "creating",
        message: snap ? `Starting from snapshot ${snap.name}` : "Starting",
        backend: "c/microvm",
        node: node?.id,
        nodeName: node?.name,
        cpu: body.cpu || snap?.cpu || 1,
        memoryBytes: body.memoryBytes || snap?.memoryBytes || 1 << 30,
        network: body.network || (snap?.network as Sandbox["network"]) || "isolated",
        metadata: body.metadata,
        fromSnapshot: snap?.id,
        canCheckpoint: true,
        deleteOnTimeout: !!body.deleteOnTimeout,
        snapshotBeforeDelete: !!body.snapshotBeforeDelete,
        runForever: !!body.runForever,
        timeoutAt: ttl(body.timeoutSeconds),
        createdBy: "usr_mock",
        createdAt: now,
        updatedAt: now,
      };
      const cold = body.filesOnly || (!snap && !sbs().some((x) => x.image === s.image));
      sbs().push(s);
      save(s);
      const up = new Promise<void>((r) =>
        after(cold ? boot : boot / 4, () => {
          if (!sbs().includes(s)) return r();
          s.state = "running";
          s.message = "";
          s.bootMs = s.startMs = cold ? 1100 + Math.round(Math.random() * 500) : 90 + Math.round(Math.random() * 160);
          s.startedFrom = cold ? "cold" : "snapshot";
          save(s);
          r();
        }),
      );
      if (waitRun) await up;
      return clone(s);
    },
    async remove(id) {
      await wait();
      const s = find(id);
      holder.sandboxes = sbs().filter((x) => x !== s);
      emit(s.environmentId, "sandbox.deleted", id, { id });
    },
    async pause(id) {
      await wait();
      const s = find(id);
      if (s.state === "paused") return clone(s);
      if (s.state !== "running") throw conflict("Only a running sandbox can pause", `It is ${s.state}.`);
      s.state = "pausing";
      s.message = "Saving its memory and files";
      save(s);
      await sleep(700);
      s.state = "paused";
      s.message = "";
      s.pausedAt = new Date().toISOString();
      return save(s);
    },
    async resume(id, timeoutSeconds, filesOnly) {
      await wait();
      const s = find(id);
      if (s.state === "running") {
        s.timeoutAt = ttl(timeoutSeconds);
        return save(s);
      }
      if (s.state !== "paused") throw conflict("Only a paused sandbox can resume", `It is ${s.state}.`);
      s.state = "resuming";
      s.message = "Restoring its memory and files";
      save(s);
      await sleep(600);
      if (!filesOnly && /kernel/i.test(s.name)) {
        const why = "its memory was saved on Linux 6.12.0, and this machine is now Linux 6.18.2: memory only goes on under the same processor, kernel and Firecracker. Start it from its files instead: they are all there, and only what was running is lost";
        s.state = "paused";
        s.message = `Resuming failed: ${why}. Its checkpoint is kept: resume again, or delete it.`;
        save(s);
        throw conflict("Cannot resume now", why);
      }
      s.state = "running";
      s.message = "";
      s.startedFrom = filesOnly ? "cold" : "resume";
      s.startMs = filesOnly ? 1240 : 40 + Math.round(Math.random() * 60);
      s.startNote = undefined;
      s.pausedAt = undefined;
      s.timeoutAt = ttl(timeoutSeconds);
      return save(s);
    },
    async setTimeout(id, seconds) {
      await wait();
      const s = find(id);
      s.timeoutAt = ttl(seconds);
      return save(s);
    },
    // shortcut: the mock keeps only timeoutAt and a hold flag, not base and extra buckets; the server's are tested in core/sandbox.
    async keepAlive(id) {
      await wait();
      const s = find(id);
      s.timeoutAt = new Date(Math.max(Date.parse(s.timeoutAt), Date.now() + 20 * 60_000)).toISOString();
      return save(s);
    },
    async addTime(id, seconds) {
      await wait();
      const s = find(id);
      const maxMs = 24 * HOUR;
      const addedMs = Math.min(seconds * 1000, maxMs);
      s.timeoutAt = new Date(Date.parse(s.timeoutAt) + addedMs).toISOString();
      return { sandbox: save(s), leftMs: Date.parse(s.timeoutAt) - Date.now(), addedMs, clipped: addedMs < seconds * 1000, maxMs };
    },
    async hold(id) {
      await wait();
      const s = find(id);
      const leftMs = Math.max(0, Date.parse(s.timeoutAt) - Date.now());
      const at = new Date().toISOString();
      s.timer = { state: "held", baseMs: 20 * 60_000, baseLeftMs: leftMs, extraLeftMs: 0, leftMs, at, holdEndsAt: new Date(Date.now() + HOUR).toISOString(), holdIdleMs: HOUR };
      return save(s);
    },
    async release(id) {
      await wait();
      const s = find(id);
      if (s.timer) s.timeoutAt = new Date(Date.now() + s.timer.leftMs).toISOString();
      s.timer = undefined;
      return save(s);
    },
    async runForever(id, on) {
      await wait();
      const s = find(id);
      if (s.runForever !== on) s.timeoutAt = ttl();
      s.runForever = on;
      s.timer = undefined;
      return save(s);
    },
    async run(id, body: SandboxExec): Promise<SandboxExecResult> {
      await wait();
      const s = running(id);
      const r = fakeRun(body.command ?? (body.args ?? []).join(" "), s.name);
      return { exitCode: r.code, stdout: r.code === 127 ? "" : r.out, stderr: r.code === 127 ? r.out : "", durationMs: 12 };
    },
    async stream(id, body, onChunk: (c: ExecChunk) => void, signal) {
      await wait();
      const s = running(id);
      const cmd = body.command ?? (body.args ?? []).join(" ");
      if (/^(sleep|watch|tail -f|ping)\b/.test(cmd.trim())) {
        for (let i = 1; i <= 5 && !signal?.aborted; i++) {
          onChunk({ stdout: `tick ${i}\n` });
          await sleep(400);
        }
        if (!signal?.aborted) onChunk({ exitCode: 0 });
        return;
      }
      const r = fakeRun(cmd, s.name);
      onChunk(r.code === 127 ? { stderr: r.out } : { stdout: r.out });
      onChunk({ exitCode: r.code });
    },
    async snapshots(envId) {
      await wait();
      env(envId);
      return clone(snaps().filter((x) => x.environmentId === envId)).reverse();
    },
    async snapshot(id, name) {
      await wait();
      const s = find(id);
      if (s.state !== "running") throw conflict("Only a running sandbox can be snapshotted", `It is ${s.state}. Resume it first.`);
      await sleep(500);
      const now = new Date();
      const snap: SandboxSnapshot = {
        id: rid("sbsnap"),
        sandboxId: s.id,
        environmentId: s.environmentId,
        projectId: s.projectId,
        name: name || `${s.name} ${now.toISOString().slice(0, 16).replace("T", " ")}`,
        image: s.image,
        backend: s.backend,
        node: s.node,
        nodeName: s.nodeName,
        cpu: s.cpu,
        memoryBytes: s.memoryBytes,
        network: s.network,
        sizeBytes: 180_000_000 + Math.round(Math.random() * 60_000_000),
        imageDigest: `sha256:${Array.from({ length: 64 }, () => "0123456789abcdef"[Math.floor(Math.random() * 16)]).join("")}`,
        createdBy: "usr_mock",
        createdAt: now.toISOString(),
      };
      snaps().push(snap);
      emit(s.environmentId, "sandbox.snapshot.updated", snap.id, snap);
      return clone(snap);
    },
    async removeSnapshot(id) {
      await wait();
      const snap = snaps().find((x) => x.id === id);
      if (!snap) throw new ApiError(404, "No such snapshot", `${id} does not exist (it was deleted).`, "not_found");
      holder.sandboxSnapshots = snaps().filter((x) => x !== snap);
      emit(snap.environmentId, "sandbox.snapshot.deleted", id, { id });
    },
    async metrics(id, range) {
      await wait();
      return mockMetrics(find(id), range, Date.now());
    },
  };
}

const RANGE_MS: Record<SandboxMetricsRange, number> = { "1m": 6e4, "5m": 3e5, "10m": 6e5, "30m": 18e5, "1h": 36e5 };

/** 120 plausible points over the range: zero before it booted, flat while it isn't running. */
export function mockMetrics(s: Pick<Sandbox, "id" | "state" | "createdAt" | "memoryBytes" | "cpu">, range: SandboxMetricsRange, now: number): SandboxMetrics {
  const n = 120;
  const span = RANGE_MS[range];
  const born = Date.parse(s.createdAt);
  const seed = [...s.id].reduce((h, c) => (h * 31 + c.charCodeAt(0)) >>> 0, 7);
  const wave = (t: number, p: number, k: number) => 0.5 + 0.5 * Math.sin(t / p + ((seed >> k) & 63));
  const out: SandboxMetrics = { t: [], cpu: [], mem: [], rx: [], tx: [], ioRead: [], ioWrite: [], pids: [], memLimit: s.memoryBytes, live: s.state === "running" };
  for (let i = 0; i < n; i++) {
    const t = Math.round(now - span + (span * (i + 1)) / n);
    const on = t >= born && s.state === "running";
    const load = on ? wave(t, 41_000, 1) * wave(t, 7_000, 3) : 0;
    out.t!.push(t);
    out.cpu!.push(on ? s.cpu * (0.03 + 0.6 * load) : 0);
    out.mem!.push(on ? Math.round(s.memoryBytes * (0.18 + 0.25 * wave(t, 90_000, 5))) : 0);
    out.rx!.push(on ? Math.round(2_000 + 400_000 * load) : 0);
    out.tx!.push(on ? Math.round(800 + 90_000 * load) : 0);
    out.ioRead!.push(on ? Math.round(150_000 * load * wave(t, 13_000, 7)) : 0);
    out.ioWrite!.push(on ? Math.round(60_000 * wave(t, 23_000, 9)) : 0);
    out.pids!.push(on ? Math.round(6 + 30 * load) : 0);
  }
  if (!out.live) out.reason = s.state === "paused" ? "It is paused: nothing runs, so it reports no stats, and none were stored in this range. Resume it and readings start within telemetry.collect.stats_interval." : undefined;
  return out;
}

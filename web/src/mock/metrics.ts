// Plausible synthetic metrics. CPU and the network base rate follow
// Ornstein–Uhlenbeck processes (mean-reverting noise, the standard model for
// "jittery but bounded" signals: https://en.wikipedia.org/wiki/Ornstein%E2%80%93Uhlenbeck_process)
// around a diurnal curve; memory drifts up and drops in GC saw-teeth; traffic
// has Poisson bursts that decay exponentially; builds add a CPU plateau.
import type { Resource } from "@/api/types";
import { gpuCount } from "@/gpu/logic";

const MB = 1024 * 1024;

export interface Sample {
  cpu: number;
  mem: number;
  memLimit: number;
  swap?: number;
  /** 0 to 100, and bytes of its own memory. */
  gpu?: number;
  gpuMem?: number;
  rx: number;
  tx: number;
  diskUsed: number;
  diskLimit: number;
  /** Sandboxes only (their backend reports them): processes, disk bytes/s. */
  pids?: number;
  ioRead?: number;
  ioWrite?: number;
}

export interface GenState {
  cpu: number; // OU state, cores
  net: number; // OU state in log space
  mem: number;
  burst: number; // multiplier above 1 that decays
  build: number; // 0..1 ramp
  disk: number;
  swap: number;
  gpu: number;
}

interface Profile {
  cpu: number; // mean cores
  cpuVol: number;
  memBase: number;
  memLimit: number;
  leak: number; // bytes/s drift
  gc: boolean; // saw-tooth GC
  net: number; // mean bytes/s
  txRatio: number; // tx relative to rx
  swap?: number; // what it has on disk in the end
}

export function profileOf(r: Resource): Profile {
  const limit = typeof r.config?.memoryLimit === "number" ? r.config.memoryLimit : 1024 * MB;
  const name = r.name.toLowerCase();
  if (name.includes("redis")) return { cpu: 0.04, cpuVol: 0.02, memBase: 180 * MB, memLimit: limit, leak: 4_000, gc: false, net: 90_000, txRatio: 2.2 };
  if (r.kind === "database") return { cpu: 0.12, cpuVol: 0.06, memBase: 320 * MB, memLimit: limit, leak: 2_000, gc: false, net: 140_000, txRatio: 3 };
  if (name.includes("worker")) return { cpu: 0.5, cpuVol: 0.35, memBase: 260 * MB, memLimit: limit, leak: 60_000, gc: true, net: 30_000, txRatio: 0.6, swap: 120 * MB };
  return { cpu: 0.18, cpuVol: 0.12, memBase: 210 * MB, memLimit: limit, leak: 25_000, gc: true, net: 220_000, txRatio: 4 };
}

export function newGen(r: Resource): GenState {
  const p = profileOf(r);
  return { cpu: p.cpu, net: 0, mem: p.memBase * (1 + Math.random() * 0.2), burst: 0, build: 0, disk: r.volumes.reduce((n, v) => n + v.usedBytes, 0), swap: (p.swap ?? 0) * 0.4, gpu: 62 };
}

function gauss(): number {
  let u = 0;
  while (u === 0) u = Math.random();
  return Math.sqrt(-2 * Math.log(u)) * Math.cos(2 * Math.PI * Math.random());
}

/**
 * Exact Ornstein–Uhlenbeck update: stable for any dt (explicit Euler diverges
 * once theta·dt > 2, which the long-range history steps hit).
 */
export function ou(x: number, mean: number, theta: number, sigma: number, dt: number): number {
  const a = Math.exp(-theta * dt);
  return mean + (x - mean) * a + sigma * Math.sqrt((1 - a * a) / (2 * theta)) * gauss();
}

/** 1 ± 0.35 over the day, peaking mid-afternoon local time. */
function diurnal(tMs: number): number {
  const d = new Date(tMs);
  const h = d.getHours() + d.getMinutes() / 60;
  return 1 + 0.35 * Math.sin((2 * Math.PI * (h - 9)) / 24);
}

/**
 * Advance one resource by dt seconds. `running` = a deployment is serving;
 * `building` = a build is in progress (CPU plateau on the shared node).
 */
export function step(g: GenState, r: Resource, tMs: number, dt: number, running: boolean, building: boolean): Sample {
  const p = profileOf(r);
  const day = diurnal(tMs);
  const sq = Math.sqrt(dt);
  // CPU: OU toward the diurnal mean.
  g.cpu = ou(g.cpu, p.cpu * day, 0.35, p.cpuVol * 0.5, dt);
  g.cpu = Math.max(0.003, g.cpu);
  // Build ramp.
  g.build += ((building ? 1 : 0) - g.build) * Math.min(1, dt * 0.6);
  // Network: OU in log space, plus bursts.
  g.net = ou(g.net, 0, 0.25, 0.25, dt);
  if (Math.random() < 0.025 * dt) g.burst += 2 + Math.random() * 6;
  g.burst *= Math.exp(-dt / 6);
  // Memory: drift, GC drops.
  g.mem += p.leak * dt * (0.6 + Math.random() * 0.8) + gauss() * MB * 0.6 * sq;
  if (p.gc && g.mem > p.memBase * 1.45 && Math.random() < 0.25 * dt) g.mem = p.memBase * (0.92 + Math.random() * 0.1);
  if (!p.gc && g.mem > p.memBase * 1.25) g.mem = p.memBase * 1.25 - Math.random() * MB;
  g.mem = Math.max(p.memBase * 0.6, Math.min(g.mem, p.memLimit * 0.97));
  // Swap: cold memory goes there bit by bit, and some comes back.
  if (p.swap) g.swap = Math.max(0, ou(g.swap, p.swap, 0.004, MB * 0.8, dt));
  // A GPU that answers questions: busy in waves. Voice relay has one and does not use it.
  const gpu = gpuCount(r.config) > 0 && r.id !== "res_voice";
  if (gpu) g.gpu = Math.min(99, Math.max(3, ou(g.gpu, 62 * day, 0.12, 9, dt)));
  // Disk: slow growth.
  const size = r.volumes.reduce((n, v) => n + v.sizeBytes, 0);
  if (size) g.disk = Math.min(size, g.disk + (Math.random() * 600 + 50) * dt);

  if (!running && !building) {
    return { cpu: 0, mem: 0, memLimit: p.memLimit, rx: 0, tx: 0, diskUsed: g.disk, diskLimit: size };
  }
  const traffic = running ? p.net * day * Math.exp(g.net) * (1 + g.burst) : 2_000;
  const cpu = (running ? g.cpu * (1 + g.burst * 0.25) : 0) + g.build * (1.4 + Math.random() * 0.5);
  return {
    cpu,
    mem: running ? g.mem : 0,
    memLimit: p.memLimit,
    swap: running ? g.swap : 0,
    ...(gpu && running && { gpu: g.gpu, gpuMem: (18 + g.gpu / 60) * 1024 * MB }),
    rx: traffic * (0.9 + Math.random() * 0.2) + (building ? 2_500_000 * g.build : 0), // builds pull layers
    tx: traffic * p.txRatio * (0.9 + Math.random() * 0.2),
    diskUsed: g.disk,
    diskLimit: size,
  };
}

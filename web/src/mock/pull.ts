// A simulated image pull for the mock app (D83), shaped like Docker's: the layers are
// listed first with unknown sizes, three download at a time (a size becomes known when
// its layer starts), each is verified, then they extract one by one. The speed and time
// left are smoothed the way core/deploy/pull.go does it, so the card behaves as in production.
import type { MessageInitShape } from "@bufbuild/protobuf";
import type { ImagePull, PullLayerStatus } from "@/api/types";
import type { ImagePullSchema } from "@/gen/kild/live/v1/live_pb";

interface SimLayer {
  id: string;
  size: number;
  status: PullLayerStatus;
  current: number;
  verifyLeft: number;
}

export interface PullSim {
  pull: ImagePull;
  layers: SimLayer[];
  /** Bytes per second the "network" gives now; wobbles. */
  bandwidth: number;
  resolveLeft: number;
  /** When set, the pull fails once this many bytes are down. */
  failAt?: number;
  speedSet: boolean;
  lastDone: number;
}

const hex = (rnd: () => number) => Array.from({ length: 12 }, () => "0123456789abcdef"[Math.floor(rnd() * 16)]).join("");

export function newPullSim(deploymentId: string, resourceId: string, image: string, fail: boolean, rnd = Math.random): PullSim {
  const big = /gitlab|postgres|elastic|jenkins|sonar/i.test(image);
  const n = 4 + Math.floor(rnd() * (big ? 9 : 5));
  const layers: SimLayer[] = Array.from({ length: n }, (_, i) => ({
    id: hex(rnd),
    // A few large layers and many small ones, like real images.
    size: Math.round((i === 0 && big ? 380 : rnd() < 0.3 ? 40 + rnd() * (big ? 260 : 60) : 0.2 + rnd() * 8) * 2 ** 20),
    status: i === 0 && rnd() < 0.6 ? "exists" : "waiting",
    current: 0,
    verifyLeft: 0,
  }));
  const total = layers.reduce((s, l) => s + (l.status === "exists" ? 0 : l.size), 0);
  return {
    pull: {
      deploymentId,
      resourceId,
      image,
      phase: "resolving",
      doneBytes: 0,
      totalBytes: 0,
      layersUnknown: 0,
      bytesPerSec: 0,
      etaMs: -1,
      layers: [],
      cached: false,
      startedAtMs: Date.now(),
    },
    layers,
    bandwidth: (big ? 28 : 14) * 2 ** 20,
    resolveLeft: 700,
    failAt: fail ? total * (0.3 + rnd() * 0.4) : undefined,
    speedSet: false,
    lastDone: 0,
  };
}

/** Advances the simulation by dtMs and returns the pull as the server would publish it. */
export function stepPull(sim: PullSim, dtMs: number, rnd = Math.random): ImagePull {
  const p = sim.pull;
  if (p.phase === "done" || p.phase === "failed") return p;
  if (sim.resolveLeft > 0) {
    sim.resolveLeft -= dtMs;
    if (sim.resolveLeft > 0) return p;
  }
  sim.bandwidth = Math.max(2 * 2 ** 20, sim.bandwidth * (0.85 + rnd() * 0.3));
  const fetchable = sim.layers.filter((l) => l.status !== "exists");
  // Up to three layers download at once, like Docker's max-concurrent-downloads.
  for (const l of fetchable) {
    if (sim.layers.filter((x) => x.status === "downloading").length >= 3) break;
    if (l.status === "waiting") l.status = "downloading";
  }
  const active = sim.layers.filter((l) => l.status === "downloading");
  for (const l of active) {
    l.current = Math.min(l.size, l.current + (sim.bandwidth * dtMs) / 1000 / active.length);
    if (l.current >= l.size) {
      l.status = "verifying";
      l.verifyLeft = 300;
    }
  }
  for (const l of sim.layers)
    if (l.status === "verifying" && (l.verifyLeft -= dtMs) <= 0) {
      l.status = "downloaded";
    }
  const allDown = fetchable.every((l) => l.status === "downloaded" || l.status === "extracting" || l.status === "done");
  if (allDown) {
    // Extraction is local and faster than the network; one layer at a time.
    const l = fetchable.find((x) => x.status !== "done");
    if (l) {
      if (l.status === "downloaded") {
        l.status = "extracting";
        l.current = 0;
      }
      l.current = Math.min(l.size, l.current + (160 * 2 ** 20 * dtMs) / 1000);
      if (l.current >= l.size) l.status = "done";
    }
  }
  const totalBytes = fetchable.reduce((s, l) => s + (l.status === "waiting" ? 0 : l.size), 0);
  const doneBytes = fetchable.reduce((s, l) => s + (l.status === "downloading" || l.status === "waiting" ? l.current : l.size), 0);
  const phase = fetchable.every((l) => l.status === "done") ? "done" : allDown ? "extracting" : "downloading";
  // EWMA with a 5 s time constant (deploy.pull.speed_window's default).
  const inst = ((doneBytes - sim.lastDone) * 1000) / Math.max(1, dtMs);
  sim.lastDone = doneBytes;
  let bps = 0;
  if (phase === "downloading") {
    bps = sim.speedSet ? p.bytesPerSec + (1 - Math.exp(-dtMs / 5000)) * (inst - p.bytesPerSec) : inst;
    sim.speedSet = true;
  }
  const layersUnknown = fetchable.filter((l) => l.status === "waiting").length;
  const next: ImagePull = {
    ...p,
    phase,
    doneBytes: Math.round(doneBytes),
    totalBytes,
    savedBytes: p.to ? fetchable.slice(0, 2).reduce((s, l) => s + (l.status === "waiting" ? 0 : l.size), 0) : undefined, // the base image's come first
    savedFrom: p.to && fetchable.length ? "docker.io" : undefined,
    layersUnknown,
    bytesPerSec: bps,
    etaMs: phase === "downloading" && layersUnknown === 0 && bps >= 1 ? Math.round(((totalBytes - doneBytes) / bps) * 1000) : -1,
    layers: sim.layers.map((l) => ({
      id: l.id,
      status: l.status,
      current: Math.round(l.status === "exists" ? 0 : l.status === "verifying" || l.status === "downloaded" || l.status === "done" ? l.size : l.current),
      total: l.status === "waiting" || l.status === "exists" ? 0 : l.size,
      from: p.to && l.status !== "waiting" && fetchable.indexOf(l) >= 0 && fetchable.indexOf(l) < 2 ? "docker.io" : undefined,
    })),
    finishedAtMs: phase === "done" ? Date.now() : undefined,
  };
  if (sim.failAt !== undefined && doneBytes >= sim.failAt) {
    next.phase = "failed";
    next.bytesPerSec = 0;
    next.etaMs = -1;
    next.finishedAtMs = Date.now();
    next.reason = "network";
    next.error =
      `pull ${p.image}: Get "https://registry-1.docker.io/v2/": net/http: TLS handshake timeout. The daemon cannot reach the registry: ` +
      "check this server's internet connection and DNS (`resolvectl status`), and a proxy the daemon needs (`systemctl show docker --property Environment`); then redeploy";
  }
  sim.pull = next;
  return next;
}

/** The live event payload for a pull (kild.live.v1.ImagePull). */
export function pullEvent(p: ImagePull): MessageInitShape<typeof ImagePullSchema> {
  return {
    deploymentId: p.deploymentId,
    resourceId: p.resourceId,
    image: p.image,
    phase: p.phase,
    doneBytes: BigInt(p.doneBytes),
    totalBytes: BigInt(p.totalBytes),
    savedBytes: BigInt(p.savedBytes ?? 0),
    savedFrom: p.savedFrom ?? "",
    layersUnknown: p.layersUnknown,
    bytesPerSec: p.bytesPerSec,
    etaMs: BigInt(p.etaMs),
    layers: p.layers.map((l) => ({ id: l.id, status: l.status, current: BigInt(l.current), total: BigInt(l.total), from: l.from ?? "" })),
    startedAtMs: BigInt(p.startedAtMs),
    finishedAtMs: BigInt(p.finishedAtMs ?? 0),
    cached: p.cached,
    to: p.to ?? "",
    error: p.error ?? "",
    reason: p.reason ?? "",
  };
}

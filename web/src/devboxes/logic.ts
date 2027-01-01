// Pure parts of the Dev boxes page: what a state means, which spinner it
// draws, which actions run for whom, the idle countdown and the quota line.
// Local types only (no generated ones), so the tests run without codegen.

export type DevboxState = "creating" | "setting_up" | "running" | "stopping" | "stopped" | "starting" | "setup_failed" | "failed";
export type PortState = "provisioning" | "ready" | "paused" | "error" | "not_listening";

/** The fields of a dev box this file reads (a subset of the API's Devbox). */
export interface BoxLike {
  state: DevboxState;
  step?: string;
  ownerId: string;
  sandboxId?: string;
  diskBytes: number;
  idleAt?: string;
  idleReason?: string;
  /** The other machine it is on (D350); absent: the server's. */
  nodeName?: string;
  ports?: { editor?: boolean; openUrl?: string; url?: string; state: PortState; message?: string }[];
}

export const stateLabel: Record<DevboxState, string> = {
  creating: "Booting",
  setting_up: "Setting up",
  running: "Running",
  stopping: "Stopping",
  stopped: "Stopped",
  starting: "Starting",
  setup_failed: "Setup failed",
  failed: "Failed",
};

export type Tone = "live" | "building" | "restarting" | "paused" | "crashed" | "old";

export function stateTone(s: DevboxState): Tone {
  switch (s) {
    case "running":
      return "live";
    case "creating":
    case "setting_up":
    case "starting":
      return "building";
    case "stopping":
      return "restarting";
    case "stopped":
      return "paused";
    case "setup_failed":
    case "failed":
      return "crashed";
  }
  return "old";
}

export const busy = (s: DevboxState) => s === "creating" || s === "setting_up" || s === "starting" || s === "stopping";

/** Setup steps that build an image (devbox_setup.go: build, features as build layers). */
const BUILD_STEPS = new Set(["build", "features"]);

/**
 * The spinner a state draws (CLAUDE.md): classic while an image builds, trace
 * while a sandbox boots or sets up, classic for the rest of busy, none at rest.
 */
export function spinnerOf(b: Pick<BoxLike, "state" | "step">): "classic" | "trace" | null {
  if (!busy(b.state)) return null;
  if (b.state === "setting_up" && b.step && BUILD_STEPS.has(b.step)) return "classic";
  return b.state === "stopping" ? "classic" : "trace";
}

/** The setup step as people say it ("onCreateCommand" stays as written: it is the devcontainer.json key). */
export function stepLabel(step: string | undefined): string {
  switch (step) {
    case "boot":
      return "Starting its sandbox";
    case "image":
      return "Pulling the image";
    case "clone":
      return "Checking out";
    case "build":
      return "Building the image";
    case "features":
      return "Installing features";
    case "update":
      return "Pulling the branch";
    case undefined:
    case "":
      return "";
  }
  return `Running ${step}`;
}

export type Action = "open" | "shell" | "ssh" | "start" | "stop" | "rebuild" | "delete";

/**
 * Why each action is unavailable (a reason, shown on the disabled row) or
 * false when it can run. Owners do everything; project managers stop and
 * delete anyone's (ops_devboxes.go devboxAccess); everyone else only looks.
 */
export function can(b: BoxLike, me: { id: string; manager: boolean }): Record<Action, string | false> {
  const owner = b.ownerId === me.id;
  const notOwner = "Only its owner opens it: dev boxes are personal";
  const running = b.state === "running";
  const editor = b.ports?.find((p) => p.editor);
  const failed = b.state === "setup_failed" || b.state === "failed";
  const notRunning = busy(b.state) ? "Wait until it is running" : failed ? "Its setup failed: fix what its log says, then Retry setup" : "Start it first";
  // After a failed setup its sandbox stays up, so its owner can look inside and fix it.
  const inside = !owner ? notOwner : !running && b.state !== "setup_failed" ? notRunning : !b.sandboxId ? "It has no sandbox yet" : false;
  return {
    open: !owner ? notOwner : !running ? notRunning : !editor ? "Its editor has no port yet. If it stays so, Rebuild it" : editor.state === "error" ? editor.message || "The router cannot serve its editor" : !editor.url ? "Its editor's address is not ready yet" : false,
    shell: inside,
    ssh: inside,
    start: !owner ? "Only its owner starts it" : b.state === "stopped" ? false : failed ? "Rebuild it instead" : "It is not stopped",
    stop: !owner && !me.manager ? "Only its owner or a project admin stops it" : running || b.state === "setup_failed" || b.state === "setting_up" || b.state === "starting" || b.state === "creating" ? false : "It is not running",
    rebuild: !owner ? "Only its owner rebuilds it" : b.state === "stopping" || b.state === "creating" ? "Wait until it settles" : false,
    delete: !owner && !me.manager ? "Only its owner or a project admin deletes it" : false,
  };
}

/** A line of the setup log: a step, how it ended, or what a command printed (devbox_setup.go: ▸, ✓, ✗). */
export function logTone(line: string): "step" | "done" | "error" | null {
  if (line.startsWith("▸ ")) return "step";
  if (line.startsWith("✓ ")) return "done";
  return line.startsWith("✗ ") || /^(npm ERR!|error:|error |fatal:)/i.test(line) ? "error" : null;
}

/** "12m 05s"-style time left; "stopping" once past. */
export function leftText(ms: number): string {
  if (!(ms > 0)) return "stopping";
  const s = Math.floor(ms / 1000);
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m ${String(s % 60).padStart(2, "0")}s`;
  const h = Math.floor(m / 60);
  return `${h}h ${String(m % 60).padStart(2, "0")}m`;
}

export type Idle = { kind: "counting"; ms: number; text: string; soon: boolean } | { kind: "kept"; text: string } | null;

/**
 * The idle line of a running dev box: a countdown to idleAt, or why it is not
 * counting (idleReason: terminal, held, off). Null when not running.
 */
export function idleOf(b: Pick<BoxLike, "state" | "idleAt" | "idleReason">, now: number, warnMs: number): Idle {
  if (b.state !== "running") return null;
  if (b.idleAt) {
    const ms = Date.parse(b.idleAt) - now;
    return { kind: "counting", ms: Math.max(0, ms), text: ms > 0 ? `Stops in ${leftText(ms)}` : "Stopping", soon: ms <= warnMs };
  }
  switch (b.idleReason) {
    case "terminal":
      return { kind: "kept", text: "Kept up: a terminal is open" };
    case "held":
      return { kind: "kept", text: "Kept up: held" };
    case "off":
      return { kind: "kept", text: "Never stops when idle" };
  }
  return { kind: "kept", text: "Kept up: in use" };
}

export interface Quota {
  running: number;
  total: number;
  diskBytes: number;
}

/** Your running and total dev boxes and their disk, counted like the server does (devbox.go checkQuota): a failed setup whose sandbox is still up runs too. */
export function quotaOf(items: Pick<BoxLike, "ownerId" | "state" | "diskBytes" | "sandboxId">[], me: string): Quota {
  const q = { running: 0, total: 0, diskBytes: 0 };
  for (const b of items) {
    if (b.ownerId !== me) continue;
    q.total++;
    q.diskBytes += b.diskBytes;
    if (b.state === "creating" || b.state === "setting_up" || b.state === "running" || b.state === "starting" || (b.state === "setup_failed" && b.sandboxId)) q.running++;
  }
  return q;
}

/** "1 of 2 running"; max 0 means no limit. */
export const quotaText = (n: number, max: number, what: string) => (max > 0 ? `${n} of ${max} ${what}` : `${n} ${what}`);

/** Fill of a quota meter, 0..1 (0 when unlimited). */
export const quotaFill = (n: number, max: number) => (max > 0 ? Math.min(1, n / max) : 0);

/** Why a create would be refused before asking the server (null: go ahead). The server still decides. */
export function quotaBlock(q: Quota, l: { maxRunning: number; maxTotal: number }): string | null {
  if (l.maxTotal > 0 && q.total >= l.maxTotal) return `You have ${q.total} of ${l.maxTotal} dev boxes (devbox.user.max_total). Delete one you no longer need first.`;
  if (l.maxRunning > 0 && q.running >= l.maxRunning) return `${q.running} of ${l.maxRunning} of yours are running (devbox.user.max_running). Stop one first; stopped ones keep their files.`;
  return null;
}

export const portStateText: Record<PortState, string> = {
  provisioning: "Starting",
  ready: "Ready",
  paused: "Paused",
  error: "Error",
  not_listening: "Not listening",
};

/** What a port's state means and how to fix it, for its tooltip. */
export function portHint(state: PortState, port: number): string {
  switch (state) {
    case "not_listening":
      return `Kild serves this address, but nothing in the dev box listens on port ${port} yet. Start your app and bind it to 0.0.0.0 (not 127.0.0.1).`;
    case "paused":
      return "The dev box is stopped. Start it to reach this port.";
    case "provisioning":
      return "The router is setting up its address.";
    case "error":
      return "The router could not serve it; the message says why.";
  }
  return "Private: only you reach it, with your session's token.";
}

/** Why the ports of a running dev box on another machine are out of reach, once for all of them; undefined: they are not. */
export const cutOff = (b: BoxLike) => (b.state === "running" && b.nodeName ? b.ports?.find((p) => p.state === "error" && p.message)?.message : undefined);

const GiB = 1024 ** 3;
export const toGiB = (bytes: number) => Math.round((bytes / GiB) * 10) / 10;
export const fromGiB = (g: number) => Math.round(g * GiB);

/** A positive number from a field, or undefined for empty; NaN-safe. */
export function parsePositive(s: string): number | undefined | "bad" {
  const t = s.trim();
  if (!t) return undefined;
  const n = Number(t);
  return Number.isFinite(n) && n > 0 ? n : "bad";
}

/** A branch name git accepts, loosely (the server checks it exactly). */
export const branchOk = (b: string) => !b || (/^[\w./-]+$/.test(b) && !b.includes("..") && !b.startsWith("/") && !b.endsWith("/"));

/** A name the server accepts (devbox.go devName): starts with a letter or digit, then letters, digits, spaces, . _ -, at most 63. */
export const nameOk = (n: string) => !n || /^[A-Za-z0-9][A-Za-z0-9 ._-]{0,62}$/.test(n);

/** The default name the server gives (devbox.go Create): repo name, then branch. */
export const defaultName = (repo: string, branch: string) => {
  const base = repo.split("/").filter(Boolean).pop() ?? "";
  return branch ? `${base} ${branch}` : base;
};

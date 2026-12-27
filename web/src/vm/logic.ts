// Virtual machines without React: the image list grouped for the picker, a
// machine's state in words and what it allows, and the checks and texts of the
// form. Tested in logic.test.ts.
import type { Icon, Resource } from "@/api/types";
import { bytes } from "@/lib/format";
import type { StateTone } from "@/ui/status";
import type { VmImageView, VmView } from "./api";
import { osLogos } from "./logos";

export const MIB = 2 ** 20;
export const GIB = 2 ** 30;
export const GUIDE = "https://github.com/oxums/kild/blob/master/site/src/content/docs/guides/virtual-machines.mdx";
/** The component that runs machines (deploy.ComponentVM). */
export const VM_COMPONENT = "c/kvm";

// ---------------------------------------------------------------- systems

/** What fills the first row of tiles; the rest follows by name. */
const ORDER = ["debian", "ubuntu", "fedora", "alpine", "rockylinux", "almalinux", "archlinux", "opensuse", "centos"];
const names: Record<string, string> = { ubuntu: "Ubuntu", oracle: "Oracle Linux", amazonlinux: "Amazon Linux", openeuler: "openEuler", devuan: "Devuan", alt: "ALT Linux" };
/** The user cloud-init makes, where it isn't named after the system. */
const users: Record<string, string> = { rockylinux: "rocky", archlinux: "arch" };
const sameUser = new Set(["debian", "ubuntu", "fedora", "alpine", "almalinux", "opensuse"]);

export const osOf = (alias: string) => alias.split("/")[0]!.toLowerCase();
const versionOf = (alias: string) => alias.split("/")[1] ?? "";
export const osName = (key: string, given?: string) => osLogos[key]?.name ?? names[key] ?? (given || key.charAt(0).toUpperCase() + key.slice(1));

/** "Debian 13"; a system without releases ("archlinux/current") is its name alone. */
export const systemName = (alias: string | undefined) => (alias ? `${osName(osOf(alias))} ${versionOf(alias)}`.replace(/ (current)?$/, "") : "");

export const vmIcon = (alias: string): Icon => {
  const key = osOf(alias);
  return key === "ubuntu" || osLogos[key] ? { kind: "svgl", value: key } : { kind: "lucide", value: "monitor" };
};

export const loginUser = (alias: string | undefined) => {
  const key = osOf(alias ?? "");
  return users[key] ?? (sameUser.has(key) ? key : undefined);
};

export interface Release {
  alias: string;
  version: string;
  /** Its codename, when it says more than the version. */
  codename?: string;
  /** Not "cloud" or "default": told apart by it. */
  variant?: string;
  sizeBytes: number;
}
export interface System {
  key: string;
  name: string;
  releases: Release[];
}

/** Newest first: numbers down, then names (current, edge, sid) up. */
export function byVersion(a: string, b: string): number {
  const na = /^\d/.test(a);
  const nb = /^\d/.test(b);
  if (na !== nb) return na ? -1 : 1;
  return na ? b.localeCompare(a, "en", { numeric: true }) : a.localeCompare(b);
}

const rank = (key: string) => (ORDER.indexOf(key) + 1 || ORDER.length + 1);

/** What a tile starts with: the newest release; of Ubuntu the newest one with long support (24.04, not 25.10). */
export const usual = (s: System) => (s.key === "ubuntu" && s.releases.find((r) => /^\d*[02468]\.04$/.test(r.version))) || s.releases[0]!;

/** The systems that take SSH keys and cloud-init, and the rest. */
export function groupSystems(images: readonly VmImageView[]): { cloud: System[]; other: System[] } {
  const group = (list: readonly VmImageView[]): System[] => {
    const by = new Map<string, System>();
    for (const i of list) {
      const key = osOf(i.alias);
      const s = by.get(key) ?? { key, name: osName(key, i.os), releases: [] };
      const version = versionOf(i.alias);
      s.releases.push({
        alias: i.alias,
        version,
        codename: i.release && i.release.toLowerCase() !== version.toLowerCase() ? i.release : undefined,
        variant: i.variant && i.variant !== "cloud" && i.variant !== "default" ? i.variant : undefined,
        sizeBytes: i.sizeBytes,
      });
      by.set(key, s);
    }
    for (const s of by.values()) s.releases.sort((a, b) => byVersion(a.version, b.version) || (a.variant ?? "").localeCompare(b.variant ?? ""));
    return [...by.values()].sort((a, b) => rank(a.key) - rank(b.key) || a.name.localeCompare(b.name));
  };
  return { cloud: group(images.filter((i) => i.cloudInit)), other: group(images.filter((i) => !i.cloudInit)) };
}

// ---------------------------------------------------------------- state

/** What a person asked for that the server is still doing. */
export type Pending = "start" | "stop" | "restart" | "force" | "snapshot" | "restore";
export type MachineState = "none" | "creating" | "starting" | "running" | "restarting" | "stopping" | "off" | "crashed" | "failed" | "unknown";

export interface Machine {
  state: MachineState;
  label: string;
  tone: StateTone;
  /** Something is on its way; the buttons wait. */
  busy: boolean;
  /** The system is on, or booting: its console answers. */
  on: boolean;
  /** No answer of the machine alone: what runs it is there, and can cut its power. */
  hung: boolean;
}

const LABEL: Record<MachineState, string> = {
  none: "Not deployed",
  creating: "Creating…",
  starting: "Starting…",
  running: "Running",
  restarting: "Restarting…",
  stopping: "Shutting down…",
  off: "Off",
  crashed: "Crashed",
  failed: "Failed",
  unknown: "No answer",
};
const TONE: Record<MachineState, StateTone> = {
  none: "old",
  creating: "building",
  starting: "building",
  running: "live",
  restarting: "restarting",
  stopping: "restarting",
  off: "paused",
  crashed: "crashed",
  failed: "crashed",
  unknown: "old",
};

/** What is wrong with a machine that is there: no network, or changed in Incus by somebody. Its status has the rest. */
export function troubleOf(v: Pick<VmView, "state" | "message"> | undefined, status: Resource["status"] | undefined): string | undefined {
  return (v?.state === "running" || v?.state === "stopped") && v.message !== status?.message ? v.message || undefined : undefined;
}

/**
 * The state of a machine. Its deployment moves live (resource.status), so it
 * leads; the machine's own view says more where a deployment cannot: shutting
 * down, no answer. What was just asked for leads both.
 */
export function machineOf(status: Resource["status"] | undefined, view?: Pick<VmView, "state"> & { name?: string }, pending?: Pending): Machine {
  const of = (state: MachineState): Machine => ({
    state,
    label: LABEL[state],
    tone: TONE[state],
    busy: state === "creating" || state === "starting" || state === "restarting" || state === "stopping",
    on: state === "running" || state === "starting" || state === "restarting" || state === "stopping",
    hung: state === "unknown" && !!view?.name,
  });
  if (!status) return of("none");
  if (pending === "start") return of("starting");
  if (pending === "stop" || pending === "force") return of("stopping");
  if (pending === "restore") return { ...of("restarting"), label: "Restoring…" };
  if (pending === "restart" || status.restarting) return of("restarting");
  switch (status.state) {
    case "paused":
      return of(/^resuming/i.test(status.message ?? "") ? "starting" : "off");
    case "active":
    case "sleeping":
      return of(view?.state === "stopping" || view?.state === "starting" || view?.state === "unknown" ? view.state : view?.state === "failed" ? "crashed" : "running");
    case "queued":
    case "waiting":
    case "building":
    case "deploying":
      return of("creating");
    case "crashed":
      return of("crashed");
    case "failed":
      return of("failed");
    default:
      return of("none");
  }
}

export type PowerAction = "start" | "stop" | "restart" | "forceOff" | "snapshot";

/** Why a machine can't do that now, or false. */
export function cannot(action: PowerAction, m: Machine, pending?: Pending): string | false {
  if (m.state === "none") return "Deploy it first: that makes the machine and starts it";
  if (pending === "snapshot") return "A snapshot is being taken";
  if (m.state === "creating") return "It is still being made";
  if (m.state === "unknown") return !m.hung ? "What runs it does not answer: see Settings › Components" : action === "forceOff" ? false : "It does not answer: force it off, then start it";
  // The power can be cut while the system takes its time to shut down.
  if (action === "forceOff") return m.on ? false : "It is off already";
  if (m.busy) return `Wait: ${m.label.replace("…", "").toLowerCase()}`;
  if (action === "start") return m.state === "running" ? "It runs already" : m.state === "failed" || m.state === "crashed" ? "Its last deployment failed: deploy it again, which starts it with its disk as it is" : false;
  if (action === "snapshot") return m.state === "running" || m.state === "off" ? false : "Its last deployment failed: deploy it again first";
  return m.state === "running" ? false : "It is off";
}

/**
 * Its disk exists, so what is read once cannot change any more (checkVMStage in
 * core/api/ops_vms.go). One that could not be made takes corrections. Deployed
 * and not read yet counts as made: else the picker shows first and folds up
 * under the pointer.
 */
export const isMade = (status: Resource["status"] | undefined, view?: Pick<VmView, "state">) =>
  !!status && view?.state !== "none" && view?.state !== "creating" && !(view?.state === "failed" && status.state === "failed");

/** Why there is no answer and what to do, in the server's words (vmViewOf in core/api/ops_vms.go), without what the title says. */
export const awayWhy = (v: Pick<VmView, "message"> | undefined) =>
  v?.message?.replace(/^What runs this machine does not answer: /, "") || "Open Settings › Components and press Test connection on Virtual machines: it says what is wrong and how to fix it.";

// ---------------------------------------------------------------- the form

/** What a vm's config may say about its size, with vmSchema's defaults. */
export const sizeOf = (c: Record<string, unknown> | undefined) => ({
  cpu: Number(c?.cpuLimit) || 2,
  memory: Number(c?.memoryLimit) || 2 * GIB,
  disk: Number(c?.sizeBytes) || 20 * GIB,
});
/** "2 vCPU · 4gb · 20gb disk" */
export const sizeText = (s: { cpu: number; memory: number; disk?: number }) => `${s.cpu} vCPU · ${bytes(s.memory)}${s.disk ? ` · ${bytes(s.disk)} disk` : ""}`;

const KEY = /^(ssh-(ed25519|rsa)|ecdsa-sha2-nistp(256|384|521)|sk-(ssh-ed25519|ecdsa-sha2-nistp256)@openssh\.com)\s+[A-Za-z0-9+/=]{20,}(\s.*)?$/;

/** Why a pasted line is no public SSH key, or undefined. */
export function keyError(line: string): string | undefined {
  const t = line.trim();
  if (!t) return undefined;
  if (/PRIVATE KEY/.test(t)) return "That is the private key: never paste it anywhere. Copy the line from the .pub file beside it: cat ~/.ssh/id_ed25519.pub";
  if (!KEY.test(t)) return "That is not a public key. It is one line that starts with ssh-ed25519 or ssh-rsa: cat ~/.ssh/id_ed25519.pub. No key yet? ssh-keygen -t ed25519";
  return undefined;
}
/** Two lines are one key when their type and body match; the comment is a note. */
export const sameKey = (a: string, b: string) => a.trim().split(/\s+/).slice(0, 2).join(" ") === b.trim().split(/\s+/).slice(0, 2).join(" ");

/** What cloud-init would ignore without a word (checkCloudInit in core/api/ops_vms.go), or undefined. */
export function cloudInitError(text: string): string | undefined {
  const head = text.trim().split("\n")[0]!.trim();
  if (!head || /^(#cloud-config|#!|#include|## template:)/.test(head) || /^content-type: multipart\//i.test(head)) return undefined;
  return "The first line has to say what it is: #cloud-config for a YAML document, or #!/bin/sh for a script.";
}

/** The first size at or above `n`, as an index into the slider's stops. */
export const stopIndex = (stops: readonly number[], n: number) => {
  const i = stops.findIndex((s) => s >= n);
  return i < 0 ? stops.length - 1 : i;
};

// ---------------------------------------------------------------- snapshots

/** "before-the-upgrade-20261223-101500" → "before the upgrade"; without a name of its own: "". */
export const snapshotTitle = (name: string) => name.replace(/-?\d{8}-\d{6}$/, "").replaceAll("-", " ");

export const CLEAN = {
  yes: { label: "Clean", tip: "The guest agent held all writes for that moment, so every file on the disk is whole." },
  no: { label: "As after a power cut", tip: "No guest agent held the writes. Systems and databases recover from that; a program in the middle of writing a file may not." },
} as const;

/** "up 12m", "up 4h", "up 3d 4h": how long it runs. */
export function upFor(startedAt: string, now: number): string {
  const m = Math.max(0, Math.floor((now - Date.parse(startedAt)) / 60_000));
  const h = Math.floor(m / 60);
  return m < 1 ? "just started" : h < 1 ? `up ${m}m` : h < 24 ? `up ${h}h` : `up ${Math.floor(h / 24)}d${h % 24 ? ` ${h % 24}h` : ""}`;
}

export const plural = (n: number, one: string, many = `${one}s`) => `${n} ${n === 1 ? one : many}`;

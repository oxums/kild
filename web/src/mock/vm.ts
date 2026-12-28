// The in-browser machines (?mock=1), as core/api/ops_vms.go answers: power
// moves the resource's deployment (stop pauses it, start resumes it), a machine
// that is new boots, gets its address after a moment and runs cloud-init, and
// one of the seeds ignores the shutdown (409 vm_ignored_stop). Its console is a
// login prompt with a handful of commands; `sudo poweroff` there turns it off.
import { ApiError } from "@/api/api";
import type { Resource } from "@/api/types";
import type { VmImageView, VmSnapshotView, VmView, VMApi } from "@/vm/api";
import { GIB, loginUser, MIB, systemName } from "@/vm/logic";
import { manyImages, vmFacts, vmImages, vmScene } from "@/vm/mock-seed";
import { mockServer } from "./index";

interface Box {
  address?: string;
  hostname: string;
  agent: boolean;
  startedAt?: number;
  used: number;
  cloudInit?: VmView["cloudInit"];
  trouble?: string;
  /** Until then cloud-init runs. */
  initUntil?: number;
  snapshots: VmSnapshotView[];
  note?: string;
  ignoresStop?: boolean;
}

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const slug = (s: string) => s.toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-|-$/g, "");
const boxes = new Map<string, Box>();
/** Open consoles by machine, told when it goes off. */
const watchers = new Map<string, Set<() => void>>();

const srv = () => {
  const s = mockServer();
  if (!s) throw new Error("The mock backend isn't running");
  return s;
};

function resourceOf(id: string): Resource {
  const r = srv().headResource(id);
  if (!r) throw new ApiError(404, "No such machine", "It is staged but not deployed, or it was deleted. Deploy it first (Review in the canvas bar).", "not_found");
  if (r.kind !== "vm") throw new ApiError(404, "Not a virtual machine", `${r.name} is a ${r.kind}.`, "not_a_vm");
  return r;
}

function boxOf(r: Resource): Box {
  let b = boxes.get(r.id);
  if (b) return b;
  const f = vmFacts[r.id];
  const now = Date.now();
  if (f) {
    const { up, snapshots, ...rest } = f;
    b = { ...rest, hostname: f.hostname ?? slug(r.name), startedAt: up === undefined ? undefined : now - up, snapshots: snapshots.map(({ ago, ...s }) => ({ ...s, createdAt: new Date(now - ago).toISOString() })) };
    if (r.id === "res_vm_build" && vmScene() === "many")
      b.snapshots.push(...Array.from({ length: 40 }, (_, i) => ({ name: `nightly-job-with-a-rather-long-name-${40 - i}-20261101-020000`, createdAt: new Date(now - (23 + i) * 86_400_000).toISOString(), clean: i % 5 !== 0, sizeBytes: (i % 7) * 310 * MIB })));
  } else {
    const cloud = !!r.source?.image?.endsWith("/cloud");
    b = { hostname: slug(r.name), agent: false, used: 1.1 * GIB, snapshots: [], cloudInit: cloud ? { status: "running", errors: [] } : undefined };
  }
  boxes.set(r.id, b);
  return b;
}

/** Where its deployment and what happened since put it; a new machine gets its address and agent a moment after it booted. */
function viewOf(r: Resource): VmView {
  const b = boxOf(r);
  if (r.status && vmScene() === "away") return { id: r.id, environmentId: r.environmentId, state: "unknown", hostname: b.hostname, agent: false, diskBytes: 0, diskUsedBytes: 0, snapshots: [], message: AWAY };
  const st = r.status?.state;
  const now = Date.now();
  const on = st === "active" || st === "crashed";
  if (on && !b.startedAt) {
    b.startedAt = now;
    if (b.cloudInit?.status === "running") b.initUntil = now + 9_000;
  }
  const up = b.startedAt ? now - b.startedAt : 0;
  if (on && !vmFacts[r.id]) {
    if (up > 4_000) b.address ??= `10.42.0.${30 + boxes.size}`;
    if (up > 6_000) b.agent = true;
    if (b.initUntil && now > b.initUntil && b.cloudInit?.status === "running")
      b.cloudInit = /fail/i.test(String(r.config?.cloudInit ?? "")) ? { status: "error", errors: ["scripts_user: a command failed (exit code 1)"], log: "sh: line 1: fail: command not found\nCloud-init finished with errors." } : { status: "done", errors: [] };
  }
  const state: VmView["state"] = !r.status ? "none" : st === "paused" ? "stopped" : st === "failed" ? "failed" : st === "crashed" ? "failed" : r.status.restarting ? "starting" : on ? "running" : "creating";
  const running = state === "running" || state === "starting";
  const hung = running && vmScene() === "hung";
  return {
    id: r.id,
    environmentId: r.environmentId,
    state: hung ? "unknown" : state,
    name: `kild-${r.id}`,
    image: r.source?.image,
    message: hung ? `Incus cannot say how this machine is. Ask it: sudo incus info --project kild --show-log kild-${r.id}` : (b.trouble ?? r.status?.message),
    address: running ? b.address : undefined,
    hostname: b.hostname,
    agent: running && b.agent,
    startedAt: running && b.startedAt ? new Date(b.startedAt).toISOString() : undefined,
    diskBytes: Number(r.config?.sizeBytes ?? 20 * GIB),
    diskUsedBytes: b.used,
    cloudInit: b.cloudInit,
    snapshots: b.snapshots.map((s) => ({ ...s })),
    note: b.note,
  };
}

/** Incus is off: the server knows nothing but that (vmViewOf). */
const AWAY =
  "What runs this machine does not answer: Incus does not answer on /var/lib/incus/unix.socket (connect: connection refused). Machines that run go on running meanwhile. Look at it with `sudo systemctl status incus`, and start it with `sudo systemctl start incus`";

const say = (r: Resource) => srv().publish(`env.${r.environmentId}`, "vm.updated", r.id, { case: undefined });
const off = (id: string) => watchers.get(id)?.forEach((f) => f());

function turnOff(r: Resource, message: string) {
  const s = srv();
  const d = s.state.deployments.find((x) => x.resourceId === r.id && x.state === "active");
  boxOf(r).startedAt = undefined;
  off(r.id);
  if (d) s.setDeployment(d, "paused", message);
  say(r);
}

const scene = async () => {
  const s = vmScene();
  if (s === "loading") await new Promise(() => {});
  if (s === "error") throw new ApiError(502, "What runs the machines does not answer", "Incus did not answer on /var/lib/incus/unix.socket: connection refused. Start it with sudo systemctl start incus, then press Test connection in Settings › Components › Virtual machines.", "vm_failed");
  return s;
};

const api: VMApi = {
  images: async () => {
    await sleep(320);
    const s = await scene();
    if (s === "off")
      throw new ApiError(
        409,
        "This server cannot run virtual machines now",
        "Nothing on this server runs virtual machines yet. Kild uses Incus for them, which an admin installs. Add it in Settings → Components → Add → Virtual machines, which lists what this server needs with the exact commands, then deploy again.",
        "vm_unavailable",
      );
    return s === "empty" ? [] : (s === "many" ? manyImages() : vmImages).map((i): VmImageView => ({ ...i }));
  },
  list: async (envId) => {
    await sleep(120);
    await scene();
    return srv()
      .draftResources(envId)
      .filter((r) => r.kind === "vm" && srv().headResource(r.id))
      .map((r) => viewOf(resourceOf(r.id)));
  },
  start: async (id) => {
    const r = resourceOf(id);
    const d = srv().state.deployments.find((x) => x.resourceId === id && x.state === "paused");
    if (!d) throw new ApiError(409, "There is nothing to start", "Its last deployment did not come up: deploy it again, which starts it with its disk as it is.", "vm_failed");
    await sleep(2_400);
    boxOf(r).startedAt = Date.now();
    srv().setDeployment(d, "active");
    say(r);
    return viewOf(resourceOf(id));
  },
  stop: async (id, force) => {
    const r = resourceOf(id);
    await sleep(force ? 700 : 2_600);
    if (boxOf(r).ignoresStop && !force) throw ignored();
    turnOff(r, "Stopped by Ada Lovelace");
    return viewOf(resourceOf(id));
  },
  restart: async (id, force) => {
    const r = resourceOf(id);
    if (boxOf(r).ignoresStop && !force) {
      await sleep(2_600);
      throw ignored();
    }
    off(id);
    srv().restart(id);
    await sleep(2_600);
    boxOf(r).startedAt = Date.now();
    say(r);
    return viewOf(resourceOf(id));
  },
  snapshot: async (id, name) => {
    const r = resourceOf(id);
    await sleep(1_500);
    const v = viewOf(r);
    const at = new Date();
    const s: VmSnapshotView = { name: `${slug(name) ? `${slug(name)}-` : ""}${at.toISOString().slice(0, 19).replace(/[-:]/g, "").replace("T", "-")}`, createdAt: at.toISOString(), clean: v.state === "stopped" || v.agent, sizeBytes: 0 };
    boxOf(r).snapshots.unshift(s);
    say(r);
    return { ...s };
  },
  restore: async (id, snapshot, confirm) => {
    const r = resourceOf(id);
    if (confirm !== r.name) throw new ApiError(428, "Type the machine's name to go back", `Everything written to ${r.name} since the snapshot is lost. Send its name as confirm.`, "confirm_required");
    if (!boxOf(r).snapshots.some((s) => s.name === snapshot)) throw new ApiError(404, "No such snapshot", `${r.name} has no snapshot ${snapshot}: it may have been deleted since. List them with kild vm snapshots.`, "not_found");
    if (r.status?.state === "active") {
      off(id);
      srv().restart(id);
      await sleep(2_800);
      boxOf(r).startedAt = Date.now();
    } else await sleep(1_400);
    say(r);
    return viewOf(resourceOf(id));
  },
  removeSnapshot: async (id, snapshot) => {
    const r = resourceOf(id);
    await sleep(300);
    boxOf(r).snapshots = boxOf(r).snapshots.filter((s) => s.name !== snapshot);
    say(r);
  },
};

const ignored = () =>
  new ApiError(
    409,
    "The machine did not shut down",
    "The system inside was asked to shut down and did not in time, so it runs on. Shut it down from inside (sudo poweroff on its console), or force it off: that cuts its power, and what it had not written to its disk is lost.",
    "vm_ignored_stop",
  );

export const mockVM = (): VMApi => api;

// ---------------------------------------------------------------- console

/** A machine's console for the mock terminal socket (shell-tab/mock.ts). */
export interface Tty {
  greet: string;
  prompt(): string;
  /** False while a password is typed. */
  echo(): boolean;
  /** One typed line; its output. */
  enter(line: string): string;
  /** Calls back when the machine goes off; returns how to stop listening. */
  onOff(f: () => void): () => void;
}

export function vmTty(id: string): Tty | undefined {
  const r = mockServer()?.headResource(id);
  if (r?.kind !== "vm") return undefined;
  const b = boxOf(r);
  const host = b.hostname;
  const system = systemName(r.source?.image);
  let user = "";
  let asked = "";
  const mem = Number(r.config?.memoryLimit ?? 2 * GIB);
  const run = (cmd: string): string => {
    const line = cmd.trim().replace(/^sudo\s+/, "");
    const [name = ""] = line.split(/\s+/);
    if (name === "") return "";
    if (line === "ip a" || line === "ip addr") return `1: lo: <LOOPBACK,UP> mtu 65536\n    inet 127.0.0.1/8 scope host lo\n2: enp5s0: <BROADCAST,MULTICAST${b.address ? ",UP" : ""}> mtu 1500\n${b.address ? `    inet ${b.address}/24 scope global dynamic enp5s0\n` : ""}`;
    if (name === "poweroff" || line === "shutdown now") {
      setTimeout(() => turnOff(resourceOf(id), "It was shut down from inside"), 900);
      return "\n\x1b[0;32m[  OK  ]\x1b[0m Reached target \x1b[1;39mpoweroff.target\x1b[0m - System Power Off.\n";
    }
    switch (name) {
      case "whoami":
        return cmd.trim().startsWith("sudo") ? "root\n" : `${user}\n`;
      case "hostname":
        return `${host}\n`;
      case "uptime":
        return ` ${new Date().toTimeString().slice(0, 8)} up ${Math.max(1, Math.round((Date.now() - (b.startedAt ?? Date.now())) / 60_000))} min,  1 user,  load average: 0.08, 0.03, 0.01\n`;
      case "uname":
        return `Linux ${host} 6.12.57 #1 SMP PREEMPT_DYNAMIC x86_64 GNU/Linux\n`;
      case "cat":
        return /os-release/.test(line) ? `PRETTY_NAME="${system}"\n` : `cat: ${line.slice(4)}: No such file or directory\n`;
      case "free":
        return `               total        used        free\nMem:           ${Math.round(mem / MIB)}Mi       ${Math.round(mem / MIB / 5)}Mi      ${Math.round((mem / MIB) * 0.8)}Mi\n`;
      case "df":
        return `Filesystem      Size  Used Avail Use% Mounted on\n/dev/sda2       ${Math.round(Number(r.config?.sizeBytes ?? 0) / GIB)}G  ${(b.used / GIB).toFixed(1)}G   ${Math.round((Number(r.config?.sizeBytes ?? 0) - b.used) / GIB)}G  ${Math.round((b.used / Number(r.config?.sizeBytes ?? 1)) * 100)}% /\n`;
      case "clear":
        return "\x1b[2J\x1b[H";
      case "help":
        return "A pretend machine. Try: ip a, uptime, free, df, cat /etc/os-release, whoami, sudo poweroff, exit\n";
      default:
        return `-bash: ${name}: command not found\n`;
    }
  };
  return {
    greet: `\x1b[0;32m[  OK  ]\x1b[0m Started \x1b[1;39mssh.service\x1b[0m - OpenBSD Secure Shell server.\r\n\x1b[0;32m[  OK  ]\x1b[0m Reached target \x1b[1;39mmulti-user.target\x1b[0m - Multi-User System.\r\n\r\n${system} ${host} ttyS0\r\n\r\n`,
    prompt: () => (user ? `\x1b[1;32m${user}@${host}\x1b[0m:\x1b[1;34m~\x1b[0m$ ` : asked ? "Password: " : `${host} login: `),
    echo: () => !!user || !asked,
    enter: (line) => {
      if (user) {
        if (/^\s*(exit|logout)\s*$/.test(line)) {
          user = asked = "";
          return `\n${system} ${host} ttyS0\n\n`;
        }
        return run(line);
      }
      if (asked) {
        user = asked;
        return `Linux ${host} 6.12.57 x86_64\n`;
      }
      asked = line.trim() || "";
      return asked ? "" : `\n${system} ${host} ttyS0 (sign in as ${loginUser(r.source?.image) ?? "root"}, any password)\n\n`;
    },
    onOff: (f) => {
      const set = watchers.get(id) ?? new Set();
      watchers.set(id, set.add(f));
      return () => void set.delete(f);
    },
  };
}

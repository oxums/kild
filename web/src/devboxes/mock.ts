// The in-browser dev boxes backend (?mock=1), faithful to core/coding's dev
// boxes: the same states (creating → setting_up → running, stopped,
// setup_failed), setup steps and log, the idle countdown, quotas with
// what/why/fix, owner-only ports and live events on project.<id>. A
// repository named */fail fails its postCreateCommand, to try that path, and one
// named */stuck cannot be stopped or deleted (Remove anyway forgets it); one
// teammate's dev box shows what someone else's looks like. Git credentials
// (D306) live in memory: a dev box's push state follows them, and a token
// containing "revoked" is marked refused, to try that banner.
import { ApiError } from "@/api/api";
import { jsonBytes } from "@/live/frames";
import { mockServer } from "@/mock/index";
import { mockNodes } from "@/nodes/mock";
import type { Devbox, DevboxCreate, DevboxesApi, DevboxGitPush, DevboxView, GitCredential, Prebuild, PrebuildConfig, PrebuildTarget } from "./api";
import { gitHostOf } from "./gitcreds";

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;
const GiB = 1024 ** 3;
const GUIDE = "https://github.com/oxums/kild/blob/master/site/src/content/docs/guides/devboxes.mdx";
const full = (title: string, detail: string) => Object.assign(new ApiError(409, title, detail, "quota"), { problem: { docs: `${GUIDE}#creating-starting-and-stopping` } });
const LIMITS = { maxRunning: 2, maxTotal: 10, maxDiskBytes: 100 * GiB, diskDefault: 20 * GiB, diskMax: 50 * GiB, cpu: 2, memoryBytes: 4 * GiB, idleMs: 30 * 60_000 };

let instance: DevboxesApi | null = null;
export function mockDevboxes(): DevboxesApi {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  const me = () => server.state.user.id;
  type Rec = { box: Devbox; log: string[]; gen: number };
  const boxes = new Map<string, Rec>();
  const prebuilds = new Map<string, Prebuild>();
  const configs = new Map<string, PrebuildConfig>();
  const creds = new Map<string, GitCredential>();
  const pushOf = (): DevboxGitPush => {
    const host = "github.com";
    const credential = creds.get(host);
    if (!credential)
      return { state: "no_credential", host, message: `Pushing to ${host} will fail: the project's source gives dev boxes a read-only credential, and you have no git credential of your own for ${host}. Add a personal access token with write access: kild devbox git-credentials add ${host} (or Dev boxes → Git credentials).` };
    if (credential.rejectedAt) return { state: "rejected", host, credential, message: `${host} refused your token: it expired or was revoked. Create a new one there and replace it: kild devbox git-credentials add ${host}.` };
    return { state: "ready", host, credential };
  };
  const emit = (projectId: string, kind: string, id: string, body: unknown) => server.publish(`project.${projectId}`, kind, id, { case: "json", value: jsonBytes(body) }, false);
  const find = (id: string) => {
    const r = boxes.get(id);
    if (!r) throw new ApiError(404, "No such dev box", `${id} does not exist: it was deleted.`, "not_found");
    return r;
  };
  const save = (r: { box: Devbox }, p: Partial<Devbox>) => {
    Object.assign(r.box, p, { updatedAt: new Date().toISOString() });
    emit(r.box.projectId, "devbox.updated", r.box.id, r.box);
  };
  const log = (r: { log: string[] }, line: string) => void r.log.push(line);
  // Every operation bumps gen: a setup of an older one stops writing (devbox.go Gen).
  const alive = (r: Rec, gen: number) => boxes.get(r.box.id) === r && r.gen === gen;
  const owned = (b: Devbox) => {
    if (b.ownerId !== me())
      throw new ApiError(403, "Not your dev box", "Dev boxes are personal: only their owner starts, rebuilds and opens them. Create your own from the same repository.", "not_owner");
  };
  const stuck = (b: Devbox) => b.repository.endsWith("/stuck");
  const running = (projectId: string) => [...boxes.values()].filter((r) => r.box.projectId === projectId && r.box.ownerId === me() && ["creating", "setting_up", "running", "starting"].includes(r.box.state)).length;
  const ports = (b: Devbox) => [
    { port: 13337, label: "Editor", editor: true, url: `https://13337-${b.id}.mock.kild.dev`, state: "ready" as const },
    { port: 3000, label: "web", url: `https://3000-${b.id}.mock.kild.dev`, state: "not_listening" as const },
  ];

  async function setup(r: Rec) {
    const gen = ++r.gen;
    const step = async (state: Devbox["state"], s: string, msg: string, ms: number) => {
      if (!alive(r, gen)) return false;
      save(r, { state, step: s, message: msg });
      log(r, `▸ ${msg}`);
      await sleep(ms);
      return alive(r, gen);
    };
    if (!(await step("creating", "boot", "Starting its sandbox.", 1200))) return;
    if (!(await step("setting_up", "clone", `Checking out ${r.box.repository}.`, 900))) return;
    log(r, "Cloning into '/workspaces/" + r.box.repository.split("/")[1] + "'...");
    if (!(await step("setting_up", "build", "Building .devcontainer/Dockerfile.", 1600))) return;
    log(r, "#5 [2/3] RUN apt-get update && apt-get install -y ripgrep");
    if (!(await step("setting_up", "features", "Installing 1 features.", 900))) return;
    if (!(await step("setting_up", "postCreateCommand", "Running postCreateCommand.", 1100))) return;
    if (!alive(r, gen)) return;
    if (r.box.repository.endsWith("/fail")) {
      log(r, "npm ERR! code ENOENT");
      log(r, "✗ postCreateCommand (npm install) exited with 1.");
      save(r, {
        state: "setup_failed",
        message: "postCreateCommand (npm install) exited with 1: package.json is missing. Fix the command in .devcontainer/devcontainer.json, push, then Retry setup.",
      });
      return;
    }
    log(r, "✓ Ready.");
    save(r, { state: "running", step: "", message: "", ports: ports(r.box), startedAt: new Date().toISOString(), idleAt: new Date(Date.now() + LIMITS.idleMs).toISOString() });
  }

  const now = () => new Date().toISOString();
  const make = (projectId: string, envId: string, owner: string, body: DevboxCreate): Rec => {
    const id = `devbox_${Math.random().toString(36).slice(2, 12)}`;
    const base = body.repository.split("/").pop() ?? "box";
    return {
      log: [],
      gen: 0,
      box: {
        id,
        projectId,
        environmentId: envId,
        ownerId: owner,
        name: body.name || (body.branch ? `${base} ${body.branch}` : base),
        repository: body.repository,
        source: "g/github",
        branch: body.branch,
        state: "creating",
        cpu: body.cpu ?? LIMITS.cpu,
        memoryBytes: body.memoryBytes ?? LIMITS.memoryBytes,
        diskBytes: body.diskBytes ?? LIMITS.diskDefault,
        network: body.attach ? "private" : "isolated",
        service: body.service,
        volumeDriver: "v/local",
        folder: `/workspaces/${base}`,
        sandboxId: `sbx_${id.slice(-8)}`,
        config: {
          path: ".devcontainer/devcontainer.json",
          dockerfile: ".devcontainer/Dockerfile",
          features: [{ ref: "ghcr.io/devcontainers/features/node:1" }],
          forwardPorts: [3000],
          remoteUser: "vscode",
          notes: ["runArgs: Kild runs dev boxes unprivileged, so container arguments do not apply."],
        },
        createdAt: now(),
        updatedAt: now(),
      } as Devbox,
    };
  };

  // A teammate's dev box, so Everyone shows what someone else's looks like.
  const seed = (projectId: string) => {
    if ([...boxes.values()].some((r) => r.box.projectId === projectId)) return;
    const env = server.state.environments.find((e) => e.projectId === projectId);
    if (!env) return;
    const r = make(projectId, env.id, "usr_teammate", { repository: "acme/api", branch: "main" });
    Object.assign(r.box, { name: "api main", state: "running", idleReason: "terminal", gpu: projectId === "prj_sidequest", ports: ports(r.box).map(({ port, label, editor, url, state }) => ({ port, label, editor, url, state })) });
    boxes.set(r.box.id, r);
  };

  return (instance = {
    list: async (projectId, owner = "all") => {
      seed(projectId);
      const all = [...boxes.values()].filter((r) => r.box.projectId === projectId);
      const mine = all.filter((r) => r.box.ownerId === me());
      return {
        items: (owner === "me" ? mine : all).map((r) => clone({ ...r.box, ports: r.box.ports?.map((p) => ({ ...p, openUrl: undefined })) })).reverse(),
        limits: {
          enabled: true,
          running: running(projectId),
          total: mine.length,
          diskBytes: mine.reduce((n, r) => n + r.box.diskBytes, 0),
          maxRunning: LIMITS.maxRunning,
          maxTotal: LIMITS.maxTotal,
          maxDiskBytes: LIMITS.maxDiskBytes,
          projectMaxRunning: 0,
          projectMaxTotal: 0,
          diskDefault: LIMITS.diskDefault,
          diskMax: LIMITS.diskMax,
          cpu: LIMITS.cpu,
          memoryBytes: LIMITS.memoryBytes,
          idleTimeoutMs: LIMITS.idleMs,
        },
        owners: Object.fromEntries(all.map((r) => [r.box.ownerId, r.box.ownerId === me() ? "You" : "Grace Hopper"])),
        canManage: false,
      };
    },
    get: async (id) => {
      const r = find(id);
      const owner = r.box.ownerId === me();
      const box = clone(r.box);
      if (owner) box.ports = box.ports?.map((p) => ({ ...p, openUrl: p.url ? `${p.url}/?kild_token=mock` : undefined }));
      return { devbox: box, log: [...r.log], owner, git: owner ? pushOf() : undefined, docs: box.state === "setup_failed" ? `${GUIDE}#setup-failed` : undefined } satisfies DevboxView;
    },
    create: async (projectId, body) => {
      const env = server.state.environments.find((e) => e.id === body.environmentId) ?? server.state.environments.find((e) => e.projectId === projectId);
      if (!env) throw new ApiError(409, "No environment", "Dev boxes run in one of the project's environments, and it has none. Add an environment first.", "no_environment");
      if (!/^[\w.-]+\/[\w.-]+$/.test(body.repository)) throw new ApiError(422, "Which repository?", `"${body.repository}" is not owner/name, for example acme/web.`, "invalid");
      const mine = [...boxes.values()].filter((r) => r.box.projectId === projectId && r.box.ownerId === me());
      if (mine.length >= LIMITS.maxTotal) throw full("Too many dev boxes", `You have ${mine.length} of ${LIMITS.maxTotal} (devbox.user.max_total). Delete one you no longer need.`);
      if (running(projectId) >= LIMITS.maxRunning) {
        const stop = mine.find((r) => r.box.state === "running")?.box.name;
        throw full("Too many running dev boxes", `${LIMITS.maxRunning} of yours are running (devbox.user.max_running). Stop one first${stop ? `, like ${stop}` : ""}: stopped ones keep their files.`);
      }
      if ((body.diskBytes ?? 0) > LIMITS.diskMax) throw new ApiError(422, "Disk too large", `At most ${LIMITS.diskMax / GiB} GiB here (devbox.disk.max). Ask an admin to raise it, or pick less.`, "invalid");
      if (body.attach && env.protected) throw new ApiError(403, "Attaching needs deploy rights", `A dev box on ${env.name}'s network can reach its databases and read its secrets, so it needs ${env.name}'s grant. Ask a project admin, or create it without attach.`, "attach_needs_deploy");
      const r = make(projectId, env.id, me(), body);
      const node = mockNodes().options().nodes?.find((n) => n.id !== "server" && (n.id === body.node || n.name === body.node));
      if (node) Object.assign(r.box, { node: node.id, nodeName: node.name });
      boxes.set(r.box.id, r);
      emit(projectId, "devbox.updated", r.box.id, r.box);
      void setup(r);
      return clone(r.box);
    },
    remove: async (id, force) => {
      const r = find(id);
      if (!force && stuck(r.box))
        throw new ApiError(502, "Could not delete the dev box", `v/local could not delete its volume: the directory is busy. Close what uses it, then delete it again. If that cannot be fixed, remove it from Kild anyway, then on its machine run \`sudo rm -rf /var/lib/kild/volumes/${id}\`.`, "delete_failed");
      boxes.delete(id);
      emit(r.box.projectId, "devbox.deleted", id, { id });
    },
    start: async (id) => {
      const r = find(id);
      owned(r.box);
      if (r.box.state !== "stopped") throw new ApiError(409, "It is not stopped", `${r.box.name} is ${r.box.state}.`, "conflict");
      if (running(r.box.projectId) >= LIMITS.maxRunning) throw full("Too many running dev boxes", `${LIMITS.maxRunning} of yours are running (devbox.user.max_running). Stop one first.`);
      save(r, { state: "starting", step: "boot", message: "Resuming." });
      void sleep(1200).then(() => boxes.get(id) === r && r.box.state === "starting" && save(r, { state: "running", step: "", message: "", ports: ports(r.box), idleAt: new Date(Date.now() + LIMITS.idleMs).toISOString() }));
      return clone(r.box);
    },
    stop: async (id) => {
      const r = find(id);
      if (stuck(r.box)) throw new ApiError(502, "Could not stop the dev box", "c/gvisor did not answer while saving its memory, so it keeps running. Check it with kild doctor, then stop it again.", "backend_error");
      r.gen++;
      save(r, { state: "stopping", idleAt: undefined, idleReason: undefined, message: "Pausing." });
      void sleep(900).then(() => boxes.get(id) === r && r.box.state === "stopping" && save(r, { state: "stopped", message: "Stopped. Start picks up where it left off.", ports: r.box.ports?.map((p) => ({ ...p, state: "paused" as const })), stoppedAt: now() }));
      return clone(r.box);
    },
    rebuild: async (id) => {
      const r = find(id);
      owned(r.box);
      r.log = [];
      save(r, { state: "creating", step: "boot", message: "Starting a new sandbox on its volume.", ports: [], idleAt: undefined, idleReason: undefined });
      void setup(r);
      return clone(r.box);
    },
    prebuilds: async (projectId) => ({
      settings: clone(configs.get(projectId) ?? { targets: [] }),
      items: [...prebuilds.values()].filter((p) => p.projectId === projectId).map((p) => clone({ ...p, log: undefined })).reverse(),
    }),
    setPrebuilds: async (projectId, body) => {
      if (body.targets.length > 50) throw new ApiError(422, "Too many branches", "At most 50 branches are prebuilt per project. Remove some first.", "invalid");
      const c = clone({ ...body, targets: body.targets ?? [] });
      configs.set(projectId, c);
      // A branch taken off the list takes its prebuilds along (devbox_prebuild.go unprebuild).
      for (const p of [...prebuilds.values()]) {
        if (p.projectId !== projectId || c.targets.some((t) => t.repository === p.repository && t.branch === p.branch)) continue;
        prebuilds.delete(p.id);
        emit(projectId, "devbox.prebuild.deleted", p.id, { id: p.id });
      }
      emit(projectId, "devbox.prebuilds.updated", projectId, c);
      return clone(c);
    },
    runPrebuild: async (projectId, t: PrebuildTarget) => {
      const env = server.state.environments.find((e) => e.projectId === projectId);
      for (const p of prebuilds.values())
        if (p.projectId === projectId && p.repository === t.repository && p.branch === t.branch && p.state === "building") {
          Object.assign(p, { state: "failed", message: "Cancelled: a newer push of the same branch replaced it.", finishedAt: now() });
          emit(projectId, "devbox.prebuild.updated", p.id, p);
        }
      const p: Prebuild = { id: `prebuild_${Math.random().toString(36).slice(2, 12)}`, projectId, environmentId: env?.id ?? "", repository: t.repository, branch: t.branch, source: "g/github", state: "building", step: "boot", message: "Starting a sandbox.", commit: Math.random().toString(16).slice(2, 14).padEnd(40, "0"), log: ["▸ Starting a sandbox."], createdAt: now() };
      prebuilds.set(p.id, p);
      emit(projectId, "devbox.prebuild.updated", p.id, p);
      void sleep(2500).then(() => {
        if (p.state !== "building") return;
        p.log = [...(p.log ?? []), "▸ Running onCreateCommand.", "▸ Saving the prebuild.", "✓ Ready."];
        Object.assign(p, { state: "ready", step: "", message: "", snapshotId: `snap_${p.id.slice(-6)}`, finishedAt: now() });
        emit(projectId, "devbox.prebuild.updated", p.id, p);
      });
      return clone(p);
    },
    prebuild: async (id) => {
      const p = prebuilds.get(id);
      if (!p) throw new ApiError(404, "No such prebuild", `${id} does not exist: older prebuilds are removed after devbox.prebuilds.keep.`, "not_found");
      return clone(p);
    },
    gitCredentials: async () => [...creds.values()].sort((a, b) => a.host.localeCompare(b.host)).map(clone),
    setGitCredential: async (body) => {
      await sleep(400);
      const h = gitHostOf(body.host);
      if ("error" in h) throw new ApiError(422, "Not a git host", h.error, "invalid_host");
      const token = body.token.trim();
      if (!token || /[\r\n]/.test(token)) throw new ApiError(422, "No token", `Paste a personal access token from ${h.host} as one line.`, "invalid");
      const prev = creds.get(h.host);
      // core/coding tokenHint: the prefix up to the last _ or - of the first 12 characters, and the last four.
      const cut = Math.max(token.slice(0, 12).lastIndexOf("_"), token.slice(0, 12).lastIndexOf("-"));
      const hint = token.length < 12 ? "…" : `${token.length >= 24 && cut > 0 ? token.slice(0, cut + 1) : ""}…${token.slice(-4)}`;
      const c: GitCredential = { host: h.host, username: body.username || undefined, hint, createdAt: prev?.createdAt ?? now(), updatedAt: now(), rejectedAt: token.includes("revoked") ? now() : undefined };
      creds.set(h.host, c);
      return clone(c);
    },
    removeGitCredential: async (host) => {
      const h = gitHostOf(host);
      const key = "host" in h ? h.host : host;
      if (!creds.delete(key)) throw new ApiError(404, `No credential for ${key}`, `You have no git credential for ${key}. List yours: kild devbox git-credentials list.`, "not_found");
    },
  });
}

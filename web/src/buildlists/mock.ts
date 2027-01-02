// The in-browser build lists (?mock=1), faithful to core/buildnodes/lists.go and
// core/placement/buildlist.go, over the machines of nodes/mock.ts: forge only
// builds, the server and ampere-1 (ARM64) build too. Remove those two nodes and
// there is nothing to choose, as with one machine.
//
// localStorage["kild.mock.buildlists"] = "default" (only the list that is always
// there), "member" (may change none) or "error", then a reload, shows those states.
import { ApiError } from "@/api/api";
import type { Deployment } from "@/api/types";
import { jsonBytes } from "@/live/frames";
import { mockServer } from "@/mock/index";
import { SERVER, type Node } from "@/nodes/api";
import { builds, onlyBuilds } from "@/nodes/logic";
import { mockNodes } from "@/nodes/mock";
import type { Look } from "@/nodes/placement-api";
import { LIST_KEY, type At, type BuildList, type BuildListIn, type BuildListsApi, type BuildElsewhere, type BuildElsewhereMachine, type BuildListView, type BuildMachineOption, type BuildWhere } from "./api";
import { archTitle } from "./logic";

const WS = "wsp_personal";
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const mode = () => localStorage.getItem("kild.mock.buildlists") ?? "";
const list = (l: Partial<BuildList> & Pick<BuildList, "id" | "name">): BuildList => ({ scope: "instance", everyMachine: false, pool: [], strategy: "auto", fallbacks: [], cache: "share", revision: 1, ...l });
const BUILTIN = list({ id: "default", name: "Default", everyMachine: true, strategy: "spare_server", cache: "keep", revision: 0 });
const SEED = [
  list({ id: "list_fast", name: "Fast machines", pool: ["node_forge"], fallbacks: ["node_ampere", SERVER] }),
  list({ id: "list_turns", name: "Turns", scope: "workspace", scopeId: WS, pool: ["node_forge", "node_ampere"], strategy: "round_robin", fallbacks: [SERVER] }),
  list({ id: "list_old", name: "Before the move", pool: ["node_rack2"], strategy: "resources", cache: "keep" }),
];

let lists: BuildList[] | null = null;
let made = 0;
const all = () => (lists ??= mode() === "default" ? [BUILTIN] : [...SEED, BUILTIN]);

const nameOf = (n: Node) => (n.id === SERVER ? "server" : n.name);
const outOf = (n: Node) => (!builds(n) ? "It is for services only" : n.server ? "" : n.stale ? "It is not connected" : n.cordoned ? "It is closed for new work" : n.builds && !n.builds.ok ? (n.builds.detail ?? "It cannot build") : n.usable ? "" : "It waits for an update");
const machines = (): BuildMachineOption[] =>
  mockNodes()
    .machines()
    .map((n) => ({ id: n.id, name: nameOf(n), architecture: n.arch ?? "amd64", builds: builds(n), onlyBuilds: onlyBuilds(n), usable: !outOf(n), reason: outOf(n) || undefined, running: n.work.filter((w) => w.kind === "build").length, slow: n.via === "http" || undefined }));
const offered = () => machines().some((m) => m.id !== SERVER && m.builds);

const problem = (status: number, title: string, detail: string, code: string) => new ApiError(status, title, detail, code);
function check(l: BuildListIn, id?: string) {
  if (!l.name.trim()) throw problem(422, "This name does not work", "A build list needs a name of 1 to 64 characters, such as Fast machines.", "invalid");
  const same = all().find((o) => o.id !== id && o.scope === (l.scope ?? "instance") && o.name.toLowerCase() === l.name.trim().toLowerCase());
  if (same) throw problem(409, "There is a build list with this name", `${same.name} is there already. Change that one, or use another name.`, "name_taken");
  if (!l.everyMachine && !l.pool?.length) throw problem(422, "The pool is empty", "A build list needs at least one machine in its pool. Add one, or have every machine that may build share the builds.", "invalid");
}

const inPool = (l: BuildListIn, id: string) => !l.fallbacks?.includes(id) && (l.everyMachine || !!l.pool?.includes(id));

/** core/placement DecideBuild, for what the demo needs of it. */
function decide(l: BuildListIn, want: string): Pick<BuildWhere, "node" | "nodeName" | "emulated" | "reason" | "looked"> {
  const ms = machines();
  const why = (m: BuildMachineOption) => (!inPool(l, m.id) && !l.fallbacks?.includes(m.id) ? `It is not in the build list ${l.name}` : (m.reason ?? ""));
  const fits = ms.filter((m) => !why(m));
  const klass = (m: BuildMachineOption) => (m.architecture === want && m.id !== SERVER ? 1 : m.onlyBuilds ? 2 : m.architecture === want ? 3 : m.id !== SERVER ? 4 : 5);
  const pool = fits.filter((m) => inPool(l, m.id)).sort((a, b) => klass(a) - klass(b));
  const best = pool[0] ?? l.fallbacks?.map((id) => fits.find((m) => m.id === id)).find(Boolean);
  const looked = ms.map((m): Look => ({
    node: m.id,
    name: m.name,
    ok: !why(m),
    reason:
      why(m) ||
      (m === best
        ? "Picked"
        : l.fallbacks?.includes(m.id)
          ? `It is the ${["1st", "2nd", "3rd"][l.fallbacks.indexOf(m.id)] ?? `${l.fallbacks.indexOf(m.id) + 1}th`} fallback, for when no machine before it can build`
          : l.strategy === "round_robin"
            ? "It is not its turn"
            : m.architecture !== want
              ? "It would build emulated, several times slower"
              : m.id === SERVER && l.strategy === "spare_server"
                ? "Another machine builds, so the server keeps its power for what it runs"
                : "Less of its memory and processor is free"),
  }));
  if (!best) return { emulated: false, looked, reason: `No machine can build it. ${looked.map((x) => `${x.name}: ${x.reason.charAt(0).toLowerCase()}${x.reason.slice(1)}`).join(". ")}.` };
  const start = best.id === SERVER ? "The server" : best.name;
  const reason = !inPool(l, best.id)
    ? `No machine ${fits.length === 1 ? "of the pool" : `before the fallback ${best.name}`} can build it${fits.length === 1 ? `, so the fallback ${best.name} does` : ""}.`
    : fits.length === 1
      ? `${start} is the only machine that can build it.`
      : l.strategy === "round_robin"
        ? `It is the turn of ${best.id === SERVER ? "the server" : best.name}.`
        : l.strategy === "spare_server"
          ? `${start} has the image's processor, ${archTitle(want)}.`
          : `${start} has the most free memory and processor${l.strategy === "auto" && best.architecture === want ? ` and the build cache of this service` : ""}.`;
  return { node: best.id, nodeName: best.name, emulated: best.architecture !== want, looked, reason };
}

const setting = () => mockServer()?.state.settings[LIST_KEY] as string | undefined;
const find = (ref: string | undefined) => all().find((l) => l.id === ref || l.name.toLowerCase() === ref?.toLowerCase());

function where(l: BuildListIn & { id?: string }, serviceId?: string): BuildWhere {
  const r = serviceId ? mockServer()?.headResource(serviceId) : undefined;
  const set = r?.config?.architecture;
  const want = typeof set === "string" && set !== "default" && set ? set : "amd64";
  const base = { offered: offered(), listId: l.id ?? "", listName: l.name, inheritedId: find(setting())?.id ?? "default", setBy: "default" as const, architecture: want, waits: false };
  if (r?.source?.image && !r.source.repo) return { ...base, noBuild: "This service runs an image, so nothing is built", emulated: false, line: "", reason: "", looked: [], times: [] };
  const d = decide(l, want);
  const on = d.node === SERVER ? "the server" : d.nodeName;
  const at = new Date(Date.now() - 3_600_000).toISOString();
  return {
    ...base,
    ...d,
    line: d.node ? `The next build runs on ${on}, for ${archTitle(want)}${d.emulated ? " with emulation, which is several times slower" : ""}.` : "No machine can build it, so the next build fails.",
    times: serviceId === "res_web" ? [{ node: "node_forge", nodeName: "forge", ms: 72_000, at }, { node: SERVER, nodeName: "server", ms: 241_000, at }] : [],
  };
}

/** core/api buildElsewhere. */
function elsewhere(serviceId: string): BuildElsewhere {
  const w = where(find(mockServer()?.headResource(serviceId)?.config?.buildList as string | undefined) ?? find(setting()) ?? find("default")!, serviceId);
  const usage = new Map(mockNodes().machines().map((n) => [n.id, n.usage]));
  return {
    offered: offered(),
    noBuild: w.noBuild,
    architecture: w.architecture,
    listName: w.listName,
    node: w.node,
    machines: w.noBuild
      ? []
      : machines().map((m): BuildElsewhereMachine => {
          const u = usage.get(m.id);
          const asks = !m.builds && mode() !== "member";
          return {
            ...m,
            emulated: m.architecture !== w.architecture,
            waits: false,
            asks,
            usable: m.usable || asks,
            reason: asks ? undefined : m.builds ? m.reason : `${m.reason}. An admin can have it build this once`,
            memoryFree: u?.memoryAvailable ?? -1,
            memoryTotal: u?.memoryTotal ?? -1,
            cpuFree: u ? Math.max(0, u.cpuCores - u.load) : 0,
            cpuCores: u?.cpuCores ?? 0,
            lastMs: w.times.find((t) => t.node === m.id)?.ms,
          };
        }),
  };
}

/** A build on a machine somebody picked: refused, or asked about, as the server does. */
export function mockBuildOn(serviceId: string, id: string, confirmed: boolean): NonNullable<Deployment["builtOn"]> {
  const m = elsewhere(serviceId).machines.find((x) => x.id === id);
  if (!m) throw problem(422, "There is no such machine", "It was removed. Pick another machine.", "unknown_machine");
  if (!m.usable) throw problem(409, `${m.name} cannot build this`, `${m.reason}. Pick another machine.`, "cannot_build");
  if (m.asks && !confirmed) {
    const runs = mockNodes().machines().find((n) => n.id === id)!.work.filter((w) => w.running).map((w) => w.name);
    throw problem(428, "Confirmation required", `${m.name} is for services only. This build takes processor and memory from what runs there${runs.length ? `: ${runs.slice(0, 6).join(", ")}` : ""}. It also sees the source code and the build secrets of this service. It builds this once, and its build cache is deleted afterwards. Repeat the request with ?confirm=true.`, "confirmation_required");
  }
  return { node: m.id, name: m.name, architecture: m.architecture, ...(m.emulated && { emulated: true }) };
}

const changed = (l: BuildList) => mockServer()?.publish(["config", l.scope, l.scopeId].filter(Boolean).join("."), "build.list.updated", l.id, { case: "json", value: jsonBytes({ id: l.id }) }, false);

export function mockBuildLists(): BuildListsApi {
  const wait = async () => {
    await sleep(140);
    if (mode() === "error") throw problem(503, "The build lists could not be read", "The database does not answer. Look at it with: kild doctor", "unavailable");
  };
  const view = (l: BuildList, uses: boolean, used: string): BuildListView => {
    const ms = machines();
    return {
      ...structuredClone(l),
      place: l.scope === "workspace" ? "Personal" : "This Kild",
      default: l.id === used,
      warning: ms.some((m) => m.builds && (l.everyMachine || l.pool.includes(m.id) || l.fallbacks.includes(m.id))) ? undefined : "No machine of this list may build any more, so every build by it fails. Add one that may",
      uses: uses && l.id === "list_fast" ? [{ kind: "project", id: "prj_example", name: "Example", projectId: "prj_example", projectName: "Example" }, { kind: "service", id: "res_web", name: "Web app", projectId: "prj_example", projectName: "Example", environmentId: "env_prod", environmentName: "production" }] : [],
      hidden: 0,
    };
  };
  return {
    async list(at: At, uses) {
      await wait();
      const inWs = !!(at.workspaceId || at.projectId || at.environmentId);
      const used = find(setting())?.id ?? "default";
      const manage = mode() !== "member";
      return {
        offered: offered(),
        set: !!setting(),
        inheritedId: "default",
        items: all().filter((l) => inWs || l.scope === "instance").sort((a, b) => b.scope.localeCompare(a.scope)).map((l) => view(l, uses, used)),
        machines: machines(),
        places: [...(inWs ? [{ scope: "workspace" as const, scopeId: WS, name: "Personal", manage }] : []), { scope: "instance" as const, name: "This Kild", manage }],
      };
    },
    async create(l) {
      await wait();
      check(l);
      const out = list({ ...l, scope: l.scope ?? "instance", id: `list_new${++made}`, name: l.name.trim() } as BuildList);
      lists = [...all().slice(0, -1), out, all().at(-1)!];
      changed(out);
      return structuredClone(out);
    },
    async update(id, revision, l) {
      await wait();
      const old = find(id);
      if (!old) throw problem(404, "This build list is gone", "Somebody deleted it. Load the page again.", "not_found");
      if (old.revision !== revision) throw problem(409, "Somebody else changed this build list", "It is no longer as you read it. Load it again, and make your change once more.", "list_changed");
      check({ ...l, scope: old.scope }, id);
      const out = { ...old, ...l, id, scope: old.scope, scopeId: old.scopeId, name: l.name.trim(), revision: revision + 1 } as BuildList;
      lists = all().map((x) => (x.id === id ? out : x));
      changed(out);
      return structuredClone(out);
    },
    async remove(id) {
      await wait();
      const old = find(id);
      if (!old) throw problem(404, "This build list is gone", "Somebody deleted it. Load the page again.", "not_found");
      lists = id === "default" ? all().map((x) => (x.id === id ? BUILTIN : x)) : all().filter((x) => x.id !== id);
      const s = mockServer();
      if (s && setting() === id) delete s.state.settings[LIST_KEY];
      changed(old);
    },
    async preview(d) {
      await wait();
      check(d.list, d.id);
      return where({ ...d.list, id: d.id }, d.serviceId);
    },
    async elsewhere(id) {
      await wait();
      return elsewhere(id);
    },
    async why(id) {
      await wait();
      const s = mockServer();
      const on = s?.state.deployments.find((d) => d.id === id)?.builtOn;
      if (!on?.node) return null;
      const chosen = s!.sent.has(id);
      const looked = machines().map((m): Look => (m.id === on.node ? { node: m.id, name: m.name, ok: true, reason: "Picked" } : { node: m.id, name: m.name, ok: false, reason: chosen ? "Another machine was chosen for this build" : m.reason ?? (m.architecture === on.architecture ? "It has 1 build already" : "It would build emulated, several times slower") }));
      return { list: chosen ? undefined : "Default", reason: chosen ? `${on.name} was chosen for this build.` : `${on.node === SERVER ? "The server" : on.name} has the image's processor, ${archTitle(on.architecture ?? "amd64")}.`, looked };
    },
    async service(id) {
      await wait();
      return where(find(mockServer()?.headResource(id)?.config?.buildList as string | undefined) ?? find(setting()) ?? find("default")!, id);
    },
  };
}

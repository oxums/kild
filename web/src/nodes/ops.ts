// What an admin does to a node, shared by the context menu, the detail sheet
// and the page: each confirms what is dangerous by naming what stops, puts the
// answer into the cache, and explains failures with the server's what/why/fix.
import { Cpu } from "lucide-react";
import { createElement } from "react";
import { ApiError } from "@/api/api";
import { projectsQuery } from "@/api/queries";
import { getAppContext } from "@/app/context";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { copy, errorText } from "@/panel/ops";
import { getSetting } from "@/settings/store";
import { confirm } from "@/ui/confirm";
import type { MenuEntry } from "@/ui/menu-types";
import { toast, type ToastOptions } from "@/ui/toast";
import { nodesApi, SERVER, type Emulator, type JoinToken, type MachineEmulation, type MeshOverview, type MeshPath, type Node, type NodeList, type Via, type WayTo, type Work } from "./api";
import { archTitle, cannotRemove, dataStays, drainPlan, NOT_OURS, removePlan, WAYS } from "./logic";
import { envCount, latencyText, movesText, pairStart, pairText, pathTitle } from "./mesh-logic";
import { PlanBody } from "./PlanBody";
import { readPlacement } from "./placement-queries";
import { dropNode, nk, putNode, putPath, readMesh } from "./queries";

export { copy };

const swallow = () => {};
/** Runs an action whose answer is the node: a toast for how it went, the answer into the cache. */
const act = (p: Promise<Node>, loading: string, success: string, error: string | (() => ToastOptions), description?: string) =>
  toast.promise(p, { loading, success: (n) => (putNode(n), { title: success, description }), error });

export const setCordon = (n: Node, on: boolean) =>
  act(
    nodesApi.cordon(n.id, on),
    on ? `Closing ${n.name} for new work…` : `Opening ${n.name} for new work…`,
    on ? `${n.name} gets no new work` : `${n.name} takes new work again`,
    on ? `Couldn't close ${n.name} for new work` : `Couldn't open ${n.name} for new work`,
    on ? "What runs there stays. Allow new work again from the same menu." : undefined,
  ).catch(swallow);

const called = (n: Node) => (n.server ? "The server" : n.name);

/** Services ask for replicas per region. What runs already moves with the next deployment. Fails when the server refuses the name. */
export const setRegion = (n: Node, region: string) =>
  act(nodesApi.configure(n.id, { region }), "Changing its region…", region ? `${called(n)} is in ${region}` : `${called(n)} is in no region`, "Couldn't change its region", "Services that ask for regions use it from their next deployment on.").then(readPlacement);

/** Where visitors reach it, when that is not where its connection comes from. */
export const setAddresses = (n: Node, publicAddresses: string[]) =>
  act(nodesApi.configure(n.id, { publicAddresses }), "Saving its public addresses…", `The public addresses of ${n.name} are saved`, "Couldn't save its public addresses");

/**
 * How it connects from now on (D426). The machine tries that first, so one that does
 * not work changes nothing, and nothing asks beforehand. One whose TCP is blocked
 * takes it the next time it asks. shown: its page is open, which says why it failed.
 */
export const setVia = (n: Node, via: Via, at: Partial<Omit<WayTo, "via">> = {}, shown = () => false) => {
  const way = at.server ?? WAYS[via].title;
  return act(
    nodesApi.configure(n.id, { via, ...at }),
    `Trying ${way} with ${n.name}…`,
    n.blocked ? `${n.name} goes over to ${way}` : at.server ? `${n.name} connects to ${way}` : `${n.name} connects over ${way}`,
    () => ({ title: `Couldn't change how ${n.name} connects`, ...(shown() && { description: "" }) }),
    n.blocked ? "It takes that the next time it asks, within half a minute." : undefined,
  );
};
export const overHttp = (n: Node) => setVia(n, "http").catch(swallow);

/** The same for a machine with a join command. The checklist and the list of commands show how it goes. False: it did not work, and all is as before. */
export async function commandVia(id: string, via: Via) {
  const before = queryClient.getQueryData<JoinToken>(nk.token(id));
  if (before?.blocked) queryClient.setQueryData<JoinToken>(nk.token(id), { ...before, blocked: { ...before.blocked, switches: via === "http" } }); // the click shows at once
  let worked = true;
  try {
    const t = await nodesApi.commandVia(id, via);
    queryClient.setQueryData(nk.token(id), t);
  } catch (e) {
    worked = false;
    queryClient.setQueryData(nk.token(id), before);
    toast({ title: "Couldn't change how that machine connects", description: errorText(e), tone: "danger" });
  }
  void queryClient.invalidateQueries({ queryKey: nk.all });
  return worked;
}

/** A router with the keys of what it serves is a matter of trust, so both ways ask. */
export async function setPublic(n: Node, on: boolean) {
  const ok = await confirm(
    on
      ? {
          title: `Let ${n.name} serve public traffic?`,
          body: `A router starts there and gets the certificates and private keys of the names it serves. Do this only with a machine you trust with them. The DNS records Kild keeps get its address too, so ports 80 and 443 have to be open on it.`,
          confirmLabel: "Serve public traffic",
        }
      : {
          title: `Stop serving public traffic from ${n.name}?`,
          body: `Its address leaves the DNS records Kild keeps, and its router stops. Visitors whose DNS still has the old answer try the next address. What runs there keeps running.`,
          confirmLabel: "Stop serving",
          danger: true,
        },
  );
  if (!ok) return;
  await act(nodesApi.configure(n.id, { public: on }), on ? `Starting a router on ${n.name}…` : `Stopping the router on ${n.name}…`, on ? `${n.name} serves public traffic` : `${n.name} serves no public traffic any more`, `Couldn't change whether ${n.name} serves public traffic`).catch(swallow);
}

/** force: also pause what is in use. */
export async function drainNode(n: Node, force = false) {
  const plan = drainPlan(n, force);
  if (!(await confirm({ title: plan.title, body: createElement(PlanBody, { plan }), confirmLabel: plan.confirmLabel, danger: force }))) return;
  await act(nodesApi.drain(n.id, force ? "force" : "start"), force ? `Pausing the rest on ${n.name}…` : `Moving work away from ${n.name}…`, `${n.name} is draining`, `Couldn't drain ${n.name}`).catch(swallow);
}

export const cancelDrain = (n: Node) =>
  act(nodesApi.drain(n.id, "cancel"), "Cancelling the drain…", `The drain of ${n.name} is cancelled`, "Couldn't cancel the drain", "What it paused stays paused until someone uses it.").catch(swallow);

/** Runs its checks; answers whether it can take work. */
export async function checkNode(n: Pick<Node, "id" | "name">): Promise<boolean> {
  try {
    const next = await nodesApi.check(n.id);
    putNode(next);
    return next.checks.every((c) => c.ok);
  } catch (e) {
    const p = e as { message?: string; detail?: string };
    toast({ title: `Couldn't check ${n.name}`, description: [p.message, p.detail].filter(Boolean).join(". "), tone: "danger" });
    return false;
  }
}
/** The same from a menu, where a toast says how it went. */
export const checkFromMenu = (n: Node) =>
  toast
    .promise(nodesApi.check(n.id), {
      loading: `Checking ${n.name}…`,
      success: (x) => {
        putNode(x);
        const bad = x.checks.filter((c) => !c.ok);
        return bad.length
          ? { title: `${n.name} needs ${bad.length === 1 ? "a fix" : `${bad.length} fixes`}`, description: `${bad[0]!.name}: ${bad[0]!.fix ?? bad[0]!.detail ?? ""}`, tone: "danger", action: { label: "Show", onClick: () => openNode(n.id) } }
          : { title: `${n.name} has everything it needs` };
      },
      error: `Couldn't check ${n.name}`,
    })
    .catch(swallow);

export const updateNode = (n: Node, version: string) =>
  act(nodesApi.update(n.id), `Updating ${n.name}…`, `${n.name} is updating to ${version}`, `Couldn't update ${n.name}`, "What runs there keeps running while its agent restarts.").catch(swallow);

/**
 * Asks, removes, and shows what may be left on the machine until dismissed.
 * leave: without stopping its work. Answers whether it is gone.
 */
export async function removeNode(was: Node, leave = false): Promise<boolean> {
  // The menu or toast this comes from may be older than the list. From here on the plan is fixed: what is shown is what is sent.
  const n = queryClient.getQueryData<NodeList>(nk.list)?.nodes.find((x) => x.id === was.id) ?? was;
  const blocked = cannotRemove(n) || (!leave && dataStays(n));
  if (blocked) {
    toast({ title: `${n.name} cannot be removed right now`, description: `${blocked}.`, tone: "info" });
    return false;
  }
  const plan = removePlan(n, Date.now(), leave);
  const ok = await confirm({ title: plan.title, body: createElement(PlanBody, { plan }), confirmLabel: plan.confirmLabel, danger: true, typeToConfirm: plan.typed ? n.name : undefined });
  if (!ok) return false;
  try {
    await toast.promise(nodesApi.remove(n.id, n.name, plan.work), {
      loading: `Removing ${n.name}…`,
      success: (left) => {
        dropNode(n.id);
        const cmd = /sudo kild agent leave/.exec(left)?.[0];
        return left
          ? { title: `${n.name} is removed, its machine is not cleaned up`, description: left, tone: "info", duration: Infinity, action: cmd ? { label: "Copy command", onClick: () => void copy(cmd, "the command") } : undefined }
          : { title: `${n.name} is removed` };
      },
      // An offer, not the next dialog: with ui.danger.skip_confirm on, that one would answer itself.
      error: (e) => ({
        title: `Couldn't remove ${n.name}`,
        ...(e instanceof ApiError && e.code === "node_work_stays" && { duration: Infinity, action: { label: "Remove anyway…", onClick: () => void removeNode(n, true) } }),
      }),
    });
    return true;
  } catch {
    void queryClient.invalidateQueries({ queryKey: nk.all }); // it may be closed for new work now, or not connected any more
    return false;
  }
}

export async function revokeCommand(t: JoinToken) {
  const ok = await confirm({ title: "Revoke this command?", body: "It stops working at once. A machine it is running on right now is refused.", confirmLabel: "Revoke", danger: true });
  if (!ok) return;
  await toast
    .promise(nodesApi.revoke(t.id), { loading: "Revoking the command…", success: "The command no longer works", error: "Couldn't revoke the command" })
    .catch(swallow);
  void queryClient.invalidateQueries({ queryKey: nk.all });
}

// ---------------------------------------------------------------- images of other processors

const readEmulation = () => queryClient.fetchQuery({ queryKey: nk.emulation, queryFn: () => nodesApi.emulation(), staleTime: 0 });
/** Asks one machine, and puts its answer among the others. */
async function readMachine(node: string): Promise<MachineEmulation | undefined> {
  const [m] = await nodesApi.emulation(node);
  queryClient.setQueryData<MachineEmulation[]>(nk.emulation, (all) => m && all?.map((x) => (x.node === node ? m : x)));
  return m;
}
const emulatorOf = (m: MachineEmulation | undefined, arch: string) => m?.emulators.find((x) => x.architecture === arch);
/** What the Architecture picker and the image warnings say about it. */
const readChoices = () => void queryClient.invalidateQueries({ queryKey: ["environment-images"] });
const machine = (m: MachineEmulation) => (m.node === SERVER ? "the server" : m.name);

/** Turns it on and stays until the machine is done. Fails with what is in the way. */
async function emulated(m: MachineEmulation, arch: string) {
  await nodesApi.emulate(m.node, arch);
  const read = async () => emulatorOf(await readMachine(m.node), arch);
  let x = await read();
  while (x?.state === "installing") {
    await new Promise((r) => setTimeout(r, getSetting("ui.nodes.emulation_poll")));
    x = await read();
  }
  if (x?.state !== "on") throw new ApiError(502, x?.detail || `See that ${machine(m)} is connected, then try again.`); // its page has the fix
}

const turning = new Map<string, Promise<boolean>>();
/** Answers whether it is on. A second click waits for the first. */
export function emulationOn(m: MachineEmulation, arch: string): Promise<boolean> {
  const key = `${m.node} ${arch}`;
  const p = turning.get(key) ?? turnOn(m, arch).finally(() => turning.delete(key));
  turning.set(key, p);
  return p;
}

async function turnOn(m: MachineEmulation, arch: string): Promise<boolean> {
  try {
    await toast.promise(emulated(m, arch), {
      loading: `Turning on ${archTitle(arch)} emulation on ${machine(m)}…`,
      success: { title: `${archTitle(arch)} images run on ${machine(m)} now`, description: "They are several times slower than its own." },
      error: { title: `Couldn't turn on ${archTitle(arch)} emulation on ${machine(m)}`, action: { label: "Show", onClick: () => openNode(m.node) } },
    });
    readChoices();
    return true;
  } catch {
    void queryClient.invalidateQueries({ queryKey: nk.emulation });
    return false;
  }
}

/** Asks while services need it, and again when more came to need it meanwhile. */
export async function emulationOff(m: MachineEmulation, x: Emulator) {
  const names = [...new Set(x.services.map((s) => s.name))].join(", ");
  const title = archTitle(x.architecture);
  if (names && !(await confirm({ title: `Turn off ${title} emulation on ${machine(m)}?`, body: `These run emulated there and stop working without it: ${names}.`, confirmLabel: "Turn off", danger: true }))) return;
  try {
    const still = emulatorOf(await nodesApi.stopEmulating(m.node, x.architecture, !!names), x.architecture)?.state === "on";
    toast(still ? { title: `Kild's ${title} emulator is off on ${machine(m)}`, description: "Another one that is installed there runs these images now.", tone: "info" } : { title: `${title} emulation is off on ${machine(m)}`, tone: "success" });
  } catch (e) {
    const now = e instanceof ApiError && e.code === "confirmation_required" ? emulatorOf(await readMachine(m.node), x.architecture) : undefined;
    if (now?.services.length) return emulationOff(m, now);
    toast({ title: `Couldn't turn off ${title} emulation on ${machine(m)}`, description: errorText(e), tone: "danger" });
  } finally {
    void queryClient.invalidateQueries({ queryKey: nk.emulation });
    readChoices();
  }
}

/** Looks again after somebody ran the command there; answers whether nothing is in the way any more. */
export async function checkEmulation(m: MachineEmulation, arch: string): Promise<boolean> {
  const row = document.activeElement?.closest("[data-arch]");
  try {
    const ok = !["blocked", undefined].includes(emulatorOf(await readMachine(m.node), arch)?.state);
    if (ok) requestAnimationFrame(() => row?.querySelector("button")?.focus()); // Turn on is where Check again was
    return ok;
  } catch (e) {
    toast({ title: `Couldn't check ${machine(m)}`, description: errorText(e), tone: "danger" });
    return false;
  }
}

/** Turns it on where that works: the server first, else another machine; only: the ones a service is limited to, by id or name. Where nothing does, it opens the server's page, which says why. */
export async function emulateSomewhere(arch: string, only: readonly string[] = []): Promise<boolean> {
  let all: MachineEmulation[];
  try {
    all = (await readEmulation()).filter((x) => !only.length || only.includes(x.node) || only.includes(x.name));
  } catch (e) {
    toast({ title: `Couldn't turn on ${archTitle(arch)} emulation`, description: errorText(e), tone: "danger" });
    return false;
  }
  const m = all.find((x) => !x.stale && !["blocked", undefined].includes(emulatorOf(x, arch)?.state));
  if (m) return emulationOn(m, arch);
  toast({ title: `No machine can turn on ${archTitle(arch)} emulation by itself`, description: "Its page has the command to run there.", tone: "info" });
  openNode(all[0]?.node ?? SERVER);
  return false;
}

/** One processor in a menu: a click turns it on or off. show: opens the page that says what is in the way. */
export const emulationEntry = (m: MachineEmulation, x: Emulator, show?: () => void): MenuEntry => ({
  kind: "item",
  label: `${show ? "" : "Emulate "}${archTitle(x.architecture)}${x.state === "blocked" ? "…" : ""}`,
  icon: show ? undefined : Cpu,
  checked: x.state === "on",
  disabled: x.state === "installing" ? "It is being turned on" : x.state === "on" && x.by === "system" ? NOT_OURS : m.stale ? "The machine does not answer now" : x.state === "blocked" && !show ? "Run the command first" : false,
  onSelect: () => void (x.state === "blocked" ? show?.() : x.state === "on" ? emulationOff(m, x) : emulationOn(m, x.architecture)),
});

// ---------------------------------------------------------------- the network between them

export const openPath = (id: string) => void router.navigate({ to: "/settings/nodes", search: { path: id } });
export const works = (p: MeshPath) => p.state === "direct" || p.state === "carried" || p.state === "relayed";

async function tested(p: MeshPath): Promise<MeshPath> {
  const now = await nodesApi.testPath(p.a, p.b);
  putPath(p.id, () => now);
  void readMesh(); // it may have changed what other paths can use
  return now;
}

/** Both machines try each other now; answers whether they can talk. */
export async function testPath(p: MeshPath): Promise<boolean> {
  try {
    return works(await tested(p));
  } catch (e) {
    toast({ title: `Couldn't test ${pairText(p)}`, description: errorText(e), tone: "danger" });
    return false;
  }
}
/** The same from a menu, where a toast says how it went. */
export const testFromMenu = (p: MeshPath) =>
  toast
    .promise(tested(p), {
      loading: `Testing ${pairText(p)}…`,
      success: (now) => {
        const ms = latencyText(now.latencyMs);
        const took = ms && `${ms} there and back.`;
        if (now.state === "direct") return { title: `${pairStart(now)} talk directly`, description: took };
        if (works(now)) return { title: `${pairStart(now)} talk ${now.state === "carried" ? pathTitle(now).replace("O", "o") : "through the server"}`, description: took, action: { label: "Show why", onClick: () => openPath(now.id) } };
        return { title: now.state === "down" ? `${pairStart(now)} cannot talk` : `No answer yet about ${pairText(now)}`, description: now.reason, tone: now.state === "down" ? "danger" : "info", action: { label: now.fix ? "Show the fix" : "Show", onClick: () => openPath(now.id) } };
      },
      error: `Couldn't test ${pairText(p)}`,
    })
    .catch(swallow);

/** Sends a path through the server, or directly again when it can. The switch turns at once, and back when the server refuses. */
export async function relayPath(p: MeshPath, relay: boolean) {
  const send = async (on: boolean) => {
    const turn = (to: boolean) => putPath(p.id, (x) => ({ ...x, preferRelay: to }));
    turn(on);
    try {
      const now = await nodesApi.relayPath(p.a, p.b, on);
      putPath(p.id, () => now);
    } catch (e) {
      turn(!on);
      throw e;
    } finally {
      void readMesh();
    }
  };
  const failed = (e: unknown) => ({ title: `Couldn't change how ${pairText(p)} talk`, description: errorText(e), tone: "danger" }) as const;
  // Undo has no toast of its own; a refusal is said, and keeps the entry.
  const again = (on: boolean) => () =>
    send(on).catch((e: unknown) => {
      toast({ id: "undo-feedback", ...failed(e) });
      throw e;
    });
  try {
    await send(relay);
    toast({
      title: relay ? `${pairStart(p)} talk through the server` : `${pairStart(p)} talk directly when they can`,
      description: relay ? "The server passes their traffic on, and could read it." : undefined,
      tone: "success",
      undo: again(!relay),
      redo: again(relay),
    });
  } catch (e) {
    toast(failed(e));
  }
}

/** Asks, then gives environments new address ranges. show: opens the list of those that move. */
export async function renumber(o: MeshOverview, show: () => void) {
  const ok = await confirm({
    title: "Renumber addresses?",
    body: `An environment gets another address range when its own is outside network.ipv4_pool, in use in a network of one of your machines, or given out twice.${o.pool.ipv6 ? " Every environment gets a new IPv6 range." : ""} No container moves now: each environment changes with its next deployment, and both ranges work until its last old container is gone. Only the machines' own addresses change at once, if one of your networks has them. Programs that remember an address instead of a name have to be changed.`,
    confirmLabel: "Renumber",
    danger: true,
  });
  if (!ok) return;
  await toast
    .promise(nodesApi.renumber(), {
      loading: "Finding new address ranges…",
      success: ({ moves }) =>
        envCount(moves)
          ? { title: movesText(moves), description: "Until then each keeps the addresses it has.", action: { label: "Show", onClick: show } }
          : { title: "No environment has to move", description: "All their address ranges are good." },
      error: "Couldn't renumber the addresses",
    })
    .catch(swallow);
  void readMesh();
}

// ---------------------------------------------------------------- ways out

export const openNode = (id: string) => void router.navigate({ to: "/settings/nodes", search: { node: id } });

const ON_CANVAS = new Set(["service", "service with a volume", "volume"]);

/** Opens a piece of work where it lives. A sandbox's environment is asked for on click: the nodes list does not carry it. */
export async function openWork(w: Work) {
  if (ON_CANVAS.has(w.kind) && w.projectId && w.environmentId) return void router.navigate({ to: "/p/$projectId/e/$envId", params: { projectId: w.projectId, envId: w.environmentId }, search: { sel: w.id } });
  if (w.kind === "dev box" && w.projectId) return void router.navigate({ to: "/p/$projectId/devboxes", params: { projectId: w.projectId }, search: { box: w.id } });
  try {
    const at = await nodesApi.sandboxHome(w.id);
    void router.navigate({ to: "/p/$projectId/e/$envId/sandboxes", params: { projectId: at.projectId, envId: at.environmentId }, search: { sb: w.id } });
  } catch (e) {
    const p = e as { message?: string; detail?: string };
    toast({ title: `Couldn't open ${w.name}`, description: [p.message, p.detail].filter(Boolean).join(". "), tone: "danger" });
  }
}
/** A snapshot has no page, and nobody can ask which environment it is in. */
export const canOpen = (w: Work) => w.kind !== "snapshot";

/** New sandbox with this machine picked, in the environment last looked at, else the first one. */
export async function newSandboxOn(id: string) {
  const envs = (await queryClient.ensureQueryData(projectsQuery)).environments;
  const env = envs.find((e) => e.id === getAppContext().envId) ?? envs[0];
  if (!env) return void toast({ title: "No environment yet", description: "Sandboxes live in a project's environment. Make a project first, then pick this node in New sandbox.", tone: "info" });
  void router.navigate({ to: "/p/$projectId/e/$envId/sandboxes", params: { projectId: env.projectId, envId: env.id }, search: { new: true, node: id } });
}

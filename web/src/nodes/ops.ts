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
import { bytes } from "@/lib/format";
import { confirm } from "@/ui/confirm";
import type { MenuEntry } from "@/ui/menu-types";
import { toast, type ToastOptions } from "@/ui/toast";
import { nodesApi, SERVER, type Emulator, type JoinToken, type MachineEmulation, type MeshOverview, type MeshPath, type CarriedPort, type Node, type NodeList, type Role, type SwapFileView, type Via, type WayTo, type Work } from "./api";
import { archTitle, builds, cannotRemove, dataStays, drainPlan, failedChecks, isBuild, NOT_OURS, removePlan, rest, restarts, ROLES, runsServices, WAYS } from "./logic";
import { envCount, latencyText, movesText, pairStart, pairText, pathTitle } from "./mesh-logic";
import { PlanBody } from "./PlanBody";
import { readPlacement } from "./placement-queries";
import { dropNode, nk, putNode, putPath, readMesh } from "./queries";
import { swapFileBusy } from "./swap-logic";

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

/**
 * Its labels, which services, steps and crons can ask for (D514). Only the difference
 * is sent, so two people who change them at once both get theirs. Fails when the
 * server refuses one.
 */
const label = (n: Node, to: { addLabels?: string[]; removeLabels?: string[] }, said: string) =>
  act(nodesApi.configure(n.id, to), "Changing its labels…", said, "Couldn't change its labels", "What runs there stays. It counts the next time something looks for a node.").then(readPlacement);
export const addLabel = (n: Node, l: string) => label(n, { addLabels: [l] }, `${called(n)} has the label ${l}`);
export const removeLabel = (n: Node, l: string) => label(n, { removeLabels: [l] }, `${called(n)} does not have the label ${l} any more`);

/** Who manages a machine's swap (D408). Works at once. Answers whether it does now. */
export const setSwap = (n: Node, swap: "kild" | "system" | "default"): Promise<boolean> =>
  act(
    nodesApi.configure(n.id, { swap }),
    "Changing who manages its swap…",
    { kild: `Kild manages the swap of ${n.server ? "the server" : n.name}`, system: `The system manages the swap of ${n.server ? "the server" : n.name}`, default: `${called(n)} follows the default again` }[swap],
    "Couldn't change who manages its swap",
    { kild: "What runs there goes on, each service with its share.", system: "What runs there goes on. Services may use any amount.", default: "It is what memory.swap.manage says." }[swap],
  ).then(
    () => (void queryClient.invalidateQueries({ queryKey: nk.memoryOf(n.id) }), true),
    () => false,
  );

const readMemory = (n: Node) => queryClient.fetchQuery({ queryKey: nk.memoryOf(n.id), queryFn: () => nodesApi.memory(n.id), staleTime: 0 });
const words = (f: SwapFileView) => [f.detail, f.fix, f.command].filter(Boolean).join(" ");

/** Stays until the machine is done with its swap file (D475). Fails with what was in the way. */
async function swapFileDone(n: Node, started: Promise<SwapFileView>, away?: boolean): Promise<SwapFileView> {
  await started;
  let f = (await readMemory(n)).swapFile;
  while (swapFileBusy(f)) {
    await new Promise((r) => setTimeout(r, getSetting("ui.nodes.emulation_poll")));
    f = (await readMemory(n)).swapFile;
  }
  void queryClient.invalidateQueries({ queryKey: nk.list });
  if (!f) throw new ApiError(502, `${called(n)} stopped answering. It goes on by itself. Once it is back, Manage swap shows how far it is.`);
  const gone = away && (f.state === "none" || f.state === "blocked"); // what is in the way of another one is not about this one
  if (f.detail && !gone) throw new ApiError(502, words(f));
  return f;
}

/** Without a size: turns on the one that is there. */
export const addSwapFile = (n: Node, size?: number) =>
  toast
    .promise(swapFileDone(n, nodesApi.addSwapFile(n.id, size)), {
      loading: size ? `Adding ${bytes(size)} of swap…` : "Turning the swap file on…",
      success: (f) => (f.state === "on" ? { title: `${called(n)} has a swap file of ${bytes(f.sizeBytes ?? 0)}`, description: "It is turned on again whenever the machine starts." } : { title: "The swap file was taken away again" }),
      error: "Couldn't add the swap file",
    })
    .then(swallow, swallow);

/** What services have in it goes back into memory first. other: there is more swap than this. */
export async function removeSwapFile(n: Node, f: SwapFileView, other: boolean) {
  const used = f.state === "on" ? (f.usedBytes ?? 0) : 0;
  const ok = await confirm({
    title: `Take the swap file away from ${n.server ? "the server" : n.name}?`,
    body: `${used ? `${bytes(used)} in it go back into memory first, which can take minutes. Then the` : "The"} file is deleted. Nothing restarts.${other ? "" : " Without swap, Kild puts services to sleep sooner when memory runs out."}`,
    confirmLabel: "Take away",
    danger: true,
  });
  if (!ok) return;
  await toast
    .promise(swapFileDone(n, nodesApi.removeSwapFile(n.id), true), {
      loading: "Taking the swap file away…",
      success: (f) => (f.state === "on" ? "The swap file stays" : "The swap file is gone"),
      error: "Couldn't take the swap file away",
    })
    .catch(swallow);
}

/** Changes their mind while it is being taken away. That it stays is said where it was being taken away. */
export const keepSwapFile = (n: Node) =>
  nodesApi.addSwapFile(n.id).then(
    () => readMemory(n).then(swallow, swallow),
    (e) => void toast({ title: "Couldn't keep the swap file", description: errorText(e), tone: "danger" }),
  );

/**
 * What a machine is for (D413). The server knows what somebody has to be told
 * first, such as what a machine that builds gets to see, and is asked for that
 * before anything changes. Answers whether it is for that now.
 */
export async function setRole(was: Node, role: Role): Promise<boolean> {
  const who = was.server ? "the server" : was.name;
  const { title } = ROLES.find((r) => r.role === role)!;
  const begins = !builds(was) && role !== "services";
  const failed = `Couldn't change what ${who} is for`;
  const done = `${called(was)} is for ${title.toLowerCase()} now`;
  const then = [begins && "The next build can run there.", role === "builds" && was.work.some((w) => !isBuild(w)) && "What runs there stays until you move it away."].filter(Boolean).join(" ") || undefined;
  try {
    putNode(await nodesApi.setRole(was.id, role, false));
    toast({ title: done, description: then, tone: "success" });
  } catch (e) {
    if (!(e instanceof ApiError) || e.code !== "confirmation_required") {
      toast({ title: failed, description: errorText(e), tone: "danger" });
      return false;
    }
    const ok = await confirm({
      title: begins ? `Let ${who} build images?` : `${title} on ${who}?`,
      body: e.detail?.replace(/\s*Repeat the request with \S+$/, ""),
      confirmLabel: begins ? "Let it build" : title,
      approve: begins, // it is about trust, so it asks also where what is dangerous does not
    });
    if (!ok || !(await act(nodesApi.setRole(was.id, role, true), `Changing what ${who} is for…`, done, failed, then).then(() => true, () => false))) return false;
  }
  void readPlacement(); // where services can go,
  readChoices(); // and which processors there are for them
  return true;
}

/** Changes which ports open on a node or by which name. The server knows whom that cuts off, says it (428), and only then somebody is asked. */
async function configurePorts(n: Node, to: { carriesPorts?: boolean; portName?: string }, ask: { title: string; confirmLabel: string }, said: [loading: string, done: string, failed: string]) {
  try {
    await nodesApi.configure(n.id, to).then(putNode);
    toast({ title: said[1], tone: "success" });
  } catch (e) {
    if (!(e instanceof ApiError) || e.code !== "confirmation_required") throw e;
    if (!(await confirm({ ...ask, body: e.detail?.replace(/\s*Repeat the request with .*$/s, ""), danger: true }))) return;
    await act(nodesApi.configure(n.id, { ...to, confirm: true }), ...said);
  }
  void queryClient.invalidateQueries({ queryKey: ["port-servers"] });
}
/** Whether ports of services that run elsewhere may open on it (D436). */
export const setCarriesPorts = (n: Node, on: boolean) => {
  const failed = `Couldn't change whether ${n.name} carries ports`;
  return configurePorts(n, { carriesPorts: on }, { title: `Close the ports on ${n.name}?`, confirmLabel: "Close them" }, [on ? `Letting ports open on ${n.name}…` : `Closing the ports on ${n.name}…`, on ? `Ports may open on ${n.name}` : `${n.name} carries no ports any more`, failed]).catch((e: unknown) =>
    toast({ title: failed, description: errorText(e), tone: "danger" }),
  );
};
/** The name people connect to those ports by; "" for its address. Fails when the server refuses the name. */
export const setPortName = (n: Node, portName: string) =>
  configurePorts(n, { portName }, { title: `Change the address of the ports on ${n.name}?`, confirmLabel: "Change it" }, ["Saving the name…", portName ? `People connect to ports on ${n.name} by ${portName}` : `People connect to ports on ${n.name} by its address`, "Couldn't save the name"]);
/** The service of a port, where its ports are. */
export const openPort = (p: CarriedPort) => router.navigate({ to: "/p/$projectId/e/$envId", params: { projectId: p.projectId, envId: p.environmentId }, search: { sel: p.resourceId, tab: "settings" } });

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
  await act(nodesApi.drain(n.id, force ? "force" : "start"), force ? `${rest(n) === "Stop" ? "Stopping" : "Pausing"} the rest on ${n.name}…` : `Moving work away from ${n.name}…`, `${n.name} is draining`, `Couldn't drain ${n.name}`).catch(swallow);
}

export const cancelDrain = (n: Node) =>
  act(nodesApi.drain(n.id, "cancel"), "Cancelling the drain…", `The drain of ${n.name} is cancelled`, "Couldn't cancel the drain", "What it paused stays paused until someone uses it.").catch(swallow);

/** Runs its checks; answers whether it can do what it is for. */
export async function checkNode(n: Pick<Node, "id" | "name">): Promise<boolean> {
  try {
    const next = await nodesApi.check(n.id);
    putNode(next);
    return !failedChecks(next).length;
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
        const bad = failedChecks(x);
        return bad.length
          ? { title: `${n.name} needs ${bad.length === 1 ? "a fix" : `${bad.length} fixes`}`, description: `${bad[0]!.name}: ${bad[0]!.fix ?? bad[0]!.detail ?? ""}`, tone: "danger", action: { label: "Show", onClick: () => openNode(n.id) } }
          : { title: `${n.name} has everything it needs` };
      },
      error: `Couldn't check ${n.name}`,
    })
    .catch(swallow);

export const updateNode = (n: Node, version: string) =>
  act(nodesApi.update(n.id), `Updating ${n.name}…`, `${n.name} is updating to ${version}`, `Couldn't update ${n.name}`, restarts(n)).catch(swallow);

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
        ...(e instanceof ApiError && (e.code === "node_work_stays" || e.code === "node_deploying") && { duration: Infinity, action: { label: "Remove anyway…", onClick: () => void removeNode(n, true) } }),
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
    const [machines, { nodes }] = await Promise.all([readEmulation(), nodesApi.list()]);
    const takes = new Set(nodes.filter(runsServices).map((n) => n.id)); // on one that only builds it would help nobody
    all = machines.filter((x) => takes.has(x.node) && (!only.length || only.includes(x.node) || only.includes(x.name)));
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

/** Work that is a card on a canvas. */
export const ON_CANVAS = new Set(["service", "service with a volume", "volume"]);

/** Opens a piece of work where it lives. A sandbox's environment is asked for on click: the nodes list does not carry it. */
export async function openWork(w: Work) {
  if (ON_CANVAS.has(w.kind) && w.projectId && w.environmentId) return void router.navigate({ to: "/p/$projectId/e/$envId", params: { projectId: w.projectId, envId: w.environmentId }, search: { sel: w.id } });
  if (isBuild(w)) return void (cannotOpen(w) || router.navigate({ to: "/p/$projectId/e/$envId", params: { projectId: w.projectId!, envId: w.environmentId! }, search: { sel: w.resourceId, dep: w.id } }));
  if (w.kind === "dev box" && w.projectId) return void router.navigate({ to: "/p/$projectId/devboxes", params: { projectId: w.projectId }, search: { box: w.id } });
  try {
    const at = await nodesApi.sandboxHome(w.id);
    void router.navigate({ to: "/p/$projectId/e/$envId/sandboxes", params: { projectId: at.projectId, envId: at.environmentId }, search: { sb: w.id } });
  } catch (e) {
    const p = e as { message?: string; detail?: string };
    toast({ title: `Couldn't open ${w.name}`, description: [p.message, p.detail].filter(Boolean).join(". "), tone: "danger" });
  }
}
export const openService = (x: { projectId: string; environmentId: string; resourceId: string }) =>
  void router.navigate({ to: "/p/$projectId/e/$envId", params: { projectId: x.projectId, envId: x.environmentId }, search: { sel: x.resourceId } });
/** Why there is nothing to open, or false. A snapshot has no page, and nobody can ask which environment it is in. */
export const cannotOpen = (w: Work): string | false =>
  w.kind === "snapshot" ? "Its environment's Sandboxes page lists it under Snapshots" : isBuild(w) && !(w.projectId && w.environmentId && w.resourceId) && "Its log is shown where it was started";

/** New sandbox with this machine picked, in the environment last looked at, else the first one. */
export async function newSandboxOn(id: string) {
  const envs = (await queryClient.ensureQueryData(projectsQuery)).environments;
  const env = envs.find((e) => e.id === getAppContext().envId) ?? envs[0];
  if (!env) return void toast({ title: "No environment yet", description: "Sandboxes live in a project's environment. Make a project first, then pick this node in New sandbox.", tone: "info" });
  void router.navigate({ to: "/p/$projectId/e/$envId/sandboxes", params: { projectId: env.projectId, envId: env.id }, search: { new: true, node: id } });
}

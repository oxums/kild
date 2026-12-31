// What the two buttons do, shared by the popup, the port's menu and "Add a
// port": open a port on another server and leave the service where it is
// (Proxy), or take the service there (Switch).
//
// Proxy changes nothing that runs and goes back in one click, so on a port that
// nobody reaches it asks nothing and offers Undo; on one that works it asks,
// because the address people have stops working. Switch starts the service
// anew: the server says what that means, and that is the question.
//
// References: Smashing Magazine "How to manage dangerous actions in user
// interfaces" and LogRocket "Reversible actions" (undo for what can be taken
// back, a question for what cannot).
import { qk } from "@/api/queries";
import { ApiError } from "@/api/api";
import type { EnvironmentView } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { openMove } from "@/nodes/move-store";
import { errorText, stage } from "@/panel/ops";
import { openDeployment } from "@/panel/panel-store";
import { getSetting } from "@/settings/store";
import { typingIn } from "@/shell/hotkeys";
import { confirm, type ConfirmOptions } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { portsApi, portServersKey, portServersQuery, type PortServer, type PortServers, type PortSwitch, type Proto } from "./api";
import { openedOn, portWords, SERVER, shortEnd, viaOf, whyNot, withSwitch } from "./logic";

/** One public port of a service. */
export interface PortRef {
  envId: string;
  resourceId: string;
  kind: Proto;
  /** The public port. */
  port: number;
}
/** A server to open it on. address: where people connect then, once somebody knows. */
export type To = Pick<PortServer, "id" | "name"> & { address?: string };

const viewOf = (envId: string) => queryClient.getQueryData<EnvironmentView>(qk.env(envId));
const resourceOf = (p: PortRef) => viewOf(p.envId)?.resources.find((r) => r.id === p.resourceId);

/** now: it opens there. staged: other changes to the ports wait, and this one with them. null: refused, and said so. */
async function setVia(p: PortRef, to: string): Promise<"now" | "staged" | null> {
  const r = resourceOf(p);
  const domains = openedOn(r?.config?.domains, p.kind, p.port, to);
  if (!r || !domains) {
    toast({ title: `There is no ${portWords(p.kind, p.port)} any more`, description: "Somebody removed it meanwhile. Add it again under Networking.", tone: "danger" });
    return null;
  }
  const cs = await stage(p.envId, p.resourceId, { config: { ...r.config, domains } }, "server of the port");
  if (!cs) return null;
  void queryClient.invalidateQueries({ queryKey: portServersKey(p.resourceId, p.kind, p.port) });
  return cs.changes.some((c) => c.resourceId === p.resourceId && c.path === "config.domains") ? "staged" : "now";
}

/** Opens the port on a server and leaves the service where it is. Answers whether it was taken. */
export async function proxyThrough(p: PortRef, to: To): Promise<boolean> {
  const was = viaOf(resourceOf(p)?.config?.domains, p.kind, p.port);
  const how = await setVia(p, to.id);
  if (!how) return false;
  const where = to.id === SERVER ? "here again" : `on ${to.name}`;
  toast({
    title: how === "now" ? `Port ${p.port} opens ${where}` : `Port ${p.port} opens ${where} with your next deploy`,
    description: how === "staged" ? "It waits with the other changes to this service's ports." : to.address ? `People connect to ${to.address}.` : undefined,
    tone: "success",
    undo: () => setVia(p, was),
    redo: () => setVia(p, to.id),
  });
  return true;
}

/** It failed when it was tried last, so that answer does not count: what was wrong may be fixed. */
const failed = (p: PortRef, to: To) => queryClient.getQueryData<PortServers>(portServersKey(p.resourceId, p.kind, p.port))?.items.find((s) => s.id === to.id)?.usable === false;

let questions = 0;
/** A question is up. It sits outside the popup, which must not close under it. */
export const asking = () => questions > 0;
async function ask(o: ConfirmOptions): Promise<boolean> {
  questions++;
  // It comes when a server was tried. Who types somewhere else by then must not say yes with their next Enter.
  return confirm({ ...o, approve: typingIn(document.activeElement) }).finally(() => setTimeout(() => questions--)); // after the key or click that answered it was handled everywhere
}

/** Says that a server is tried, once that takes a moment. */
async function trying<T>(p: PortRef, to: To, work: Promise<T>): Promise<T> {
  const id = `port-try:${p.resourceId}:${p.kind}:${p.port}`;
  const slow = setTimeout(() => toast({ id, title: `Trying ${to.name} from outside…`, duration: Infinity }), getSetting("ui.feedback.spinner_delay"));
  return work.finally(() => {
    clearTimeout(slow);
    toast.dismiss(id);
  });
}

/**
 * The same from the port's menu, where nobody has tried the server yet: tries it,
 * says why not, and asks when the port works where it is. old: the address that ends.
 */
export async function askProxy(p: PortRef, to: To, works: boolean, old?: string): Promise<boolean> {
  let s: PortServer | undefined;
  try {
    s = (await trying(p, to, queryClient.fetchQuery(portServersQuery(p.resourceId, p.kind, p.port, failed(p, to))))).items.find((x) => x.id === to.id);
  } catch (e) {
    toast({ title: `Couldn't try ${to.name}`, description: errorText(e), tone: "danger" });
    return false;
  }
  const lost = s?.id === SERVER && s.state === "not_reached"; // the way back is there all the same, with that said
  if (!s || (!s.usable && !lost)) {
    toast({ title: `Port ${p.port} cannot open on ${to.name}`, description: s ? `${whyNot(s)}.` : "It is not part of this Kild any more.", tone: "danger" });
    return false;
  }
  if (works || lost) {
    const ok = await ask({
      title: s.id === SERVER ? `Open port ${p.port} here again?` : `Open port ${p.port} on ${s.name}?`,
      body: lost ? `${s.reason}. Nobody can connect from then on.` : `${s.address ? `People connect to ${s.address} from then on.` : "Its address changes."}${old ? ` ${old} stops working.` : ""}`,
      confirmLabel: s.id === SERVER ? "Open it here" : "Open it there",
    });
    if (!ok) return false;
  }
  return proxyThrough(p, s);
}

/** Runs the service on a server and opens the port there once it does. Answers whether it is on its way. */
export async function switchTo(p: PortRef, to: To, service: string): Promise<boolean> {
  const title = `Couldn't switch ${service} to ${to.name}`;
  const go = (yes: boolean) => portsApi.switchTo(p.resourceId, p.kind, p.port, to.id, yes);
  try {
    applySwitch(await trying(p, to, failed(p, to) ? queryClient.fetchQuery(portServersQuery(p.resourceId, p.kind, p.port, true)).then(() => go(false)) : go(false)));
    return true;
  } catch (e) {
    if (!(e instanceof ApiError) || e.code !== "confirmation_required") {
      toast({ title, description: errorText(e), tone: "danger" });
      return false;
    }
    const ok = await ask({ title: `Run ${service} on ${to.name}?`, body: e.detail?.replace(/\s*Repeat the request with .*$/s, ""), confirmLabel: `Switch to ${to.name}` });
    if (!ok) return false;
  }
  try {
    applySwitch(await go(true));
    return true;
  } catch (e) {
    toast({ title, description: errorText(e), tone: "danger" });
    return false;
  }
}

const ended = new Set<string>();

/** Puts what a switch says of itself where it is shown; live/sync.ts does the same with its events. */
export function applySwitch(sw: PortSwitch) {
  if (ended.has(sw.id)) return; // its end was here before the answer that it began
  queryClient.setQueryData<EnvironmentView>(qk.env(sw.environmentId), (v) => v && withSwitch(v, sw));
}
/** Its deployment, or the move of its data: that is where it is called off. */
export const showSwitch = (sw: PortSwitch) => (sw.volumeId ? openMove(sw.environmentId, sw.volumeId) : sw.deploymentId ? openDeployment(sw.resourceId, sw.deploymentId) : undefined);

/** How a switch ended, wherever people are by then. */
export function tellSwitch(sw: PortSwitch) {
  if (sw.state === "moving") return;
  ended.add(sw.id);
  const done = sw.state === "done";
  const key = { queryKey: ["port-servers", sw.resourceId] };
  // Where it runs is known at once; the rest is read again when somebody looks.
  if (done) queryClient.setQueriesData<PortServers>(key, (v) => v && { ...v, items: v.items.map((s) => ({ ...s, runsHere: s.id === sw.to })) });
  void queryClient.invalidateQueries(key);
  const why = !done && !!(sw.deploymentId || sw.volumeId); // told in full there: what an image says of itself can be long
  toast({
    title: done ? `Switched to ${sw.toName}` : `Not switched to ${sw.toName}`,
    description: why ? shortEnd(sw.message) : sw.message,
    tone: done ? "success" : "danger",
    action: why ? { label: "See why", onClick: () => showSwitch(sw) } : undefined,
  });
}

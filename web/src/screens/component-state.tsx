// Component health shared by the Components list and a component's page.
// States are core/component's (docs/04-component-system.md "Lifecycle"):
// created → starting → handshake → negotiating → configuring → healthy → serving ⇄ reconfiguring,
// serving → draining → stopped, any failure → backoff → (restart) … crash loop → degraded.
import type { QueryClient } from "@tanstack/react-query";
import { api } from "@/api/api";
import { qk } from "@/api/queries";
import type { ComponentInstance, ComponentState, ComponentTransition, Icon } from "@/api/types";
import { cn } from "@/lib/cn";
import { errorText } from "@/panel/ops";
import { confirm } from "@/ui/confirm";
import { getSetting } from "@/settings/store";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { SpinnerClassic } from "@/ui/spinners";
import { explainInUse, pickNewDefault } from "./component-disable";
import type { StateTone } from "@/ui/status";

/** Components the kild agent runs send no live events (they follow the agent's host), so their views poll while they settle. */
const SETTLING = new Set<ComponentState>(["created", "starting", "handshake", "negotiating", "configuring", "reconfiguring", "draining", "backoff"]);
export const settling = (c: ComponentInstance) => !!c.agent && c.enabled && SETTLING.has(c.state);
/** refetchInterval for a list or one instance: the poll interval while an agent component settles, else off. */
export const agentPoll = (cs: (ComponentInstance | undefined)[] | undefined): number | false => (cs?.some((c) => c && settling(c)) ? getSetting("ui.components.agent_poll") : false);

export function componentTone(s: ComponentState): StateTone {
  switch (s) {
    case "healthy":
    case "serving":
      return "live";
    case "starting":
    case "handshake":
    case "negotiating":
    case "configuring":
    case "reconfiguring":
    case "draining":
      return "building";
    case "backoff":
    case "degraded":
      return "crashed";
    default:
      return "old";
  }
}

export const componentLabel: Record<ComponentState, string> = {
  created: "Created",
  starting: "Starting",
  handshake: "Handshake",
  negotiating: "Negotiating",
  configuring: "Configuring",
  healthy: "Healthy",
  serving: "Serving",
  reconfiguring: "Reconfiguring",
  draining: "Draining",
  stopped: "Stopped",
  backoff: "Backing off",
  degraded: "Degraded",
};

/** The label, saying "Disabled" for an instance kept stopped on purpose. */
export function componentStateLabel(state: ComponentState, enabled = true): string {
  return !enabled && (state === "stopped" || state === "created") ? "Disabled" : componentLabel[state];
}

/** Component types by the name the server sends (its descriptor's kind), in the order a person meets them: what runs things first. */
const KINDS = {
  container: "Container backends",
  source: "Source providers",
  builder: "Builders",
  ai: "Model providers",
  buildcache: "Build cache",
  function: "Function runners",
  chat: "Chat",
  volume: "Volume drivers",
  network: "Networks",
  ingress: "Ingress",
  egress: "Egress",
  dns: "DNS providers",
  storage: "Storage",
  kv: "Key-value stores",
  queue: "Queues",
  telemetry: "Telemetry",
};
/** The prefixes of component ids ("c/docker", docs/04-component-system.md "Component kinds"). */
const PREFIXES: Record<string, keyof typeof KINDS> = { c: "container", net: "network", n: "ingress", e: "egress", b: "builder", bc: "buildcache", f: "function", s: "storage", v: "volume", g: "source", src: "source", o: "telemetry", q: "queue" };

/** A type's label, by its name or by its prefix. */
export const kindLabel: Record<string, string> = { ...KINDS, ...Object.fromEntries(Object.entries(PREFIXES).map(([p, k]) => [p, KINDS[k]])) };

const order = Object.keys(KINDS);
/** Sorts types in the order of KINDS; ones we don't know come last, by name. */
export const byKind = (a: string, b: string) => (order.indexOf(a) + 1 || order.length + 1) - (order.indexOf(b) + 1 || order.length + 1) || a.localeCompare(b);

/** One component per type, at most `max`: the type's default, else one that is enabled, else the first. */
export function onePerKind(list: readonly ComponentInstance[], max: number): ComponentInstance[] {
  const best = new Map<string, ComponentInstance>();
  const rank = (c: ComponentInstance) => Number(c.isDefault) * 2 + Number(c.enabled);
  for (const c of list) {
    const b = best.get(c.kind);
    if (!b || rank(c) > rank(b)) best.set(c.kind, c);
  }
  return [...best.values()].toSorted((a, b) => byKind(a.kind, b.kind)).slice(0, max);
}

const tones: Record<StateTone, string> = {
  live: "bg-live/12 text-live",
  building: "bg-building/12 text-building",
  restarting: "bg-restarting/12 text-restarting",
  paused: "bg-paused/12 text-paused",
  sleeping: "bg-sleeping/12 text-sleeping",
  waiting: "bg-waiting/12 text-waiting",
  queued: "bg-tint/[0.06] text-queued",
  crashed: "bg-crashed/12 text-crashed",
  old: "bg-tint/[0.06] text-fg-muted",
};

export function HealthBadge({ state, enabled, className }: { state: ComponentState; enabled?: boolean; className?: string }) {
  const tone = componentTone(state);
  return (
    <span className={cn("dot-line h-5 shrink-0 gap-1.5 rounded-full px-2 text-[11px] font-medium whitespace-nowrap transition-colors duration-300", tones[tone], className)}>
      <span className="on-cap flex">{tone === "building" ? <SpinnerClassic size={10} /> : <span className="size-1.5 rounded-full bg-current" />}</span>
      {componentStateLabel(state, enabled)}
    </span>
  );
}

/** Marks a component the kild agent runs as root (agent:<name>): its lifecycle follows the agent. */
export function AgentPill({ c, className }: { c?: Pick<ComponentInstance, "nodeName" | "stale">; className?: string }) {
  const on = c?.nodeName;
  return (
    <Tip
      content={
        on
          ? `Run by the kild agent (root) on node ${on}. ${c.stale ? "The node did not answer, so this is its last known state." : "It starts and stops with that agent. On that machine: sudo systemctl restart kild-agent"}`
          : "Run by the kild agent (root) on this host. It starts and stops with the agent: sudo systemctl restart kild-agent"
      }
    >
      <span className={cn("inline-flex h-5 max-w-40 shrink-0 items-center rounded-full bg-tint/[0.06] px-1.5 text-[10.5px] font-medium text-fg-muted", c?.stale && "text-warning", className)}>
        <span className="truncate">{on ? `${on}${c.stale ? ", last known" : ""}` : "agent"}</span>
      </span>
    </Tip>
  );
}

/**
 * Settings/Components › Add missing (D76): creates every component this build ships that works with its
 * defaults and doesn't exist yet. Idempotent, so it needs no confirmation; the toast says what happened.
 */
export async function addMissingComponents(qc: QueryClient): Promise<void> {
  let rs;
  try {
    rs = await api.addMissingComponents();
  } catch (e) {
    toast({ title: "Couldn't add the missing components", description: errorText(e), tone: "danger" });
    return;
  }
  void qc.invalidateQueries({ queryKey: qk.components });
  const created = rs.filter((r) => r.status === "created");
  const failed = rs.filter((r) => r.status === "failed");
  if (failed.length)
    toast({
      title: `${failed.length} of ${rs.length} component${rs.length === 1 ? "" : "s"} couldn't be added`,
      description: `${failed.map((r) => `${r.component}: ${r.error ?? "unknown error"}`).join(" · ")}${created.length ? ` Added ${created.map((r) => r.component).join(", ")}.` : ""} Fixed it? Run it again: it only adds what is still missing.`,
      tone: "danger",
    });
  else if (created.length)
    toast({ title: `Added ${created.length} component${created.length === 1 ? "" : "s"}`, description: `${created.map((r) => r.component).join(", ")}. Projects and services can pick them now.`, tone: "success" });
  else
    toast({
      title: "Nothing missing",
      description: "Every component that works with its defaults is set up. Ones that need credentials (S3, R2, Docker) are in Components › Add.",
      tone: "info",
    });
}

type Detail = { instance: ComponentInstance; transitions: ComponentTransition[] };

/** Restart, or crash on purpose to watch the supervisor recover (confirmed: its workloads lose their backend meanwhile). */
export async function controlComponent(c: ComponentInstance, action: "restart" | "crash"): Promise<void> {
  if (
    action === "crash" &&
    !(await confirm({
      title: `Crash ${c.name}?`,
      body: `Kills its process as a real crash would. The supervisor restarts it with backoff; anything that needs ${c.name} fails until it is healthy again.`,
      confirmLabel: "Crash it",
      danger: true,
    }))
  )
    return;
  try {
    await api.controlComponent(c.id, action);
    toast({ title: action === "crash" ? `${c.name} crashed` : `Restarting ${c.name}`, description: action === "crash" ? "Watch it back off and recover." : undefined, tone: "info" });
  } catch (e) {
    toast({ title: action === "crash" ? `Couldn't crash ${c.name}` : `Couldn't restart ${c.name}`, description: errorText(e), tone: "danger" });
  }
}

/**
 * What disabling needs first: nothing (enable), a plain confirmation, a new
 * default picked in the same dialog (the kind's default, with siblings), or a
 * refusal with the reason (the only instance, in use). null: cancelled or refused.
 */
async function askDisable(qc: QueryClient, c: ComponentInstance): Promise<{ newDefault?: string } | null> {
  if (c.isDefault) {
    try {
      const all = await qc.ensureQueryData({ queryKey: qk.components, queryFn: () => api.components() });
      const others = all.filter((x) => x.kind === c.kind && x.id !== c.id && !x.agent); // the agent's can't be made default here
      if (others.length) {
        const id = await pickNewDefault(c, others);
        return id ? { newDefault: id } : null;
      }
      const usage = await api.componentUsage(c.id);
      if (usage.count > 0) return explainInUse(c, usage);
    } catch (e) {
      toast({ title: `Couldn't check what uses ${c.name}`, description: errorText(e), tone: "danger" });
      return null;
    }
  }
  const ok = await confirm({
    title: `Disable ${c.name}?`,
    body: c.isDefault
      ? `${c.name} is the default for its kind and nothing uses it now. It stops and stays stopped, also after a server restart, until you enable it again.`
      : `${c.name} stops now and stays stopped, also after a server restart, until you enable it again.`,
    confirmLabel: "Disable",
    danger: true,
  });
  return ok ? {} : null;
}

/**
 * Enable or disable an instance, optimistically (the switch flips at once and
 * rolls back on error). Disabling stops it and keeps it stopped, so it asks
 * first (and, for a kind's default, which instance takes over); the toast offers Undo.
 */
export async function setComponentEnabled(qc: QueryClient, c: ComponentInstance, enabled: boolean): Promise<void> {
  const opts = enabled ? {} : await askDisable(qc, c);
  if (!opts) return;
  const heir = opts.newDefault;
  const ids = heir ? [c.id, heir] : [c.id];
  const edit = (f: (x: ComponentInstance) => ComponentInstance) => {
    qc.setQueryData<ComponentInstance[]>(qk.components, (l) => l?.map(f));
    for (const id of ids) qc.setQueryData<Detail>(qk.component(id), (v) => (v ? { ...v, instance: f(v.instance) } : v));
  };
  // A list refetch landing mid-request would undo the optimistic flip.
  await qc.cancelQueries({ queryKey: qk.components });
  const before = { list: qc.getQueryData<ComponentInstance[]>(qk.components), details: ids.map((id) => [id, qc.getQueryData<Detail>(qk.component(id))] as const) };
  // The heir becomes the default and is started by the server.
  edit((x) => (x.id === c.id ? { ...x, enabled, isDefault: heir ? false : x.isDefault } : x.id === heir ? { ...x, isDefault: true, enabled: true } : x));
  try {
    // Only `enabled` is taken from the answer: live component.state events own the state.
    const res = await api.setComponentEnabled(c.id, enabled, heir ? { newDefault: heir } : undefined);
    edit((x) => (x.id === c.id ? { ...x, enabled: res.enabled } : x));
    const heirName = heir && qc.getQueryData<ComponentInstance[]>(qk.components)?.find((x) => x.id === heir)?.name;
    toast({
      title: enabled ? `${c.name} enabled` : `${c.name} disabled`,
      description: enabled ? "Starting it now." : heirName ? `${heirName} is the default now.` : "Stopped, and it stays stopped.",
      tone: "success",
      undo: () => setComponentEnabled(qc, { ...c, enabled, isDefault: heir ? false : c.isDefault }, !enabled),
    });
    if (heir) void qc.invalidateQueries({ queryKey: qk.components });
  } catch (e) {
    qc.setQueryData(qk.components, before.list);
    for (const [id, d] of before.details) qc.setQueryData(qk.component(id), d);
    toast({ title: enabled ? `Couldn't enable ${c.name}` : `Couldn't disable ${c.name}`, description: errorText(e), tone: "danger" });
  }
}

/** The agent's default instances (core/deploy agentInstances): deployments run on them, so the server refuses to delete them. */
const AGENT_DEFAULTS = new Set(["agent:container", "agent:dir", "agent:bridge"]);

/** Sets an instance's own icon, or (null) goes back to its component's. Shown at once; a failure puts the old one back and a toast says why. */
export async function setComponentIcon(qc: QueryClient, c: { id: string; name: string }, icon: Icon | null): Promise<boolean> {
  qc.setQueryData<Detail>(qk.component(c.id), (d) => d && { ...d, instance: { ...d.instance, icon: icon ?? undefined } });
  try {
    await api.setComponentIcon(c.id, icon);
    return true;
  } catch (e) {
    toast({ title: `Couldn't change the icon of ${c.name}`, description: errorText(e), tone: "danger" });
    return false;
  } finally {
    await Promise.all([qc.invalidateQueries({ queryKey: qk.components }), qc.invalidateQueries({ queryKey: qk.component(c.id) })]);
  }
}

export const canDeleteComponent = (c: ComponentInstance) => !AGENT_DEFAULTS.has(c.id);

/** Delete an instance after typing its name; true when it is gone. */
export async function deleteComponent(qc: QueryClient, c: ComponentInstance): Promise<boolean> {
  const ok = await confirm({
    title: `Delete ${c.name}?`,
    body: `${c.name} stops and its configuration is deleted${c.agent ? " from the kild agent" : ""}. ${
      c.kind === "container"
        ? "While a service, job or sandbox still runs on it, Kild refuses and says what to move first."
        : `Anything that runs on it fails until you pick or add another ${c.kind} component.`
    }`,
    confirmLabel: "Delete",
    danger: true,
    typeToConfirm: c.name,
  });
  if (!ok) return false;
  try {
    await api.deleteComponent(c.id, c.name);
    toast({ title: `${c.name} deleted`, tone: "success" });
    qc.removeQueries({ queryKey: qk.component(c.id) });
    void qc.invalidateQueries({ queryKey: qk.components });
    return true;
  } catch (e) {
    toast({ title: `Couldn't delete ${c.name}`, description: errorText(e), tone: "danger" });
    return false;
  }
}

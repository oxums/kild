// /p/$projectId/egress: where a project's outbound traffic goes (D89).
// - Outbound connections: open, or allow-list only (switching to allow-list
//   asks first: everything not on the list is refused at once, open connections
//   included). Nodes that don't have a change yet are named, with the reason.
// - Leaves through: straight out through this host, or an egress instance
//   (e/gateway: a VPS's fixed address over WireGuard; e/ts: a Tailscale exit
//   node). Switching asks first; admins open the gateway's setup script here.
// - Check address: asks the check URL from inside an environment's network
//   and compares the address it saw with the path's public address.
// - Usage: bytes sent and received per hour and per service.
// Rows: right-click (or ⋯) for use, copy address, set up, reset to inherited.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { ArrowUpRight, CircleCheck, Copy, Globe, MoreHorizontal, Network, RotateCcw, Server, ShieldCheck, TerminalSquare, TriangleAlert, Waypoints } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState } from "react";
import { projectsQuery, useEnvironmentView } from "@/api/queries";
import { egressRoute } from "@/app/router";
import { setAppContext, useAppContext } from "@/app/context";
import { mentionItem, resourceMention } from "@/assistant/mention-menu";
import { AutoHeight } from "@/dns/parts";
import { StringList } from "@/forms/widgets/StringList";
import { cn } from "@/lib/cn";
import { bytes } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { copy, errorText } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { openContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { Dialog } from "@/ui/dialog";
import { EmptyState } from "@/ui/empty-state";
import { inOrder } from "@/ui/in-order";
import { Textarea } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerFill } from "@/ui/spinners";
import { toast } from "@/ui/toast";
import { egressApi, type CheckResult, type EgressInstance, type EgressMode, type EgressUpdate, type EgressView, type UsageWindow } from "./api";

type Pt = { clientX: number; clientY: number; preventDefault?(): void };
const egressKey = (pid: string) => ["egress", pid] as const;
const card = "flex flex-col gap-3 rounded-[14px] bg-surface-2 p-4 shadow-[0_0_0_1px_var(--color-line)]";

export function EgressPage() {
  const { projectId } = egressRoute.useParams();
  const ctx = useAppContext();
  useEffect(() => setAppContext({ projectId, view: "settings", selection: [] }), [projectId]);
  const qc = useQueryClient();
  const q = useQuery({ queryKey: egressKey(projectId), queryFn: () => egressApi.get(projectId), refetchInterval: ({ state: { data: v } }) => (v?.applying ? 1500 : v?.pending?.length ? 10_000 : false) });
  const envs = useQuery({ ...projectsQuery, select: (d) => d.environments.filter((e) => e.projectId === projectId) }).data ?? [];
  const [pickedEnv, setEnv] = useState<string | null>(null);
  const envId = pickedEnv ?? (envs.some((e) => e.id === ctx.envId) ? ctx.envId! : (envs[0]?.id ?? ""));
  const [setupFor, setSetupFor] = useState<EgressInstance | null>(null);

  const save = (u: EgressUpdate, success: string) =>
    toast.promise(
      egressApi.update(projectId, u).then((v) => qc.setQueryData(egressKey(projectId), v)),
      { loading: "Saving…", success: { title: success, description: "Running services get it within seconds." }, error: (e) => ({ title: "Couldn't save the egress settings", description: errorText(e) }) },
    );

  return (
    <div ref={inOrder} className="mx-auto flex w-full max-w-3xl flex-col gap-6 px-2 pt-5 pb-10">
      <header>
        <h1 className="font-display text-2xl font-semibold">Egress</h1>
        <p className="text-xs text-fg-muted">What this project's services may connect to, which address they leave from, and how much they send.</p>
      </header>
      {q.isPending ? (
        [0, 1, 2].map((i) => <Skeleton key={i} className="h-[120px] rounded-[14px]" />)
      ) : q.error ? (
        <EmptyState icon={TriangleAlert} title="Couldn't load the egress settings" body={errorText(q.error)} action={<Button onClick={() => q.refetch()}>Try again</Button>} />
      ) : (
        <>
          <Reach v={q.data} />
          <Policy v={q.data} save={save} />
          <Paths v={q.data} save={save} onSetup={setSetupFor} />
          <Check projectId={projectId} v={q.data} envs={envs} envId={envId} onEnv={setEnv} />
        </>
      )}
      <UsageCard projectId={projectId} envs={envs} envId={envId} />
      <SetupDialog inst={setupFor} onClose={() => setSetupFor(null)} />
    </div>
  );
}

/** Where a change has not arrived yet: a line while it is on its way, then one per node that waits. */
function Reach({ v }: { v: EgressView }) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const rows = [...(v.applying ? [null] : []), ...(v.pending ?? [])];
  return (
    <AnimatePresence initial={false}>
      {rows.length > 0 && (
        <motion.div
          key="reach"
          // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a list, which <output> may not hold
          role="status"
          initial={reduce ? { opacity: 0 } : { opacity: 0, height: 0, marginBottom: -24 }}
          animate={{ opacity: 1, height: "auto", marginBottom: 0 }}
          exit={reduce ? { opacity: 0 } : { opacity: 0, height: 0, marginBottom: -24 }}
          transition={spring}
          className="overflow-hidden"
        >
          <div className="rounded-[14px] bg-surface-2 p-4 shadow-[inset_0_0_0_1px_var(--color-line)]">
            <AutoHeight>
              <ul className="flex flex-col gap-2">
                {rows.map((p) =>
                  p ? (
                    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu only copies the text
                    <li
                      key={p.node}
                      className="flex items-start gap-3 text-xs"
                      onContextMenu={(e) =>
                        openContextMenu(e, [
                          { kind: "item", label: "Copy the reason", icon: Copy, onSelect: () => void copy(`${p.name}: ${p.why}`, "Reason") },
                          { kind: "item", label: "Copy node id", icon: Copy, onSelect: () => void copy(p.node, "Node id") },
                        ])
                      }
                    >
                      <TriangleAlert size={14} className="mt-0.5 shrink-0 text-warning" aria-hidden />
                      <span className="min-w-0">
                        <span className="font-medium">
                          {p.name} doesn't have this policy yet, for {p.services.length === 1 ? "one service" : `${p.services.length} services`}
                        </span>
                        <span className="block text-fg-muted">{p.why}</span>
                      </span>
                    </li>
                  ) : (
                    <li key="applying" className="flex items-center gap-3 text-xs text-fg-muted">
                      <SpinnerFill size={14} />
                      On its way to the running services…
                    </li>
                  ),
                )}
              </ul>
            </AutoHeight>
          </div>
        </motion.div>
      )}
    </AnimatePresence>
  );
}

function Source({ v, k, save }: { v: EgressView; k: "mode" | "allow" | "instance"; save(u: EgressUpdate, s: string): unknown }) {
  const from = v.sources[k] ?? "default";
  if (from !== "override") return <span className="rounded-full bg-tint/[0.07] px-1.5 text-2xs leading-4 text-fg-muted">{from === "default" ? "Default" : `From ${from}`}</span>;
  return (
    <button
      type="button"
      className="inline-flex items-center gap-1 rounded-full bg-accent/14 px-1.5 text-2xs leading-4 text-accent transition-[scale] duration-[calc(120ms*var(--k-dur,1))] active:scale-95"
      title="Set for this project. Click to inherit the server's setting again."
      onClick={() => void save({ reset: [k] }, "Back to the inherited setting")}
    >
      This project <RotateCcw size={10} aria-hidden />
    </button>
  );
}

function Policy({ v, save }: { v: EgressView; save(u: EgressUpdate, s: string): unknown }) {
  const [draft, setDraft] = useState<string[] | null>(null);
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const allow = draft ?? v.allow ?? [];
  const dirty = draft !== null && draft.join("\n") !== (v.allow ?? []).join("\n");

  const setMode = async (m: EgressMode) => {
    if (m === v.mode) return;
    if (
      m === "allowlist" &&
      !(await confirm({
        title: "Only allow listed destinations?",
        body: `Within seconds, running services can't connect to anything that is not on the list, and connections they have open to it are closed. ${allow.length ? "Connections to a listed name break once and work again as soon as the program looks the name up anew." : "The list is empty, so nothing gets out."} Sandboxes and dev boxes get it with their next start, a coding sandbox with an allowed host at once. DNS keeps working; services can still reach each other.`,
        confirmLabel: "Allow listed only",
        danger: true,
      }))
    )
      return;
    await save({ mode: m }, m === "open" ? "Outbound connections are open" : "Only listed destinations are allowed");
  };

  return (
    <section aria-label="Outbound connections" className={card}>
      <div className="flex items-center justify-between gap-3">
        <div className="min-w-0">
          <h2 className="flex items-center gap-2 text-[13px] font-semibold">
            Outbound connections <Source v={v} k="mode" save={save} />
          </h2>
          <p className="text-2xs text-fg-muted">A service can set its own and add entries (service › Settings › Egress).</p>
        </div>
        <Segmented
          size="sm"
          aria-label="Outbound connections"
          value={v.mode}
          onChange={(m) => void setMode(m)}
          items={[
            { value: "open", label: "Open", icon: Globe },
            { value: "allowlist", label: "Allow-list only", icon: ShieldCheck },
          ]}
        />
      </div>
      <AnimatePresence initial={false}>
        {v.mode === "allowlist" && (
          <motion.div
            key="allow"
            initial={reduce ? { opacity: 0 } : { opacity: 0, height: 0 }}
            animate={{ opacity: 1, height: "auto" }}
            exit={reduce ? { opacity: 0 } : { opacity: 0, height: 0 }}
            transition={spring}
            className="overflow-hidden"
          >
            <div className="flex flex-col gap-2 pt-1">
              <div className="flex items-center gap-2 text-xs font-medium text-fg-muted">
                Allowed destinations <Source v={v} k="allow" save={save} />
              </div>
              <StringList id="egress-allow" value={allow} onChange={(l) => setDraft(l ?? [])} placeholder="Add a name or range, e.g. api.stripe.com, *.github.com, 203.0.113.0/24" />
              <div className="flex min-h-7 items-center justify-end gap-2">
                <AnimatePresence initial={false}>
                  {dirty && (
                    <motion.div key="save" className="flex gap-2" initial={{ opacity: 0, scale: 0.96 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.96 }} transition={spring}>
                      <Button size="sm" variant="ghost" onClick={() => setDraft(null)}>
                        Discard
                      </Button>
                      <Button size="sm" variant="primary" onClick={() => Promise.resolve(save({ allow }, "Allow-list saved")).then(() => setDraft(null))}>
                        Save list
                      </Button>
                    </motion.div>
                  )}
                </AnimatePresence>
              </div>
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </section>
  );
}

const direct: EgressInstance = { id: "", name: "This host", component: "e/direct", enabled: true, stableIp: false, exitNode: false, privateDest: true };

function Paths({ v, save, onSetup }: { v: EgressView; save(u: EgressUpdate, s: string): unknown; onSetup(i: EgressInstance): void }) {
  const rows = [direct, ...(v.instances ?? [])];
  const pick = async (i: EgressInstance) => {
    if (i.id === v.instance) return;
    if (
      !(await confirm({
        title: `Send outbound traffic through ${i.name}?`,
        body: i.id
          ? `Every service of this project leaves through ${i.name} (${i.component}) within seconds${i.publicAddress ? `, from ${i.publicAddress}` : ""}. Connections that are open now break once. While the path is down, outbound connections fail instead of leaking out through this host.`
          : "Every service of this project leaves straight through this host's own address within seconds. Connections that are open now break once.",
        confirmLabel: "Switch path",
      }))
    )
      return;
    await save({ instance: i.id }, `Outbound traffic now leaves through ${i.name}`);
  };
  const menu = (e: Pt, i: EgressInstance) => {
    const items: MenuEntry[] = [{ kind: "item", label: "Use this path", icon: ArrowUpRight, disabled: i.id === v.instance ? "Already in use" : false, onSelect: () => void pick(i) }];
    if (i.publicAddress) items.push({ kind: "item", label: "Copy public address", icon: Copy, onSelect: () => void copy(i.publicAddress!, "Address") });
    if (i.component === "e/gateway") items.push({ kind: "item", label: "Set up the gateway…", icon: TerminalSquare, onSelect: () => onSetup(i) });
    if (i.id) items.push({ kind: "item", label: "Copy instance id", icon: Copy, onSelect: () => void copy(i.id, "Instance id") });
    if (v.sources.instance === "override")
      items.push({ kind: "separator" }, { kind: "item", label: "Inherit the server's path", icon: RotateCcw, onSelect: () => void save({ reset: ["instance"] }, "Back to the inherited path") });
    openContextMenu(e, items);
  };

  return (
    <section aria-label="Leaves through" className={card}>
      <h2 className="flex items-center gap-2 text-[13px] font-semibold">
        Leaves through <Source v={v} k="instance" save={save} />
      </h2>
      <div className="flex flex-col gap-1.5">
        {rows.map((i) => (
          <PathRow key={i.id || "direct"} i={i} active={i.id === v.instance} onUse={() => void pick(i)} onMenu={(e) => menu(e, i)} />
        ))}
      </div>
      {!v.instances?.length && (
        <p className="text-2xs text-fg-muted">For a fixed outbound address, add an e/gateway instance (a small VPS) or an e/ts instance (a Tailscale exit node) under Settings › Components.</p>
      )}
    </section>
  );
}

function PathRow({ i, active, onUse, onMenu }: { i: EgressInstance; active: boolean; onUse(): void; onMenu(e: Pt): void }) {
  const spring = useSpring("bouncy");
  const problem = i.unreachable || (active && i.ready === false ? i.message : "") || (!i.enabled ? "Switched off" : "");
  const Icon = i.component === "e/ts" ? Waypoints : i.component === "e/gateway" ? Network : Server;
  return (
    <div
      onContextMenu={onMenu}
      className={cn(
        "relative flex items-center gap-1 rounded-[11px] pr-2 transition-[background-color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out has-[button:first-child:active]:scale-[0.99]",
        active ? "bg-accent/10" : "hover:bg-tint/[0.05]",
      )}
    >
      <button type="button" aria-pressed={active} onClick={onUse} className="flex min-w-0 flex-1 cursor-default items-center gap-3 rounded-[11px] py-2 pl-3 text-left k-ring">
      <div className={cn("grid size-8 shrink-0 place-items-center rounded-md", active ? "bg-accent/15 text-accent" : "bg-surface-3 text-fg-muted")}>
        <Icon size={16} />
      </div>
      <div className="min-w-0 flex-1">
        <div className="flex items-center gap-1.5">
          <span className="truncate text-[13px] font-medium">{i.name}</span>
          <span className="shrink-0 font-mono text-2xs text-fg-subtle">{i.component}</span>
          {i.stableIp && <Tag>Fixed address</Tag>}
          {i.exitNode && <Tag>Exit node</Tag>}
        </div>
        <div className={cn("truncate text-2xs", problem ? "text-warning" : "text-fg-muted")}>
          {problem || (i.id ? (i.publicAddress ? `Leaves from ${i.publicAddress}` : "Address shows once the path is up") : "This host's own address; changes if the host does")}
        </div>
      </div>
      <AnimatePresence initial={false}>
        {active && (
          <motion.span key="on" initial={{ scale: 0.4, opacity: 0 }} animate={{ scale: 1, opacity: 1 }} exit={{ scale: 0.4, opacity: 0 }} transition={spring} className="text-accent">
            <CircleCheck size={16} aria-hidden />
          </motion.span>
        )}
      </AnimatePresence>
      </button>
      <Button size="icon-sm" variant="ghost" aria-label={`Actions for ${i.name}`} onClick={(e) => onMenu(e)}>
        <MoreHorizontal size={14} />
      </Button>
    </div>
  );
}

function Tag({ children }: { children: string }) {
  return <span className="shrink-0 rounded-full bg-tint/[0.07] px-1.5 text-2xs leading-4 text-fg-muted">{children}</span>;
}

function Check({ projectId, v, envs, envId, onEnv }: { projectId: string; v: EgressView; envs: { id: string; name: string }[]; envId: string; onEnv(id: string): void }) {
  const [res, setRes] = useState<CheckResult | { error: string } | null>(null);
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const run = () =>
    egressApi.check(projectId, envId).then(
      (r) => setRes(r),
      (e) => setRes({ error: errorText(e) }),
    );
  const ok = res && "match" in res && res.match;
  const bad = res && (("error" in res && res.error) || ("status" in res && !res.match && res.expected));
  return (
    <section aria-label="Check address" className={card}>
      <div className="flex items-center justify-between gap-3">
        <div className="min-w-0">
          <h2 className="text-[13px] font-semibold">Check the outbound address</h2>
          <p className="truncate text-2xs text-fg-muted">Asks {v.checkUrl} from inside the environment's network, the way a service would.</p>
        </div>
        <div className="flex flex-1 shrink-0 items-center justify-end gap-2">
          {envs.length > 1 && <Select aria-label="Environment" value={envId} onChange={onEnv} items={envs.map((e) => ({ value: e.id, label: e.name }))} className="w-36" />}
          <Button size="sm" variant="primary" disabled={!envId} onClick={run}>
            Check address
          </Button>
        </div>
      </div>
      <AnimatePresence initial={false} mode="popLayout">
        {res && (
          <motion.output
            key={JSON.stringify(res)}
            initial={reduce ? { opacity: 0 } : { opacity: 0, y: 6, scale: 0.98 }}
            animate={{ opacity: 1, y: 0, scale: 1 }}
            exit={{ opacity: 0 }}
            transition={spring}
            className={cn("flex items-start gap-3 rounded-[11px] px-3 py-2.5", ok ? "bg-live/12" : bad ? "bg-warning/12" : "bg-tint/[0.05]")}
          >
            <span className={cn("mt-0.5", ok ? "text-live" : bad ? "text-warning" : "text-fg-muted")}>{ok ? <CircleCheck size={16} /> : <TriangleAlert size={16} />}</span>
            <div className="min-w-0 flex-1 text-xs">
              {"match" in res ? (
                <>
                  <div className="font-medium">
                    {res.observed ? (
                      <>
                        Leaves from <span className="font-mono">{res.observed}</span>
                      </>
                    ) : (
                      "No address came back"
                    )}
                  </div>
                  <div className="text-fg-muted">
                    {res.error
                      ? res.error
                      : res.expected
                        ? res.match
                          ? `Matches the path's address. Took ${res.tookMs} ms.`
                          : `The path should leave from ${res.expected}: traffic isn't going through it. Check the path's status above.`
                        : `Straight out through this host. Took ${res.tookMs} ms.`}
                  </div>
                </>
              ) : (
                <div className="text-fg-muted">{res.error}</div>
              )}
            </div>
            {"observed" in res && res.observed && (
              <Button size="icon-sm" variant="ghost" aria-label="Copy address" onClick={() => copy(res.observed!, "Address")}>
                <Copy size={13} />
              </Button>
            )}
          </motion.output>
        )}
      </AnimatePresence>
    </section>
  );
}

function UsageCard({ projectId, envs, envId }: { projectId: string; envs: { id: string; name: string }[]; envId: string }) {
  const [w, setW] = useState<UsageWindow>(useSetting("ui.egress.usage_window") as UsageWindow);
  const refresh = useSetting("ui.egress.usage_refresh");
  const u = useQuery({ queryKey: ["egress.usage", projectId, w], queryFn: () => egressApi.usage(projectId, w), refetchInterval: refresh, placeholderData: (p) => p });
  const env = useEnvironmentView(envId).data;
  const name = (rid: string, eid: string) => env?.resources.find((r) => r.id === rid)?.name ?? (eid === envId ? rid : `${rid} (${envs.find((e) => e.id === eid)?.name ?? eid})`);
  const hours = u.data?.hours ?? [];
  const max = Math.max(1, ...hours.map((h) => h.txBytes));
  const reduce = useReduce();
  const spring = useSpring("gentle");
  return (
    <section aria-label="Usage" className={card}>
      <div className="flex items-center justify-between gap-3">
        <h2 className="text-[13px] font-semibold">Usage</h2>
        <Segmented
          size="sm"
          aria-label="Window"
          value={w}
          onChange={setW}
          items={(["1h", "24h", "7d", "30d", "90d"] as const).map((x) => ({ value: x, label: x }))}
        />
      </div>
      {u.error ? (
        <p className="text-xs text-danger">{errorText(u.error)}</p>
      ) : (
        <>
          <div className="flex gap-6 tabular-nums">
            <Stat label="Sent" value={u.data ? bytes(u.data.txBytes, 1) : null} />
            <Stat label="Received" value={u.data ? bytes(u.data.rxBytes, 1) : null} />
          </div>
          <div className="flex h-16 items-end gap-px" aria-hidden>
            {hours.map((h, i) => (
              <motion.div
                key={h.hour}
                title={`${new Date(h.hour).toLocaleString(undefined, { dateStyle: "short", timeStyle: "short" })}: ${bytes(h.txBytes, 1)} sent, ${bytes(h.rxBytes, 1)} received`}
                className="h-full min-w-px flex-1 origin-bottom rounded-t-[2px] bg-net-out/70 hover:bg-net-out"
                initial={reduce ? false : { scaleY: 0 }}
                animate={{ scaleY: Math.max(0.02, h.txBytes / max) }}
                transition={{ ...spring, delay: reduce ? 0 : Math.min(i, 48) * 0.006 }}
              />
            ))}
            {u.data && !hours.length && <p className="self-center text-xs text-fg-muted">Nothing sent in this window.</p>}
          </div>
          {!!u.data?.services?.length && (
            <table className="w-full text-xs tabular-nums">
              <thead className="text-left text-2xs text-fg-subtle">
                <tr>
                  <th className="py-1 font-medium">Service</th>
                  <th className="py-1 pr-6 text-right font-medium">Sent</th>
                  <th className="py-1 text-right font-medium">Received</th>
                </tr>
              </thead>
              <tbody>
                {u.data.services.map((s) => (
                  <tr key={s.environmentId + s.resourceId} className="border-t border-line" onContextMenu={(e) => openContextMenu(e, [mentionItem(resourceMention(s.environmentId, s.resourceId, name(s.resourceId, s.environmentId))), { kind: "item", label: "Copy service id", icon: Copy, onSelect: () => void copy(s.resourceId, "Service id") }])}>
                    <td className="w-full truncate py-1.5">{name(s.resourceId, s.environmentId)}</td>
                    <td className="py-1.5 pr-6 text-right whitespace-nowrap">{bytes(s.txBytes, 1)}</td>
                    <td className="py-1.5 text-right whitespace-nowrap text-fg-muted">{bytes(s.rxBytes, 1)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </>
      )}
    </section>
  );
}

function Stat({ label, value }: { label: string; value: string | null }) {
  return (
    <div>
      <div className="text-2xs text-fg-muted">{label}</div>
      {value === null ? <Skeleton className="mt-1 h-6 w-20" /> : <div className="text-lg leading-7 font-semibold">{value}</div>}
    </div>
  );
}

function SetupDialog({ inst, onClose }: { inst: EgressInstance | null; onClose(): void }) {
  const q = useQuery({ queryKey: ["egress.setup", inst?.id], queryFn: () => egressApi.setup(inst!.id), enabled: !!inst?.id });
  return (
    <Dialog
      open={!!inst}
      onOpenChange={(o) => !o && onClose()}
      title={`Set up ${inst?.name ?? "the gateway"}`}
      description={q.data?.help || "Run the script once, as root, on the machine whose address your traffic should leave from."}
      size="lg"
      footer={
        <Button variant="primary" onClick={onClose}>
          Done
        </Button>
      }
    >
      {q.isPending ? (
        <Skeleton className="h-48" />
      ) : q.error ? (
        <p className="text-xs text-danger">{errorText(q.error)}</p>
      ) : (
        <div className="flex flex-col gap-2">
          {q.data.script ? (
            <>
              <Textarea readOnly value={q.data.script} mono className="h-56" aria-label="Setup script" />
              <Button size="sm" icon={Copy} className="self-start" onClick={() => copy(q.data.script, "Setup script")}>
                Copy script
              </Button>
            </>
          ) : (
            <p className="text-xs text-fg-muted">Nothing to set up on the far end.</p>
          )}
          {(q.data.paths ?? []).map((p) => (
            <div key={p.pathId + p.projectId} className="flex items-center gap-2 text-2xs text-fg-muted">
              <span className={cn("size-1.5 rounded-full", p.ready ? "bg-live" : "bg-warning")} />
              <span className="font-mono">{p.pathId}</span>
              <span className="truncate">{p.ready ? `up${p.publicAddress ? `, leaves from ${p.publicAddress}` : ""}` : (p.message ?? "not up yet")}</span>
            </div>
          ))}
        </div>
      )}
    </Dialog>
  );
}

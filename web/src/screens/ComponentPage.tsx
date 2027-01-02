// One component instance: its live lifecycle (docs/04-component-system.md
// "Lifecycle") as one track Starting → Handshake → Healthy → Serving (a failure
// is a cross on the step it happened in, with the next try and Restart now
// under it), the transitions timeline, capabilities, the
// enable switch, and Configure (schema form + Test connection). A component the
// kild agent runs (agent:<name>, D76) shows its state and config; lifecycle
// actions are the agent's, and a config the agent can't report is read-only
// with its note saying how to change it.
import type { StateTone } from "@/ui/status";
import { type QueryClient, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate, useRouterState } from "@tanstack/react-router";
import { ArrowLeft, Boxes, Check, Ellipsis, Power, PowerOff, RotateCcw, Settings2, Smile, Star, Trash2, Undo2, Wrench, X, Zap } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState } from "react";
import { countdown } from "@/access/logic";
import { api, ApiError } from "@/api/api";
import { qk } from "@/api/queries";
import type { ComponentInstance, ComponentState, ComponentTransition, Icon, JsonSchema } from "@/api/types";
import { useNow } from "@/backups/parts";
import { SchemaForm } from "@/forms/SchemaForm";
import { secretIsSet, validateAll, widgetFor, formatBytes, formatDuration } from "@/forms/validate";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { useTopic } from "@/live/LiveProvider";
import { copy, errorText } from "@/panel/ops";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { confirm } from "@/ui/confirm";
import { Sheet } from "@/ui/dialog";
import { EmptyState } from "@/ui/empty-state";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerAtom } from "@/ui/spinners";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { Tip, Truncated } from "@/ui/tooltip";
import { AutoHeight } from "./authorize-parts";
import { AgentPill, componentLabel, componentTone, agentPoll, canDeleteComponent, controlComponent, deleteComponent, HealthBadge, setComponentEnabled, setComponentIcon } from "./component-state";
import { InstanceLogoPicker } from "@/components/InstanceLogo";
import { ComponentAccess } from "@/team/ComponentAccess";
import { SandboxChip } from "@/components/SandboxChip";
import { TierBadge } from "@/components/TierBadge";
import { decodeHash } from "@/settings/links";
import { SettingText } from "@/settings/SettingLink";
import { RequirementsPanel } from "@/components/RequirementsPanel";
import { FixHint } from "@/fixes/FixHint";

export function ComponentPage({ id }: { id: string }) {
  useTopic(`component.${id}`);
  const { data, isPending, error } = useQuery({ queryKey: qk.component(id), queryFn: () => api.component(id), refetchInterval: (q) => agentPoll([q.state.data?.instance]) });
  // #configure opens Configure; #<field> (a setting link, /settings#<id>:<field>) also lights that field up.
  const hash = decodeHash(useRouterState({ select: (s) => s.location.hash }));
  const field = hash && hash !== "configure" ? hash : undefined;
  const navigate = useNavigate();
  const [configuring, setConfiguring] = useState(!!hash);
  const [seenHash, setSeenHash] = useState(hash);
  if (hash !== seenHash) {
    setSeenHash(hash);
    if (hash) setConfiguring(true);
  }
  const onConfiguring = (open: boolean) => {
    setConfiguring(open);
    // Closing forgets the link, so opening Configure again doesn't light the field up again.
    if (!open && hash) void navigate({ to: "/components/$id", params: { id }, replace: true });
  };
  const missing = field && data && !data.instance.configSchema.properties?.[field] ? data.instance.name : undefined;
  useEffect(() => {
    if (missing)
      toast({
        title: `${missing} has no setting “${field}”`,
        description: "The link may be from another version of this component. Its settings are all in Configure; search for it there or in Settings.",
        tone: "danger",
      });
  }, [missing, field]);

  return (
    <div className="mx-auto flex h-full max-w-4xl flex-col gap-6 overflow-y-auto px-2 pt-6 pb-16">
      <Link to="/components" className="inline-flex items-center gap-1.5 self-start text-xs text-fg-subtle transition-colors hover:text-fg">
        <ArrowLeft size={13} /> Components
      </Link>
      {isPending ? (
        <div className="flex flex-col gap-4">
          <Skeleton className="h-8 w-64" />
          <Skeleton className="h-32 rounded-lg" />
        </div>
      ) : error ? (
        <EmptyState icon={Boxes} title="Couldn't load this component" body={errorText(error)} />
      ) : (
        <>
          <Header c={data.instance} onConfigure={() => onConfiguring(true)} />
          <Lifecycle c={data.instance} transitions={data.transitions} />
          {data.instance.fix && (
            <section className="flex gap-3 rounded-xl bg-warning/10 px-4 py-3 shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-warning)_25%,transparent)]">
              <Wrench size={15} className="mt-0.5 shrink-0 text-warning" aria-hidden />
              <div className="flex flex-col gap-1">
                <h2 className="text-xs font-medium text-fg">How to fix</h2>
                <p className="text-xs text-pretty text-fg-muted">{data.instance.fix}</p>
              </div>
            </section>
          )}
          {!data.instance.fix && BRANCH.includes(data.instance.state) && <FixHint message={data.instance.lastError || data.instance.stateMessage} at={{ node: data.instance.node ?? "server" }} name={data.instance.nodeName} />}
          {data.instance.requirements && !!data.instance.requirements.missing && BRANCH.includes(data.instance.state) && <RequirementsPanel report={data.instance.requirements} />}
          <div className="grid grid-cols-[minmax(0,1fr)_280px] gap-6">
            <Timeline transitions={data.transitions} agent={data.instance.agent} />
            <aside className="flex flex-col gap-5">
              <Capabilities caps={data.instance.capabilities} />
              <ConfigSummary c={data.instance} />
              {!data.instance.agent && <ComponentAccess id={data.instance.id} />}
            </aside>
          </div>
          <Configure c={data.instance} open={configuring} onOpenChange={onConfiguring} focus={field} />
        </>
      )}
    </div>
  );
}

/** Shared by the header's More menu and the page's context menu. */
function componentActions(c: ComponentInstance, qc: QueryClient, onConfigure: () => void, onDeleted: () => void, onPickIcon: () => void): MenuEntry[] {
  const del: MenuEntry[] = canDeleteComponent(c)
    ? [{ kind: "separator" }, { kind: "item", label: "Delete…", icon: Trash2, danger: true, onSelect: () => void deleteComponent(qc, c).then((ok) => ok && onDeleted()) }]
    : [];
  if (c.agent)
    return [
      { kind: "item", label: c.configNote ? "View configuration" : "Configure…", icon: Settings2, onSelect: onConfigure },
      { kind: "item", label: "Copy restart command", icon: RotateCcw, onSelect: () => void copy("sudo systemctl restart kild-agent", c.nodeName ? `command for ${c.nodeName}` : "command") },
      { kind: "item", label: "Copy logs command", icon: Boxes, onSelect: () => void copy("journalctl -u kild-agent -f", c.nodeName ? `command for ${c.nodeName}` : "command") },
      ...del,
    ];
  return [
    { kind: "item", label: "Configure…", icon: Settings2, onSelect: onConfigure },
    { kind: "item", label: "Change icon…", icon: Smile, onSelect: onPickIcon },
    { kind: "item", label: "Reset icon", icon: Undo2, disabled: !c.icon?.kind && "Already the component's own icon", onSelect: () => void setComponentIcon(qc, c, null) },
    { kind: "item", label: "Restart", icon: RotateCcw, disabled: !c.enabled && "Disabled: enable it first", onSelect: () => void controlComponent(c, "restart") },
    c.enabled
      ? { kind: "item", label: "Disable…", icon: PowerOff, danger: true, onSelect: () => void setComponentEnabled(qc, c, false) }
      : { kind: "item", label: "Enable", icon: Power, onSelect: () => void setComponentEnabled(qc, c, true) },
    { kind: "separator" },
    { kind: "item", label: "Crash to test recovery…", icon: Zap, danger: true, disabled: !c.enabled && "Disabled: nothing to crash", onSelect: () => void controlComponent(c, "crash") },
    ...del,
  ];
}

const BOXES: Icon = { kind: "lucide", value: "boxes" };

function Header({ c, onConfigure }: { c: ComponentInstance; onConfigure(): void }) {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const onDeleted = () => void navigate({ to: "/components" });
  const [pickingIcon, setPickingIcon] = useState(false);
  const pickIcon = () => setPickingIcon(true);
  const menu = useContextMenu(() => componentActions(c, qc, onConfigure, onDeleted, pickIcon));
  // The catalog gives the fallback logo; the Add dialogs share this cache.
  const catalog = useQuery({ queryKey: [...qk.components, "catalog"], queryFn: () => api.componentCatalog(), staleTime: 60_000 });
  const catalogIcon = catalog.data?.find((x) => x.component === c.component)?.icon;
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- every entry is also in the More menu
    <header className="flex items-start gap-4" onContextMenu={menu}>
      <InstanceLogoPicker
        icon={catalogIcon}
        custom={c.icon}
        name={c.name}
        size={52}
        fallback={BOXES}
        disabled={c.agent}
        open={pickingIcon}
        onOpenChange={setPickingIcon}
        onChange={(icon) => void setComponentIcon(qc, c, icon)}
      />
      <div className="min-w-0 flex-1">
        <div className="flex items-center gap-2.5">
          <h1 title={c.name} className="truncate font-display text-[28px] leading-9 font-semibold">{c.name}</h1>
          {c.isDefault && (
            <Tip content="Default for its kind">
              <Star size={15} className="fill-warning text-warning" aria-label="Default" />
            </Tip>
          )}
          <HealthBadge state={c.state} enabled={c.enabled} />
          {c.agent && <AgentPill c={c} />}
          <TierBadge tier={c.tier} pkg={c.package} />
          <SandboxChip sandbox={c.sandbox} />
        </div>
        <div className="mt-1 flex items-center gap-2 font-mono text-xs text-fg-subtle">
          <button type="button" onClick={() => copy(c.component, "component")} className="hover:text-fg">
            {c.component}
          </button>
          {c.version && <span>v{c.version}</span>}
          {c.agent ? (
            <>
              <span>·</span>
              <span className="font-sans">runs under the kild agent{c.nodeName && ` on ${c.nodeName}`}</span>
            </>
          ) : (
            <>
              <span>·</span>
              <span className={cn(c.restarts > 0 && "text-warning")}>
                {c.restarts} {c.restarts === 1 ? "restart" : "restarts"}
              </span>
              <span>·</span>
              <span>updated {ago(c.updatedAt)}</span>
            </>
          )}
        </div>
      </div>
      {!c.agent && (
        <div className="flex h-8 items-center gap-2 px-2 text-[13px] text-fg-muted">
          Enabled
          <Switch aria-label={`${c.name} enabled`} checked={c.enabled} onCheckedChange={(v) => void setComponentEnabled(qc, c, v)} />
        </div>
      )}
      <DropdownMenu
        align="end"
        trigger={<IconButton label="More actions" icon={Ellipsis} variant="secondary" />}
        entries={componentActions(c, qc, onConfigure, onDeleted, pickIcon)}
      />
      <Button variant="primary" icon={Settings2} onClick={onConfigure}>
        {c.configNote ? "View configuration" : "Configure"}
      </Button>
    </header>
  );
}

const MAIN: ComponentState[] = ["starting", "handshake", "healthy", "serving"];
const BRANCH: ComponentState[] = ["backoff", "degraded"];

/** The step of MAIN a state belongs to; -1: not started, or failed (see failedIn). */
function stepOf(s: ComponentState): number {
  switch (s) {
    case "starting":
      return 0;
    case "handshake":
    case "negotiating":
    case "configuring":
      return 1;
    case "healthy":
      return 2;
    case "serving":
    case "reconfiguring":
    case "draining":
      return 3;
    default:
      return -1;
  }
}

const newestFirst = (ts: ComponentTransition[]) => ts.toSorted((a, b) => Date.parse(b.at) - Date.parse(a.at));

/** The state it was in when it failed. */
const failedIn = (ts: ComponentTransition[]): ComponentState => newestFirst(ts).find((t) => BRANCH.includes(t.to) && stepOf(t.from) >= 0)?.from ?? "starting";

const toneColor: Record<StateTone, string> = {
  live: "var(--color-live)",
  building: "var(--color-building)",
  restarting: "var(--color-restarting)",
  paused: "var(--color-paused)",
  sleeping: "var(--color-sleeping)",
  waiting: "var(--color-waiting)",
  queued: "var(--color-queued)",
  crashed: "var(--color-crashed)",
  old: "var(--color-old)",
};

/** A state as a mark: a check, the reconnecting atom while it is under way, a cross, or a dot. over: it is history, so its atom stands still. */
function Mark({ tone, size, over }: { tone: StateTone; size: number; over?: boolean }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <span aria-hidden className="relative grid place-items-center" style={{ width: size, height: size, color: toneColor[tone] }}>
      <AnimatePresence initial={false} mode="popLayout">
        <motion.span
          key={tone}
          className="grid place-items-center"
          initial={{ scale: 0.4, opacity: 0, rotate: reduce ? 0 : -30 }}
          animate={{ scale: 1, opacity: 1, rotate: 0 }}
          exit={{ scale: 0.4, opacity: 0 }}
          transition={spring}
        >
          {tone === "live" ? (
            <Check size={size} strokeWidth={3} />
          ) : tone === "building" ? (
            <SpinnerAtom size={size} className={cn(over && "[&_*]:![animation-play-state:paused]")} />
          ) : tone === "crashed" ? (
            <X size={size} strokeWidth={3} />
          ) : (
            <span className="rounded-full bg-current" style={{ width: size / 2, height: size / 2 }} />
          )}
        </motion.span>
      </AnimatePresence>
    </span>
  );
}

function Lifecycle({ c, transitions }: { c: ComponentInstance; transitions: ComponentTransition[] }) {
  const { state, enabled, stateMessage: message } = c;
  const failed = BRANCH.includes(state);
  const shown = failed ? failedIn(transitions) : state;
  const at = stepOf(shown);
  const color = toneColor[componentTone(state)];
  const spring = useSpring("bouncy");
  const note = message || (at < 0 ? (enabled ? `${componentLabel[state]}: not running` : "Disabled: kept stopped until you enable it") : "");
  return (
    <section className="rounded-xl bg-surface px-8 py-6 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="relative grid grid-cols-4">
        {/* the line between two steps fills up to the current one */}
        {[0, 1, 2].map((i) => (
          <span key={i} aria-hidden className="absolute top-[17px] h-0.5 overflow-hidden rounded-full bg-surface-3" style={{ left: `${12.5 + i * 25 + 4}%`, width: "17%" }}>
            <motion.span className="block h-full origin-left rounded-full bg-live" initial={false} animate={{ scaleX: i < at ? 1 : 0 }} transition={spring} />
          </span>
        ))}
        {MAIN.map((s, i) => {
          const current = i === at;
          return (
            <div key={s} aria-current={current ? "step" : undefined} className="flex flex-col items-center gap-2">
              <div className="relative grid size-9 place-items-center">
                {current && (
                  <motion.span
                    layoutId="lc-current"
                    transition={spring}
                    className="absolute inset-0 rounded-full transition-[background-color,box-shadow] duration-[calc(300ms*var(--k-dur,1))]"
                    style={{ backgroundColor: `color-mix(in oklab, ${color} 16%, transparent)`, boxShadow: `inset 0 0 0 1.5px ${color}` }}
                  />
                )}
                <Mark tone={current ? componentTone(state) : i < at ? "live" : "old"} size={16} />
              </div>
              <span className={cn("text-xs transition-colors duration-300", current ? "font-medium text-fg" : i < at ? "text-fg-muted" : "text-fg-subtle")}>{componentLabel[current ? shown : s]}</span>
            </div>
          );
        })}
      </div>
      <AutoHeight>
        {(note || failed) && (
          <div className="flex min-h-7 flex-wrap items-center justify-center gap-x-3 gap-y-2 pt-4 text-xs text-fg-muted">
            {note && (
              <p className="min-w-0 text-center text-pretty break-words select-text first-letter:uppercase">
                <SettingText text={note} />
              </p>
            )}
            {failed && c.nextRetryAt && <NextTry at={c.nextRetryAt} />}
            {failed && !c.agent && enabled && (
              <Button size="xs" icon={RotateCcw} onClick={() => controlComponent(c, "restart")}>
                Restart now
              </Button>
            )}
          </div>
        )}
      </AutoHeight>
    </section>
  );
}

/** Counts down to the supervisor's next try. */
function NextTry({ at }: { at: string }) {
  const left = Date.parse(at) - useNow(1000);
  return <span className="whitespace-nowrap text-fg tabular">{left > 0 ? `Next try in ${countdown(left)}` : "Trying again…"}</span>;
}

function Timeline({ transitions, agent }: { transitions: ComponentTransition[]; agent?: boolean }) {
  const spring = useSpring("snappy");
  // The fetched history and live events can carry the same transition: show it once.
  const seen = new Set<string>();
  const list = newestFirst(
    transitions.filter((t) => {
      const k = `${t.at}${t.from}${t.to}`;
      return !seen.has(k) && seen.add(k);
    }),
  );
  return (
    <section className="flex flex-col gap-2">
      <h2 className="text-xs font-medium text-fg-subtle">Transitions</h2>
      {list.length === 0 ? (
        <p className="text-xs text-fg-subtle">
          {agent ? (
            <>
              The kild agent keeps this one's history: <code className="font-mono text-[11px]">journalctl -u kild-agent</code>
            </>
          ) : (
            "No transitions recorded yet."
          )}
        </p>
      ) : (
        <ol className="relative flex flex-col">
          <span aria-hidden className="absolute top-3 bottom-3 left-[6.5px] w-px bg-line" />
          <AnimatePresence initial={false}>
            {list.map((t, i) => (
              <motion.li
                key={`${t.at}${t.from}${t.to}`}
                layout="position"
                initial={{ opacity: 0, y: -6 }}
                animate={{ opacity: 1, y: 0 }}
                transition={spring}
                className="relative flex items-start gap-3 py-1.5 pl-6"
              >
                <span className="absolute top-[7px] left-0 grid h-4 w-3.5 place-items-center bg-bg">
                  <Mark tone={componentTone(t.to)} size={13} over={i > 0} />
                </span>
                <div className="min-w-0 flex-1">
                  <div className="text-[13px] text-fg">
                    <span className="text-fg-subtle">{componentLabel[t.from]}</span> → {componentLabel[t.to]}
                  </div>
                  {t.message && <Truncated as="div" className="text-2xs text-fg-muted">{t.message}</Truncated>}
                </div>
                <time dateTime={t.at} title={new Date(t.at).toLocaleString()} className="shrink-0 font-mono text-2xs text-fg-subtle">
                  {ago(t.at)}
                </time>
              </motion.li>
            ))}
          </AnimatePresence>
        </ol>
      )}
    </section>
  );
}

function Capabilities({ caps }: { caps?: Record<string, unknown> }) {
  const entries = Object.entries(caps ?? {});
  return (
    <section className="flex flex-col gap-2">
      <h2 className="text-xs font-medium text-fg-subtle">Capabilities</h2>
      {entries.length === 0 ? (
        <p className="text-xs text-fg-subtle">None declared.</p>
      ) : (
        <div className="flex flex-wrap gap-1.5">
          {entries.map(([k, v]) => (
            <span
              key={k}
              className={cn(
                "inline-flex h-6 items-center gap-1 rounded-full px-2 font-mono text-[11px]",
                v === false ? "bg-tint/[0.03] text-fg-faint line-through" : "bg-tint/[0.06] text-fg-muted",
              )}
            >
              {k}
              {typeof v !== "boolean" && <span className="text-fg-subtle">{String(v)}</span>}
            </span>
          ))}
        </div>
      )}
    </section>
  );
}

function display(s: JsonSchema, v: unknown, stored = false): string {
  if (s["x-secret"]) return secretIsSet(v) ? "set" : stored ? "set · hidden" : "not set"; // stored: kept on the server, never sent back
  if (v === undefined || v === null || v === "") return "—";
  const w = widgetFor(s);
  if (typeof v === "number" && w === "duration") return formatDuration(v);
  if (typeof v === "number" && w === "bytes") return formatBytes(v);
  if (typeof v === "boolean") return v ? "on" : "off";
  return typeof v === "object" ? JSON.stringify(v) : String(v);
}

function ConfigSummary({ c }: { c: ComponentInstance }) {
  const props = Object.entries(c.configSchema.properties ?? {}).filter(([, s]) => !s["x-ui"]?.advanced);
  return (
    <section className="flex flex-col gap-2">
      <h2 className="text-xs font-medium text-fg-subtle">Configuration</h2>
      {c.configNote && <p className="text-xs text-pretty text-warning">{c.configNote}</p>}
      <dl className="flex flex-col gap-1.5 text-xs">
        {props.map(([k, s]) => (
          <div key={k} className="flex items-baseline gap-2">
            <dt className="shrink-0 text-fg-subtle">{s.title ?? k}</dt>
            <dd className="min-w-0 flex-1 truncate text-right font-mono text-[11px] text-fg-muted" title={display(s, c.config[k], !!c.secretsSet?.includes(`/${k}`))}>
              {display(s, c.config[k], !!c.secretsSet?.includes(`/${k}`))}
            </dd>
          </div>
        ))}
      </dl>
    </section>
  );
}

function Configure({ c, open, onOpenChange, focus }: { c: ComponentInstance; open: boolean; onOpenChange(o: boolean): void; focus?: string }) {
  const qc = useQueryClient();
  const [draft, setDraft] = useState(c.config);
  const [tried, setTried] = useState(false);
  const [wasOpen, setWasOpen] = useState(open);
  // Each opening starts from the current configuration.
  if (open !== wasOpen) {
    setWasOpen(open);
    if (open) {
      setDraft(c.config);
      setTried(false);
    }
  }
  const save = async () => {
    setTried(true);
    if (Object.keys(validateAll(c.configSchema, draft)).length) return;
    const inUse = c.isDefault || c.state === "serving";
    const gpus = draft.gpu === true && c.config.gpu !== true && !!c.configSchema.properties?.gpuExclude; // D381
    if (
      gpus &&
      !(await confirm({
        title: `Give GPUs to services on ${c.nodeName ?? "this server"}?`,
        body: "A container with a GPU talks to the driver in this machine's kernel, and a mistake in it can give that container the whole machine. Allow projects only when you trust their code. Nobody has a GPU until you allow their project too.",
        confirmLabel: "Give GPUs to services",
        danger: true,
      }))
    )
      return;
    if (
      inUse &&
      !gpus &&
      !(await confirm({
        title: `Reconfigure ${c.name}?`,
        body: c.agent
          ? `${c.name} runs under the kild agent${c.nodeName ? ` on ${c.nodeName}` : ""}${c.isDefault ? " as the default for its kind" : ""}. The agent applies the new configuration; if it is wrong, every workload on ${c.nodeName ?? "this host"} that needs it fails until you fix it.`
          : `${c.name} is in use${c.isDefault ? " as the default for its kind" : ""}. Kild applies the new configuration live; if it is wrong, work that depends on it fails until you fix it. Test the connection first if you can.`,
        confirmLabel: "Apply configuration",
        danger: true,
      }))
    )
      return;
    try {
      const instance = await api.configureComponent(c.id, draft).catch(async (e: unknown) => {
        // A change the server wants confirmed (n/cf DNS-free dropping names, D137): say what it said, then send it again.
        if (!(e instanceof ApiError && e.code === "confirmation_required")) throw e;
        const ok = await confirm({ title: `Apply ${c.name}'s configuration?`, body: e.detail ?? e.message, confirmLabel: "Apply anyway", danger: true });
        if (!ok) return null;
        return api.configureComponent(c.id, draft, true);
      });
      if (!instance) return;
      qc.setQueryData<{ instance: ComponentInstance; transitions: ComponentTransition[] }>(qk.component(c.id), (v) => (v ? { ...v, instance } : v));
      void qc.invalidateQueries({ queryKey: qk.components });
      toast({ title: `${c.name} reconfigured`, tone: "success" });
      onOpenChange(false);
    } catch (e) {
      toast({ title: "Couldn't save the configuration", description: errorText(e), tone: "danger" });
    }
  };
  return (
    <Sheet
      open={open}
      onOpenChange={onOpenChange}
      title={c.configNote ? c.name : `Configure ${c.name}`}
      description={<span className="font-mono text-2xs">{c.component}</span>}
      footer={
        c.configNote ? (
          <Button variant="ghost" onClick={() => onOpenChange(false)}>
            Close
          </Button>
        ) : (
          <>
            <Button variant="ghost" onClick={() => onOpenChange(false)}>
              Cancel
            </Button>
            <Button variant="primary" onClick={save}>
              Save
            </Button>
          </>
        )
      }
    >
      {c.configNote && <p className="mb-3 rounded-md bg-warning/10 px-3 py-2 text-xs text-pretty text-fg">{c.configNote}</p>}
      <SchemaForm
        schema={c.configSchema}
        value={draft}
        onChange={setDraft}
        readOnly={!!c.configNote}
        showErrors={tried}
        onTest={(v) => api.testComponent(c.id, v)}
        focus={focus}
        secretsSet={c.secretsSet}
      />
    </Sheet>
  );
}

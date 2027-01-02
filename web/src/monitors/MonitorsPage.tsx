// /p/$projectId/monitors: alert rules with their state, firing first
// (Prometheus' inactive → pending → firing, plus resolving inside
// keep_firing_for, and paused). Left: the alerts feed entry and every monitor.
// Right: the selected monitor (state, Test, ack, silence, enable, history) or
// the project's alerts feed. Live over project.<id>; nothing polls.
import { useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { Activity, Bell, Sigma, CalendarClock, BellOff, BellRing, Copy, CopyPlus, Ellipsis, FlaskConical, Globe, Pause, Pencil, Play, Plus, RadioTower, ScrollText, SearchX, Trash2, UserCheck, UserX, Zap } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useMemo, useState, type KeyboardEvent } from "react";
import { setAppContext } from "@/app/context";
import { mentionItem, monitorMention } from "@/assistant/mention-menu";
import { MetricsTabs } from "@/screens/MetricsTabs";
import { monitorsRoute, type MonitorsSearch } from "@/app/router";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { moveFocus } from "@/notify/parts";
import { copy } from "@/panel/ops";
import { errText } from "@/traces/http";
import { useNow, useOpenKey, useProjectEnv } from "@/traces/parts";
import { useObsSetting } from "@/traces/settings";
import { fmtValue } from "@/dashboards/logic";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import { inOrder } from "@/ui/in-order";
import { Input } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { monitorsApi } from "./api";
import { MonitorEditor, TestResult } from "./Editor";
import { useObsLive } from "./live";
import { blank, canAck, describe, isAcked, isSilenced, STATE_LABEL, stateOf, toInput, unitOf } from "./logic";
import { ProbesPanel, useProbes } from "./Probes";
import { toast } from "@/ui/toast";
import { AckedTag, SeverityTag, SilencedTag, StateGlyph, StatePill, stateText } from "./parts";
import { ackMonitor, deleteMonitor, setEnabled, silenceMonitor, silencePresets, unsilenceMonitor, useAlerts, useHistory, useMonitors } from "./queries";
import type { AlertEvent, CheckResult, Monitor, MonitorInput, MonitorKind } from "./types";
import { Truncated } from "@/ui/tooltip";

const KIND_ICON: Record<MonitorKind, typeof Activity> = { metric: Activity, logs: ScrollText, absence: SearchX, uptime: Globe, cron: CalendarClock, query: Sigma };
const KIND_LABEL: Record<MonitorKind, string> = { metric: "Metric threshold…", logs: "Log lines…", absence: "Data stops arriving…", uptime: "Uptime check…", cron: "Cron job or heartbeat…", query: "Query threshold…" };

export function MonitorsPage() {
  const { projectId } = monitorsRoute.useParams();
  const search = monitorsRoute.useSearch();
  const navigate = useNavigate({ from: monitorsRoute.fullPath });
  const go = (patch: Partial<MonitorsSearch>) => void navigate({ search: (s: MonitorsSearch) => ({ ...s, ...patch }), replace: true });
  const qc = useQueryClient();
  const list = useMonitors(projectId);
  const { envs, envId, resources } = useProjectEnv(projectId, search.env);
  const [editing, setEditing] = useState<Monitor | null>(null);
  const [silencing, setSilencing] = useState<Monitor | null>(null);
  const [dupe, setDupe] = useState<MonitorInput | null>(null);
  const [probesOpen, setProbesOpen] = useState(false);
  const probes = useProbes(projectId);
  useObsLive(projectId);
  useEffect(() => setAppContext({ projectId, envId, view: "metrics", selection: [] }), [projectId, envId]); // a section of Metrics

  const all = list.data ?? [];
  const selected = all.find((m) => m.id === search.monitor);
  const firing = all.filter((m) => stateOf(m) === "firing").length;
  const pending = all.filter((m) => stateOf(m) === "pending").length;
  const preset = useMemo(() => dupe ?? (search.new ? { ...blank(search.new, { environmentId: search.env ?? envId, serviceId: search.service }) } : undefined), [dupe, search.new, search.env, search.service, envId]);
  const editorOpen = !!search.new || !!editing || !!dupe;
  const newMonitor = (k: MonitorKind) => go({ new: k });

  const presets = useObsSetting("ui.monitors.silence_presets");
  const menu = (m: Monitor): MenuEntry[] => monitorMenu(m, {
    presets,
    edit: () => setEditing(m),
    silence: () => setSilencing(m),
    test: () => go({ monitor: m.id }),
    duplicate: () => (setEditing(null), setDupe({ ...toInput(m), name: `${m.name} copy` })),
    del: async () => {
      if ((await deleteMonitor(qc, m)) && search.monitor === m.id) go({ monitor: undefined });
    },
    qc,
  });

  return (
    // Same frame and header as the Metrics page, so switching sections moves nothing.
    <div ref={inOrder} className="flex h-full flex-col px-2 pt-5 pb-2">
      <header className="flex shrink-0 items-center justify-between gap-4 pb-5">
        <h1 className="font-display text-2xl font-semibold">Metrics</h1>
        <div className="flex items-center gap-2">
        <DropdownMenu
          align="end"
          entries={(Object.keys(KIND_LABEL) as MonitorKind[]).map((k) => ({ kind: "item", label: KIND_LABEL[k], icon: KIND_ICON[k], onSelect: () => newMonitor(k) }))}
          trigger={
            <Button size="sm" variant="primary" icon={Plus}>
              New monitor
            </Button>
          }
        />
        <MetricsTabs projectId={projectId} envId={envId} value="monitors" />
        </div>
      </header>

      {list.error ? (
        <EmptyState icon={Bell} title="Couldn't load the monitors" body={errText(list.error)} action={<Button onClick={() => list.refetch()}>Try again</Button>} />
      ) : list.data && !all.length ? (
        <EmptyState
          icon={Bell}
          title="No monitors yet"
          body="A monitor watches a metric, a log query, data that stops arriving, or a URL, and notifies the project's channels when it fires. Start from a common one:"
          action={
            <div className="flex flex-wrap justify-center gap-2">
              <Button size="sm" onClick={() => newMonitor("logs")}>
                Error spike
              </Button>
              <Button size="sm" onClick={() => newMonitor("metric")}>
                High CPU
              </Button>
              <Button size="sm" onClick={() => newMonitor("uptime")}>
                Site is up
              </Button>
            </div>
          }
        />
      ) : (
        <div className="flex min-h-0 flex-1 gap-4">
          <aside aria-label="Monitors" className="-mx-1 flex w-[340px] shrink-0 flex-col overflow-y-auto px-1 pb-2">
            <button
              type="button"
              onClick={() => (setProbesOpen(false), go({ monitor: undefined }))}
              className={cn("mb-1 flex items-center gap-2.5 rounded-md px-2.5 py-2 text-left text-[13px] outline-none k-ring transition-colors duration-[calc(140ms*var(--k-dur,1))]", !selected && !probesOpen ? "bg-tint/[0.07]" : "hover:bg-tint/[0.04]")}
            >
              <span className="grid size-6 place-items-center rounded-xs bg-tint/[0.06] text-fg-muted">
                <BellRing size={13} aria-hidden />
              </span>
              <span className="flex-1 text-fg">Alerts</span>
              {firing + pending > 0 && <span className="rounded-full bg-danger/14 px-1.5 text-2xs leading-5 text-danger tabular-nums">{firing + pending} active</span>}
            </button>
            <button
              type="button"
              onClick={() => (setProbesOpen(true), go({ monitor: undefined }))}
              className={cn("mb-1 flex items-center gap-2.5 rounded-md px-2.5 py-2 text-left text-[13px] outline-none k-ring transition-colors duration-[calc(140ms*var(--k-dur,1))]", probesOpen && !selected ? "bg-tint/[0.07]" : "hover:bg-tint/[0.04]")}
            >
              <span className="grid size-6 place-items-center rounded-xs bg-tint/[0.06] text-fg-muted">
                <RadioTower size={13} aria-hidden />
              </span>
              <span className="flex-1 text-fg">Probes</span>
              <span className="text-2xs text-fg-subtle tabular-nums">{probes.data ? (probes.data.length ? `${probes.data.filter((p) => p.reporting).length} of ${probes.data.length} reporting` : "Check from elsewhere") : ""}</span>
            </button>
            {list.data ? (
              <MonitorList monitors={all} selected={selected?.id} onSelect={(id) => go({ monitor: id })} menu={menu} onEdit={setEditing} />
            ) : (
              <div className="flex flex-col gap-1" aria-busy aria-label="Loading monitors">
                {Array.from({ length: 5 }, (_, i) => (
                  <Skeleton key={i} className="h-14" />
                ))}
              </div>
            )}
          </aside>
          <main className="flex min-w-0 flex-1 flex-col gap-3 overflow-y-auto pb-2">
            {search.monitor && list.data && !selected && (
              <output className="block shrink-0 rounded-md bg-tint/[0.04] px-3 py-2 text-xs text-fg-muted">That monitor no longer exists (deleted, or in another project). Showing the alerts feed.</output>
            )}
            <AnimatePresence initial={false} mode="popLayout">
              {selected ? (
                <Fade key={selected.id}>
                  <MonitorDetail m={selected} menu={() => menu(selected)} onEdit={() => setEditing(selected)} onSilence={() => setSilencing(selected)} />
                </Fade>
              ) : probesOpen ? (
                <Fade key="probes">
                  <ProbesPanel projectId={projectId} monitors={all.filter((m) => m.kind === "uptime")} />
                </Fade>
              ) : (
                <Fade key="feed">
                  <AlertsFeed menu={menu} projectId={projectId} monitors={all} onOpen={(id) => go({ monitor: id })} />
                </Fade>
              )}
            </AnimatePresence>
          </main>
        </div>
      )}

      <MonitorEditor
        projectId={projectId}
        open={editorOpen}
        monitor={editing}
        preset={preset}
        envs={envs}
        resources={resources}
        onClose={() => {
          setEditing(null);
          setDupe(null);
          go({ new: undefined, service: undefined });
        }}
        onSaved={(m) => {
          setEditing(null);
          setDupe(null);
          go({ new: undefined, service: undefined, monitor: m.id });
        }}
      />
      <SilenceDialog m={silencing} onClose={() => setSilencing(null)} />
    </div>
  );
}

function Fade({ children }: { children: React.ReactNode }) {
  const spring = useSpring("gentle");
  const reduce = useReduce();
  return (
    <motion.div
      initial={reduce ? { opacity: 0 } : { opacity: 0, y: -6, filter: "blur(2px)" }}
      animate={{ opacity: 1, y: 0, filter: "blur(0px)" }}
      exit={reduce ? { opacity: 0 } : { opacity: 0, y: -6, filter: "blur(2px)", transition: { duration: 0.12 } }}
      transition={spring}
      className="flex flex-col gap-3"
    >
      {children}
    </motion.div>
  );
}

// ---------------------------------------------------------------- menu

function monitorMenu(m: Monitor, a: { presets: string; edit: () => void; silence: () => void; test: () => void; duplicate: () => void; del: () => void; qc: ReturnType<typeof useQueryClient> }): MenuEntry[] {
  const silenced = isSilenced(m);
  const target = m.kind !== "uptime" ? "" : !m.checkType || m.checkType === "http" ? (m.url ?? "") : m.checkType === "dns" ? (m.host ?? "") : `${m.host ?? ""}:${m.port || 443}`;
  return [
    { kind: "item", label: "Run now", icon: Zap, shortcut: ["r"], onSelect: () => void runNow(m) },
    { kind: "item", label: "Edit…", icon: Pencil, shortcut: ["e"], onSelect: a.edit },
    { kind: "item", label: "Duplicate…", icon: CopyPlus, shortcut: ["d"], onSelect: a.duplicate },
    { kind: "item", label: "Open details", icon: FlaskConical, shortcut: ["t"], onSelect: a.test },
    { kind: "separator" },
    isAcked(m)
      ? { kind: "item", label: "Unacknowledge", icon: UserX, onSelect: () => void ackMonitor(a.qc, m, false) }
      : { kind: "item", label: "Acknowledge", icon: UserCheck, shortcut: ["a"], disabled: canAck(m) ? false : "Only a firing alert can be acknowledged", onSelect: () => void ackMonitor(a.qc, m, true) },
    silenced
      ? { kind: "item", label: "Unsilence", icon: Bell, onSelect: () => void unsilenceMonitor(a.qc, m) }
      : {
          kind: "submenu",
          label: "Silence",
          icon: BellOff,
          items: [
            ...silencePresets(a.presets).map((p): MenuEntry => ({ kind: "item", label: `For ${p.label}`, onSelect: () => void silenceMonitor(a.qc, m, { durationSeconds: p.seconds }, `for ${p.label}`) })),
            { kind: "separator" },
            { kind: "item", label: "Until…", onSelect: a.silence },
          ],
        },
    { kind: "item", label: m.enabled ? "Pause" : "Resume", icon: m.enabled ? Pause : Play, shortcut: ["p"], onSelect: () => void setEnabled(a.qc, m, !m.enabled) },
    { kind: "separator" },
    ...(target ? [{ kind: "item", label: "Copy address", icon: Copy, onSelect: () => void copy(target, "the address") } as MenuEntry] : []),
    mentionItem(monitorMention(m)),
    { kind: "item", label: "Copy id", icon: Copy, onSelect: () => void copy(m.id, "the monitor id") },
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, shortcut: ["delete"], onSelect: a.del },
  ];
}

/** Runs a saved monitor once without changing its state, and says what it saw. */
async function runNow(m: Monitor) {
  try {
    const r = await monitorsApi.run(m.projectId, m.id);
    const bad = !!r.error || r.breach;
    toast({ tone: bad ? "danger" : "success", title: r.error ? `${m.name}: the check failed` : r.breach ? `${m.name}: it would fire now` : `${m.name}: it wouldn't fire now`, description: r.error ?? r.message });
  } catch (e) {
    toast({ tone: "danger", title: `Couldn't run ${m.name}`, description: errText(e) });
  }
}

// ---------------------------------------------------------------- list

function MonitorList({ monitors, selected, onSelect, menu, onEdit }: { monitors: Monitor[]; selected?: string; onSelect: (id: string) => void; menu: (m: Monitor) => MenuEntry[]; onEdit: (m: Monitor) => void }) {
  const qc = useQueryClient();
  const now = useNow(useObsSetting("ui.monitors.clock"));
  const keys = (e: KeyboardEvent<HTMLElement>, m: Monitor) => {
    if (moveFocus(e.currentTarget.parentElement, e.key)) return e.preventDefault();
    const k = e.key.toLowerCase();
    if (k === "enter" || k === " ") onSelect(m.id);
    else if (k === "e") onEdit(m);
    else if (k === "a" && canAck(m)) void ackMonitor(qc, m, !isAcked(m));
    else if (e.key === "Delete" || e.key === "Backspace") void deleteMonitor(qc, m);
    else return;
    e.preventDefault();
  };
  return (
    // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- rich rows, not a native select
    <div role="listbox" aria-label="Monitors" className="flex flex-col gap-0.5">
      {monitors.map((m) => {
        const st = stateOf(m);
        return (
          <motion.div
            layout="position"
            key={m.id}
            // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- rich rows; a native option can't hold them
            role="option"
            aria-selected={m.id === selected}
            tabIndex={0}
            onClick={() => onSelect(m.id)}
            onKeyDown={(e) => keys(e, m)}
            onContextMenu={(e) => openContextMenu(e, menu(m))}
            className={cn(
              "flex cursor-default gap-2.5 rounded-md px-2.5 py-2 outline-none k-ring transition-colors duration-[calc(140ms*var(--k-dur,1))]",
              m.id === selected ? "bg-tint/[0.07]" : "hover:bg-tint/[0.04]",
            )}
          >
            <StateGlyph state={st} />
            <div className="min-w-0 flex-1">
              <div className="flex items-center gap-1.5">
                <span className="truncate text-[13px] text-fg">{m.name}</span>
                {isSilenced(m, now) && <SilencedTag until={m.state!.silencedUntil!} />}
                {isAcked(m) && <AckedTag />}
              </div>
              <div className="truncate font-mono text-2xs text-fg-subtle">{describe(m)}</div>
              <div className="flex items-center gap-1.5 text-2xs">
                <span className={stateText[st]}>{STATE_LABEL[st]}</span>
                {m.state?.since && <span className="text-fg-subtle">{ago(m.state.since, now)}</span>}
                {m.state?.hasValue && st !== "paused" && <span className="ml-auto font-mono text-fg-muted tabular-nums">{fmtValue(m.state.value, unitOf(m))}</span>}
              </div>
            </div>
          </motion.div>
        );
      })}
    </div>
  );
}

// ---------------------------------------------------------------- detail

function MonitorDetail({ m, menu, onEdit, onSilence }: { m: Monitor; menu: () => MenuEntry[]; onEdit: () => void; onSilence: () => void }) {
  const qc = useQueryClient();
  const now = useNow(useObsSetting("ui.monitors.clock"));
  const presets = useObsSetting("ui.monitors.silence_presets");
  const st = stateOf(m);
  const [test, setTest] = useState<{ r?: CheckResult; error?: string; at: number } | null>(null);
  const runTest = async () => {
    try {
      setTest({ r: await monitorsApi.run(m.projectId, m.id), at: Date.now() });
    } catch (err) {
      setTest({ error: errText(err), at: Date.now() });
    }
  };
  const Icon = KIND_ICON[m.kind];
  return (
    <>
      {/* oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the same menu as the More button */}
      <section onContextMenu={(e) => openContextMenu(e, menu)} className="rounded-lg bg-surface p-4 shadow-[0_0_0_1px_var(--color-line)]">
        <div className="flex items-start gap-3">
          <StateGlyph state={st} className="size-8" />
          <div className="min-w-0 flex-1">
            <div className="flex items-center gap-2">
              <h2 className="truncate font-display text-lg text-fg">{m.name}</h2>
              <StatePill state={st} />
              <SeverityTag s={m.severity} />
            </div>
            <div className="flex items-center gap-1.5 font-mono text-2xs text-fg-muted">
              <Icon size={11} aria-hidden /> {describe(m)}
            </div>
          </div>
          <label className="flex items-center gap-2 text-xs text-fg-muted" htmlFor={`en-${m.id}`}>
            Enabled
            <Switch id={`en-${m.id}`} checked={m.enabled} onCheckedChange={(v) => void setEnabled(qc, m, v)} />
          </label>
          <DropdownMenu align="end" entries={menu} trigger={<IconButton label="More" icon={Ellipsis} size="icon-sm" />} />
        </div>
        <div className="mt-3 grid grid-cols-3 gap-2">
          <Fact label="Value now" value={m.state?.hasValue ? fmtValue(m.state.value, unitOf(m)) : "no data"} />
          <Fact label={`${STATE_LABEL[st]} since`} value={m.state?.since ? ago(m.state.since, now) : "–"} />
          <Fact label="Last checked" value={m.state?.lastEval ? ago(m.state.lastEval, now) : "not yet"} />
        </div>
        {m.state?.message && <p className="mt-3 text-[13px] text-pretty text-fg">{m.state.message}</p>}
        {m.state?.error && (
          <p role="alert" className="mt-2 rounded-sm bg-danger/10 px-2.5 py-1.5 text-xs text-pretty text-danger">
            The last check failed: {m.state.error}. The state is kept until a check succeeds.
          </p>
        )}
        {(isSilenced(m, now) || isAcked(m)) && (
          <div className="mt-2 flex flex-wrap gap-3 text-xs text-fg-muted">
            {isSilenced(m, now) && (
              <span className="inline-flex items-center gap-1.5">
                <BellOff size={12} aria-hidden /> Silenced until {new Date(m.state!.silencedUntil!).toLocaleString()}
              </span>
            )}
            {isAcked(m) && (
              <span className="inline-flex items-center gap-1.5">
                <UserCheck size={12} aria-hidden /> Acknowledged {m.state?.ackAt ? ago(m.state.ackAt, now) : ""}: no repeat notifications until it resolves
              </span>
            )}
          </div>
        )}
        <div className="mt-4 flex flex-wrap items-center gap-2">
          <Button size="sm" icon={FlaskConical} onClick={runTest}>
            Test now
          </Button>
          {isAcked(m) ? (
            <Button size="sm" icon={UserX} onClick={() => ackMonitor(qc, m, false)}>
              Unacknowledge
            </Button>
          ) : (
            <Button size="sm" icon={UserCheck} disabled={!canAck(m)} title={canAck(m) ? undefined : "Only a firing alert can be acknowledged"} onClick={() => ackMonitor(qc, m, true)}>
              Acknowledge
            </Button>
          )}
          {isSilenced(m, now) ? (
            <Button size="sm" icon={Bell} onClick={() => unsilenceMonitor(qc, m)}>
              Unsilence
            </Button>
          ) : (
            <DropdownMenu
              entries={[
                ...silencePresets(presets).map((p): MenuEntry => ({ kind: "item", label: `For ${p.label}`, onSelect: () => void silenceMonitor(qc, m, { durationSeconds: p.seconds }, `for ${p.label}`) })),
                { kind: "separator" },
                { kind: "item", label: "Until…", onSelect: onSilence },
              ]}
              trigger={
                <Button size="sm" icon={BellOff}>
                  Silence
                </Button>
              }
            />
          )}
          <Button size="sm" variant="ghost" icon={Pencil} onClick={onEdit}>
            Edit
          </Button>
        </div>
        <div className="mt-2">
          <TestResult t={test} unit={unitOf(m)} onDismiss={() => setTest(null)} />
        </div>
      </section>
      <History projectId={m.projectId} id={m.id} unit={unitOf(m)} />
    </>
  );
}

function Fact({ label, value }: { label: string; value: string }) {
  return (
    <div className="rounded-sm bg-tint/[0.04] px-2.5 py-1.5">
      <div className="text-[10px] text-fg-subtle">{label}</div>
      <div className="font-mono text-xs text-fg tabular-nums">{value}</div>
    </div>
  );
}

const EVENT_TEXT: Record<AlertEvent["kind"], string> = { state: "", ack: "Acknowledged", unack: "Unacknowledged", silence: "Silenced", unsilence: "Unsilenced", test: "Tested" };

function EventRow({ e, name, unit, onOpen, menu }: { menu?: () => MenuEntry[]; e: AlertEvent; name?: string; unit: Parameters<typeof fmtValue>[1]; onOpen?: () => void }) {
  const to = e.to as keyof typeof STATE_LABEL | undefined;
  const body = (
    <>
      {e.kind === "state" && to && STATE_LABEL[to] ? <StateGlyph state={to} className="size-5" /> : <span className="grid size-5 place-items-center text-fg-subtle">•</span>}
      <div className="min-w-0 flex-1">
        <div className="flex items-baseline gap-1.5 text-xs">
          {name && <span className="font-medium text-fg">{name}</span>}
          <span className={e.kind === "state" && to ? stateText[to] : "text-fg-muted"}>
            {e.kind === "state" ? `${e.from ? `${STATE_LABEL[e.from as keyof typeof STATE_LABEL] ?? e.from} → ` : ""}${to ? STATE_LABEL[to] : ""}` : EVENT_TEXT[e.kind]}
          </span>
          {e.kind === "state" && <span className="font-mono text-2xs text-fg-subtle tabular-nums">{fmtValue(e.value, unit)}</span>}
        </div>
        {e.message && <Truncated as="p" className="text-2xs text-fg-subtle">{e.message}</Truncated>}
      </div>
      <time className="shrink-0 text-2xs text-fg-subtle tabular-nums" title={new Date(e.time).toLocaleString()}>
        {ago(e.time)}
      </time>
    </>
  );
  return onOpen ? (
    <button type="button" onClick={onOpen} onContextMenu={menu && ((ev) => openContextMenu(ev, menu))} className="flex w-full items-start gap-2 rounded-sm px-2 py-1.5 text-left outline-none k-ring hover:bg-tint/[0.04]">
      {body}
    </button>
  ) : (
    <div className="flex items-start gap-2 px-2 py-1.5">{body}</div>
  );
}

function History({ projectId, id, unit }: { projectId: string; id: string; unit: Parameters<typeof fmtValue>[1] }) {
  const h = useHistory(projectId, id);
  const items = h.data?.pages.flatMap((p) => p.items) ?? [];
  return (
    <section className="rounded-lg bg-surface p-2 shadow-[0_0_0_1px_var(--color-line)]">
      <h3 className="px-2 pt-1 pb-1.5 text-xs font-medium text-fg-muted">History</h3>
      {h.error ? (
        <p className="px-2 pb-2 text-xs text-danger">{errText(h.error)}</p>
      ) : !h.data ? (
        <Skeleton className="m-2 h-16" />
      ) : !items.length ? (
        <p className="px-2 pb-2 text-xs text-fg-subtle">Nothing yet. State changes, acknowledgements and silences show up here (kept for monitors.history.retention).</p>
      ) : (
        <>
          {items.map((e) => (
            <EventRow key={e.id} e={e} unit={unit} />
          ))}
          {h.hasNextPage && (
            <Button size="xs" variant="ghost" className="m-1" pending={h.isFetchingNextPage} onClick={() => h.fetchNextPage()}>
              Older
            </Button>
          )}
        </>
      )}
    </section>
  );
}

// ---------------------------------------------------------------- alerts feed

function AlertsFeed({ projectId, monitors, menu, onOpen }: { menu: (m: Monitor) => MenuEntry[]; projectId: string; monitors: Monitor[]; onOpen: (id: string) => void }) {
  const a = useAlerts(projectId);
  const first = a.data?.pages[0];
  const history = a.data?.pages.flatMap((p) => p.history) ?? [];
  const byId = new Map(monitors.map((m) => [m.id, m]));
  return (
    <>
      <section className="rounded-lg bg-surface p-2 shadow-[0_0_0_1px_var(--color-line)]">
        <h3 className="px-2 pt-1 pb-1.5 text-xs font-medium text-fg-muted">Active now</h3>
        {a.error ? (
          <p className="px-2 pb-2 text-xs text-danger">{errText(a.error)}</p>
        ) : !first ? (
          <Skeleton className="m-2 h-12" />
        ) : !first.active.length ? (
          <p className="flex items-center gap-2 px-2 pb-2 text-[13px] text-fg-muted">
            <StateGlyph state="ok" className="size-5" /> All clear: nothing is firing or pending.
          </p>
        ) : (
          first.active.map((m) => (
            <button key={m.id} type="button" onClick={() => onOpen(m.id)} onContextMenu={(e) => openContextMenu(e, menu(m))} className="flex w-full items-center gap-2.5 rounded-sm px-2 py-1.5 text-left outline-none k-ring hover:bg-tint/[0.04]">
              <StateGlyph state={stateOf(m)} />
              <div className="min-w-0 flex-1">
                <div className="truncate text-[13px] text-fg">{m.name}</div>
                <Truncated as="div" className="text-2xs text-fg-subtle">{m.state?.message}</Truncated>
              </div>
              <span className="text-2xs text-fg-subtle">{m.state?.since ? ago(m.state.since) : ""}</span>
            </button>
          ))
        )}
      </section>
      <section className="rounded-lg bg-surface p-2 shadow-[0_0_0_1px_var(--color-line)]">
        <h3 className="px-2 pt-1 pb-1.5 text-xs font-medium text-fg-muted">Recent</h3>
        {first && !history.length && <p className="px-2 pb-2 text-xs text-fg-subtle">No alert history yet.</p>}
        {history.map((e) => {
          const m = byId.get(e.monitorId);
          return <EventRow key={e.id} e={e} name={m?.name ?? "Deleted monitor"} unit={m ? unitOf(m) : "none"} onOpen={m ? () => onOpen(m.id) : undefined} menu={m && (() => menu(m))} />;
        })}
        {a.hasNextPage && (
          <Button size="xs" variant="ghost" className="m-1" pending={a.isFetchingNextPage} onClick={() => a.fetchNextPage()}>
            Older
          </Button>
        )}
      </section>
    </>
  );
}

// ---------------------------------------------------------------- silence until

function SilenceDialog(props: { m: Monitor | null; onClose: () => void }) {
  return <SilenceDialogBody key={useOpenKey(!!props.m)} {...props} />;
}

function SilenceDialogBody({ m, onClose }: { m: Monitor | null; onClose: () => void }) {
  const qc = useQueryClient();
  // Opened at: the default is two hours later, and the time must be after it.
  const [opened] = useState(() => Date.now());
  const [until, setUntil] = useState(() => {
    const t = new Date(opened + 2 * 3600_000);
    t.setSeconds(0, 0);
    return new Date(t.getTime() - t.getTimezoneOffset() * 60_000).toISOString().slice(0, 16);
  });
  const at = Date.parse(until);
  const bad = !Number.isFinite(at) || at <= opened;
  return (
    <Dialog
      open={!!m}
      onOpenChange={(o) => !o && onClose()}
      title={m ? `Silence “${m.name}” until…` : ""}
      description="It keeps evaluating and the activity feed records changes, but nothing notifies until then."
      size="sm"
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button
            variant="primary"
            disabled={bad}
            onClick={async () => {
              if (!m) return;
              await silenceMonitor(qc, m, { until: new Date(at).toISOString() }, `until ${new Date(at).toLocaleString()}`);
              onClose();
            }}
          >
            Silence
          </Button>
        </>
      }
    >
      <Input type="datetime-local" aria-label="Silence until" value={until} onChange={(e) => setUntil(e.target.value)} />
      <p className="mt-1.5 h-4 text-2xs text-danger">{until && bad ? "Pick a time in the future." : ""}</p>
    </Dialog>
  );
}

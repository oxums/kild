// Sandboxes tab (docs/10, D90): the environment's sandboxes on the left with
// their state and time left, the chosen one on the right as a live terminal,
// a Run view or its details, and the snapshots new sandboxes start from.
// Every row has a context menu with the primary actions; every action is
// also a button. Booting shows loading.dev's trace spinner (CLAUDE.md).
import { Boxes, Camera, ChartSpline, Clock, Copy, FolderSync, Hand, HeartPulse, Infinity as Forever, Info, KeyRound, MoreHorizontal, Plug, Pause, Play, Plus, SquareTerminal, TerminalSquare, Trash2, UserRoundPlus } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useId, useState } from "react";
import { ago, bytes } from "@/lib/format";
import { bootTime } from "@/lib/pull-format";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { CommandLine } from "@/screens/doctor-parts";
import { SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { NodeTag } from "@/nodes/parts";
import { errText } from "@/traces/http";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerClassic } from "@/ui/spinners";
import { toneText } from "@/ui/status";
import { Tabs } from "@/ui/tabs";
import type { Sandbox, SandboxSnapshot } from "./api";
import { addSandboxTime, canResumeFiles, copy, deleteSandbox, foreverEntry, keepAliveSandbox, pauseSandbox, resumeFiles, resumeSandbox, sandboxMenu, setForever, shareSandbox, snapshotMenu, snapshotSandbox, toggleHold } from "./actions";
import { BootLine, BootSpinner } from "./Booting";
import { CreateDialog } from "./CreateDialog";
import { EmptySnapshots } from "./EmptySnapshots";
import { FixCard } from "@/fixes/FixHint";
import { useFixHint } from "@/fixes/api";
import { busy, can, coldNote, filesRemain, imageName, LOST, messageParts, minutesLabel, parseMinutes, sandboxLeft, sandboxTone, spanText, startWords, stateLabel, timeSplit } from "./logic";
import { Switch } from "@/ui/switch";
import { useSandboxDefaults, useSandboxes, useSandboxesLive, useSandboxSnapshots } from "./queries";
import { PortsView } from "./PortsView";
import { RunView } from "./RunView";
import { SandboxTerminal } from "./SandboxTerminal";
import { SandboxMetrics } from "./SandboxMetrics";
import { openSandboxSsh, SandboxSshHost } from "./SandboxSsh";
import { StartBadge } from "./StartBadge";
import { Truncated } from "@/ui/tooltip";

export type SandboxTab = "terminal" | "run" | "info" | "ports" | "metrics";

/** Now, refreshed every `tick` ms while mounted (the countdowns). */
function useNow(tick: number) {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), Math.max(250, tick));
    return () => clearInterval(t);
  }, [tick]);
  return now;
}

export function StateMark({ s }: { s: Sandbox }) {
  if (s.state === "creating") return <BootSpinner s={s} size={14} />;
  if (busy(s.state)) return <SpinnerClassic size={14} className={toneText[sandboxTone(s.state)]} />;
  return (
    <span className="grid size-3.5 place-items-center">
      <span className={cn("size-1.5 rounded-full bg-current transition-colors duration-[calc(300ms*var(--k-dur,1))]", toneText[sandboxTone(s.state)])} />
    </span>
  );
}

function Countdown({ s, now }: { s: Sandbox; now: number }) {
  const warn = useSetting("ui.sandboxes.timeout_warning");
  if (s.state === "failed" || s.state === "stopped" || s.state === "lost") return <span className="text-fg-subtle">-</span>;
  const left = sandboxLeft(s, now);
  return (
    <span
      title={left.why ?? `Times out ${new Date(s.timeoutAt).toLocaleString()}`}
      className={cn("inline-flex items-center gap-1 align-bottom tabular-nums", !left.why && left.ms < warn ? "text-warning" : "text-fg-subtle")}
    >
      {s.runForever ? <Forever aria-hidden size={12} className="shrink-0" /> : left.why && <Pause aria-label={left.why} size={9} fill="currentColor" className="shrink-0" />}
      {left.text}
    </span>
  );
}

export function SandboxesPage({
  envId,
  selected,
  tab,
  start,
  onStarted,
  onSelect,
}: {
  projectId: string;
  envId: string;
  selected?: string;
  tab?: SandboxTab;
  /** A link asked for New sandbox, with this node picked. */
  start?: { node?: string };
  onStarted?(): void;
  onSelect(id: string | undefined, tab?: SandboxTab): void;
}) {
  useSandboxesLive(envId);
  const list = useSandboxes(envId);
  const snaps = useSandboxSnapshots(envId);
  const [creating, setCreating] = useState<{ from?: string } | null>(null);
  const now = useNow(useSetting("ui.sandboxes.countdown_tick"));
  const defaultTab = useSetting("ui.sandboxes.default_tab");
  const sandboxes = list.data ?? [];
  const current = sandboxes.find((s) => s.id === selected) ?? (selected ? undefined : sandboxes[0]);
  const open = (s: Sandbox, t?: SandboxTab) => onSelect(s.id, t);

  return (
    <div className="flex h-full flex-col gap-5 overflow-hidden px-2 pt-5 pb-4">
      <header className="flex items-center justify-between gap-4">
        <div className="flex items-baseline gap-3">
          <h1 className="font-display text-2xl font-semibold">Sandboxes</h1>
        </div>
        <Button variant="primary" size="sm" icon={Plus} onClick={() => setCreating({})}>
          New sandbox
        </Button>
      </header>

      {list.isPending ? (
        <div className="flex flex-col gap-1.5" aria-busy>
          {[0, 1, 2].map((i) => (
            <Skeleton key={i} className="h-12 w-80 rounded-md" />
          ))}
        </div>
      ) : list.error ? (
        <EmptyState icon={Boxes} title="Couldn't load sandboxes" body={errText(list.error)} action={<Button size="sm" onClick={() => list.refetch()}>Try again</Button>} />
      ) : sandboxes.length === 0 ? (
        <div className="min-h-0 overflow-y-auto">
          <EmptyState
            icon={Boxes}
            title="No sandboxes yet"
            action={
              <Button variant="primary" size="sm" icon={Plus} onClick={() => setCreating({})}>
                New sandbox
              </Button>
            }
          />
          <EmptySnapshots snaps={snaps.data ?? []} onStart={(id) => setCreating({ from: id })} />
        </div>
      ) : (
        <div className="flex min-h-0 flex-1 gap-4">
          <aside className="flex w-80 shrink-0 flex-col gap-4 overflow-y-auto pb-12">
            <ul className="flex flex-col gap-1" aria-label="Sandboxes">
              <AnimatePresence initial={false}>
                {sandboxes.map((s) => (
                  <Row key={s.id} s={s} now={now} active={current?.id === s.id} onOpen={(t) => open(s, t)} />
                ))}
              </AnimatePresence>
            </ul>
            <Snapshots snaps={snaps.data ?? []} pending={snaps.isPending} onStart={(id) => setCreating({ from: id })} />
          </aside>
          <section className="flex min-w-0 flex-1 flex-col overflow-hidden rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]">
            {current ? (
              <Detail key={current.id} s={current} now={now} tab={tab ?? defaultTab} onTab={(t) => open(current, t)} onGone={() => onSelect(undefined)} />
            ) : (
              <EmptyState icon={Boxes} title="This sandbox is gone" body="It was deleted, maybe by its timeout. Pick another one on the left." />
            )}
          </section>
        </div>
      )}

      <SandboxSshHost />
      <CreateDialog
        envId={envId}
        open={!!creating || !!start}
        onOpenChange={(o) => {
          if (o) return;
          setCreating(null);
          onStarted?.();
        }}
        snapshots={snaps.data ?? []}
        from={creating?.from}
        node={start?.node}
        onCreated={(s) => open(s, "terminal")}
      />
    </div>
  );
}

function Row({ s, now, active, onOpen }: { s: Sandbox; now: number; active: boolean; onOpen(t?: SandboxTab): void }) {
  const spring = useSpring("snappy");
  const menu = useContextMenu(() => sandboxMenu(s, onOpen));
  return (
    <motion.li layout="position" initial={{ opacity: 0, scale: 0.97 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.97 }} transition={spring}>
      <button
        type="button"
        onClick={() => onOpen()}
        onContextMenu={menu}
        aria-current={active || undefined}
        className={cn(
          "flex w-full items-center gap-2.5 rounded-md px-2.5 py-2 text-left outline-none transition-[background-color,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out active:scale-[0.98] focus-visible:ring-2 focus-visible:ring-accent",
          active ? "bg-surface-2 shadow-[0_0_0_1px_var(--color-line)]" : "hover:bg-tint/[0.04]",
        )}
      >
        <StateMark s={s} />
        <span className="min-w-0 flex-1">
          <span className="flex items-center gap-1.5">
            <span className="truncate text-[13px] font-medium text-fg">{s.name}</span>
            <NodeTag name={s.nodeName} />
          </span>
          <span className="flex items-center gap-1.5">
            <span title={s.image} className="min-w-0 flex-1 truncate font-mono text-2xs text-fg-subtle">
              {imageName(s.image)}
            </span>
            <StartBadge s={s} />
          </span>
        </span>
        <span className="flex w-20 shrink-0 flex-col items-end text-2xs leading-4">
          <span className={toneText[sandboxTone(s.state)]}>{stateLabel[s.state]}</span>
          <Countdown s={s} now={now} />
        </span>
      </button>
    </motion.li>
  );
}

function Snapshots({ snaps, pending, onStart }: { snaps: SandboxSnapshot[]; pending: boolean; onStart(id: string): void }) {
  return (
    <div className="flex flex-col gap-1">
      <h2 className="px-2.5 text-xs font-medium text-fg-muted">Snapshots</h2>
      {pending ? (
        <Skeleton className="mx-2.5 h-4 w-40" />
      ) : snaps.length === 0 ? (
        <p className="px-2.5 text-2xs text-pretty text-fg-subtle">None yet. Snapshot a running sandbox to start new ones exactly where it was.</p>
      ) : (
        <ul className="flex flex-col gap-0.5">
          <AnimatePresence initial={false}>
            {snaps.map((x) => (
              <SnapshotRow key={x.id} x={x} onStart={() => onStart(x.id)} />
            ))}
          </AnimatePresence>
        </ul>
      )}
    </div>
  );
}

function SnapshotRow({ x, onStart }: { x: SandboxSnapshot; onStart(): void }) {
  const spring = useSpring("snappy");
  const entries = () => snapshotMenu(x, onStart);
  const menu = useContextMenu(entries);
  return (
    <motion.li layout="position" initial={{ opacity: 0, y: -4 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, scale: 0.97 }} transition={spring}>
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a button */}
      <div onContextMenu={menu} className="group flex items-center gap-2 rounded-md px-2.5 py-1.5 hover:bg-tint/[0.04]">
        <Camera size={14} className="shrink-0 text-fg-subtle" />
        <span className="min-w-0 flex-1">
          <span className="flex items-center gap-1.5">
            <span className="truncate text-[13px] text-fg">{x.name}</span>
            <NodeTag name={x.nodeName} />
          </span>
          <span className="block truncate text-2xs text-fg-subtle">
            {x.lost ? <span className="text-crashed">Lost with its node</span> : ago(x.createdAt)} · {bytes(x.sizeBytes)}
          </span>
        </span>
        <IconButton label={x.lost ? "Its node was removed, and the snapshot with it" : "New sandbox from it"} disabled={x.lost} size="icon-sm" icon={Play} onClick={onStart} className="opacity-0 group-hover:opacity-100 focus-visible:opacity-100" />
        <IconButton label="More" size="icon-sm" icon={MoreHorizontal} onClick={(e) => openContextMenu({ clientX: e.clientX, clientY: e.clientY, currentTarget: e.currentTarget }, entries())} />
      </div>
    </motion.li>
  );
}

function Detail({ s, now, tab, onTab, onGone }: { s: Sandbox; now: number; tab: SandboxTab; onTab(t: SandboxTab): void; onGone(): void }) {
  const c = can(s);
  const extend = parseMinutes(useSetting("ui.sandboxes.extend_minutes"));
  // The terminal stays mounted once opened, so switching tabs never drops the session.
  const [termSeen, setTermSeen] = useState(tab === "terminal");
  if (tab === "terminal" && !termSeen) setTermSeen(true);
  const extendEntries: MenuEntry[] = [
    { kind: "item", label: "Keep alive", icon: HeartPulse, disabled: c.extend, onSelect: () => void keepAliveSandbox(s).catch(() => {}) },
    { kind: "separator" },
    ...(extend.length
      ? extend.map((m): MenuEntry => ({ kind: "item", label: `Add ${minutesLabel(m)}`, icon: Clock, disabled: c.extend, onSelect: () => void addSandboxTime(s, m).catch(() => {}) }))
      : [{ kind: "label", label: "No choices in ui.sandboxes.extend_minutes" } as MenuEntry]),
    { kind: "separator" },
    { kind: "item", label: s.timer?.holdEndsAt ? "Release hold" : "Hold time", icon: Hand, disabled: c.extend, onSelect: () => void toggleHold(s).catch(() => {}) },
    foreverEntry(s),
  ];
  // On a node that was removed without stopping it (D350): nothing here can act on it any more.
  if (s.state === "lost")
    return (
      <EmptyState
        icon={Boxes}
        title={`${s.name} is lost`}
        body={s.message || LOST}
        action={
          <Button size="sm" variant="danger" icon={Trash2} onClick={() => deleteSandbox(s).then((gone) => gone && onGone(), () => {})}>
            Forget…
          </Button>
        }
      />
    );
  return (
    <>
      <header className="flex items-center gap-3 px-4 pt-3">
        <StateMark s={s} />
        <div className="min-w-0 flex-1">
          <h2 className="flex items-center gap-2 font-display text-[15px] font-semibold">
            <span className="truncate">{s.name}</span>
            <NodeTag name={s.nodeName} />
          </h2>
          <Truncated as="p" className="text-2xs text-fg-subtle">
            <span className={toneText[sandboxTone(s.state)]}>{stateLabel[s.state]}</span> · {s.message || `${s.cpu} vCPU · ${bytes(s.memoryBytes)} · ${s.network} network`} · <Countdown s={s} now={now} />
          </Truncated>
        </div>
        {canResumeFiles(s) && <IconButton label="Resume without its memory…" size="icon-sm" icon={FolderSync} onClick={() => resumeFiles(s).catch(() => {})} />}
        {s.state === "paused" ? (
          <Button size="sm" icon={Play} onClick={() => resumeSandbox(s).catch(() => {})}>
            Resume
          </Button>
        ) : (
          <Button size="sm" icon={Pause} disabled={!!c.pause} title={c.pause || "Save its memory and stop it; Resume continues where it was"} onClick={() => pauseSandbox(s).catch(() => {})}>
            Pause
          </Button>
        )}
        <Button size="sm" icon={Camera} disabled={!!c.snapshot} title={c.snapshot || "Save it as a snapshot new sandboxes can start from"} onClick={() => snapshotSandbox(s)}>
          Snapshot
        </Button>
        <DropdownMenu align="end" entries={extendEntries} trigger={<IconButton label={(!s.runForever && c.extend) || "Timeout: keep alive, add time, hold, run forever"} size="icon-sm" icon={s.runForever ? Forever : Clock} disabled={!s.runForever && !!c.extend} />} />
        <IconButton label="Connect via SSH" size="icon-sm" icon={KeyRound} onClick={() => openSandboxSsh(s.id, () => shareSandbox(s))} />
        <IconButton label={c.exec || "Share terminal"} size="icon-sm" icon={UserRoundPlus} disabled={!!c.exec} onClick={() => shareSandbox(s)} />
        <IconButton label="Delete" size="icon-sm" icon={Trash2} onClick={() => deleteSandbox(s).then((gone) => gone && onGone(), () => {})} />
      </header>
      <Tabs<SandboxTab>
        aria-label="Sandbox views"
        className="mx-4 mt-2"
        value={tab}
        onChange={onTab}
        items={[
          { value: "terminal", label: "Terminal", icon: SquareTerminal },
          { value: "run", label: "Run", icon: TerminalSquare },
          { value: "metrics", label: "Metrics", icon: ChartSpline },
          { value: "ports", label: "Ports", icon: Plug },
          { value: "info", label: "Info", icon: Info },
        ]}
      />
      <div className="relative min-h-0 flex-1">
        {termSeen && (
          <div className={cn("absolute inset-0", tab !== "terminal" && "invisible")}>
            {c.exec ? <Waiting s={s} /> : <SandboxTerminal id={s.id} name={s.name} popOut={{ projectId: s.projectId, envId: s.environmentId }} />}
          </div>
        )}
        {tab === "run" && <div className="absolute inset-0 k-rise">{c.exec ? <Waiting s={s} /> : <RunView s={s} />}</div>}
        {tab === "metrics" && (
          <div className="absolute inset-0 k-rise">
            <SandboxMetrics s={s} />
          </div>
        )}
        {tab === "ports" && (
          <div className="absolute inset-0 overflow-y-auto k-rise">
            <PortsView s={s} />
          </div>
        )}
        {tab === "info" && (
          <div className="absolute inset-0 overflow-y-auto k-rise">
            <InfoView s={s} now={now} />
          </div>
        )}
      </div>
    </>
  );
}

/** What the terminal or Run view shows while the sandbox cannot run commands. */
export function Waiting({ s }: { s: Sandbox }) {
  if (s.state === "creating")
    return (
      <div className="grid h-full place-items-center">
        <div className="flex flex-col items-center gap-3 text-center">
          <BootSpinner s={s} size={28} />
          <div className="text-[13px] text-fg-muted">Booting {s.name}…</div>
          <BootLine s={s} />
        </div>
      </div>
    );
  if (s.state === "paused" && canResumeFiles(s) && filesRemain(s.message))
    return (
      <EmptyState
        icon={Pause}
        title="Its memory cannot go on"
        body={s.message}
        action={
          <Button size="sm" variant="primary" icon={FolderSync} onClick={() => resumeFiles(s).catch(() => {})}>
            Resume without its memory…
          </Button>
        }
      />
    );
  if (s.state === "paused")
    return (
      <EmptyState
        icon={Pause}
        title="Paused"
        body="Its memory and files are saved and nothing runs. Resume brings it back exactly where it was."
        action={
          <Button size="sm" variant="primary" icon={Play} onClick={() => resumeSandbox(s).catch(() => {})}>
            Resume
          </Button>
        }
      />
    );
  if (busy(s.state))
    return (
      <div className="grid h-full place-items-center">
        <SpinnerClassic size={20} className="text-fg-muted" />
      </div>
    );
  const title = s.state === "failed" ? "It failed" : "It stopped";
  const parts = messageParts(s.message ?? "");
  if (!parts.some((p) => p.command)) return <Failed s={s} title={title} />;
  // A message with a command to run: read left to right, each command on its own line with a copy button.
  return (
    <div className="h-full overflow-y-auto">
      <div className="k-rise mx-auto flex min-h-full max-w-xl flex-col justify-center gap-2 px-6 py-6">
        <div className="font-display text-[15px] text-fg">{title}</div>
        {parts.map((p, i) =>
          p.command ? (
            <CommandLine key={i} command={p.text} />
          ) : (
            <p key={i} className="text-[13px] text-pretty text-fg-muted select-text">
              <SettingText text={p.text} />
            </p>
          ),
        )}
      </div>
    </div>
  );
}

/** A failure that quotes no fix of its own: the catalog's "How to fix" (D146) when it knows the error, else the message. */
function Failed({ s, title }: { s: Sandbox; title: string }) {
  const hint = useFixHint(s.message);
  if (!hint) return <EmptyState icon={Boxes} title={title} body={s.message || "Delete it and create another."} />;
  return (
    <div className="h-full overflow-y-auto">
      <div className="mx-auto flex min-h-full max-w-xl flex-col justify-center gap-3 px-6 py-6">
        <div className="k-rise font-display text-[15px] text-fg">{title}</div>
        <FixCard hint={hint} raw={s.message ?? ""} at={{ node: s.node ?? "server" }} name={s.nodeName} />
      </div>
    </div>
  );
}

/** Time left with why it stands still, and the timeout actions (D151); every line keeps its height. */
function TimePanel({ s, now }: { s: Sandbox; now: number }) {
  const c = can(s);
  const add = parseMinutes(useSetting("ui.sandboxes.extend_minutes"))[0];
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const left = sandboxLeft(s, now);
  const split = timeSplit(s, now);
  const held = s.timer?.holdEndsAt != null;
  const off = useSandboxDefaults(s.environmentId, true).data?.runForever === false && !s.runForever ? "sandbox.run_forever is off here. An admin can turn it on in Settings." : "";
  const never = c.forever || off;
  const id = useId();
  const status = s.runForever ? left.why! : c.extend ? "It no longer runs" : (left.why ?? "Counting down");
  return (
    <section aria-label="Time left" className="flex flex-col gap-2 rounded-md bg-surface-2 p-3">
      <div className="flex items-baseline justify-between gap-3">
        <span className="relative h-4 min-w-0 flex-1 overflow-hidden text-xs leading-4 text-fg-muted">
          <AnimatePresence initial={false}>
            <motion.span
              key={status}
              className="absolute inset-0 truncate"
              initial={{ opacity: 0, y: reduce ? 0 : 8 }}
              animate={{ opacity: 1, y: 0 }}
              exit={{ opacity: 0, y: reduce ? 0 : -8 }}
              transition={spring}
            >
              {status}
            </motion.span>
          </AnimatePresence>
        </span>
        <span className={cn("font-mono text-[15px] leading-5 tabular-nums transition-colors duration-[calc(300ms*var(--k-dur,1))]", left.why ? "text-fg-muted" : "text-fg")}>{left.text}</span>
      </div>
      <p className="h-4 truncate text-2xs leading-4 text-fg-subtle tabular-nums">
        {split && !s.runForever ? `Base ${spanText(split.baseMs)} of ${spanText(s.timer?.baseMs ?? 0)} · added ${spanText(split.extraMs)}, used first` : ""}
      </p>
      <div className="flex flex-wrap gap-2">
        <Button size="sm" icon={HeartPulse} disabled={!!c.extend} title={c.extend || "Refill its base time; added time stays"} onClick={() => keepAliveSandbox(s).catch(() => {})}>
          Keep alive
        </Button>
        {add !== undefined && (
          <Button size="sm" icon={Clock} disabled={!!c.extend} title={c.extend || "Added time runs down before the base and is never refilled"} onClick={() => addSandboxTime(s, add).catch(() => {})}>
            Add {minutesLabel(add)}
          </Button>
        )}
        <Button
          size="sm"
          icon={Hand}
          disabled={!!c.extend}
          title={c.extend || (held ? "Let its time run down again" : "Stop its time running down while you are away")}
          onClick={() => toggleHold(s).catch(() => {})}
        >
          {held ? "Release hold" : "Hold"}
        </Button>
        <label htmlFor={id} title={never || "No timeout pauses or deletes it"} className="ml-auto flex h-7 items-center gap-2 text-xs text-fg-muted">
          Run forever
          <Switch id={id} checked={s.runForever} disabled={!!never} onCheckedChange={(on) => setForever(s, on).catch(() => {})} aria-label="Run forever" />
        </label>
      </div>
    </section>
  );
}

function InfoView({ s, now }: { s: Sandbox; now: number }) {
  const pulled = s.bootMs && s.pullMs ? `plus ${bootTime(s.pullMs)} pulling the image` : undefined;
  const first = !!s.startedFrom && !!s.bootMs && s.startMs === s.bootMs; // its last start is its boot: one line says both
  // [label, value, a quieter note after the value]
  const rows: [string, string, string?][] = [
    ["ID", s.id],
    ["Image", s.image],
    ...(s.nodeName ? ([["Node", s.nodeName]] as [string, string][]) : []),
    ["Backend", s.backend],
    ["Resources", `${s.cpu} vCPU · ${bytes(s.memoryBytes)}`],
    ["Network", s.network],
    ["Checkpoints", s.canCheckpoint ? "Pause, resume and snapshot" : "Not on this backend (use c/gvisor or c/microvm)"],
    ["Created", `${new Date(s.createdAt).toLocaleString()}${s.createdBy ? ` by ${s.createdBy}` : ""}`],
    ["Times out", s.runForever ? "Never" : sandboxLeft(s, now).why ? "Not while its time stands still" : new Date(s.timeoutAt).toLocaleString()],
    // Not counting the image pull; absent while it starts, after a failed start, and on sandboxes older than the measurement.
    ...(first
      ? []
      : ([["Booted in", s.bootMs ? bootTime(s.bootMs) : s.state === "creating" ? "Still starting" : s.state === "failed" ? "It did not start" : "Not measured", pulled]] as [string, string, string?][])),
    // Its last start or resume; only backends with warm starts say.
    ...(s.startedFrom
      ? ([["Started", startWords({ ...s, startNote: undefined }).replace(/^Started (.)/, (_, c: string) => c.toUpperCase()) + (s.startNote && !(first && pulled) ? "," : ""), [first && pulled, s.startNote && coldNote(s.startNote)].filter(Boolean).join(", ")]] as [string, string, string?][])
      : []),
    ...(s.fromSnapshot ? ([["From snapshot", s.fromSnapshot]] as [string, string][]) : []),
    ...Object.entries(s.metadata ?? {}).map(([k, v]): [string, string] => [k, v]),
  ];
  const curl = `curl -X POST "$KILD_URL/v1/sandboxes/${s.id}/exec" \\\n  -H "Authorization: Bearer $KILD_TOKEN" \\\n  -d '{"command":"echo","args":["hi"]}'`;
  return (
    <div className="flex flex-col gap-4 p-4">
      <TimePanel s={s} now={now} />
      <dl className="grid grid-cols-[8rem_1fr] gap-x-4 gap-y-1.5 text-[13px]">
        {rows.map(([k, v, note]) => (
          <div key={k} className="contents">
            <dt className="text-fg-subtle">{k}</dt>
            <dd className={cn("min-w-0 font-mono text-xs leading-5 text-fg tabular-nums", note ? "text-pretty break-words" : "truncate")} title={note ? undefined : v}>
              {v}
              {note && <span className="text-fg-subtle"> {note}</span>}
            </dd>
          </div>
        ))}
      </dl>
      <div className="flex flex-col gap-1.5">
        <div className="flex items-center justify-between">
          <h3 className="text-xs font-medium text-fg-muted">From code</h3>
          <IconButton label="Copy" size="icon-sm" icon={Copy} onClick={() => copy(curl, "Command")} />
        </div>
        <pre className="overflow-x-auto rounded-md bg-surface-2 p-3 font-mono text-2xs leading-4 text-fg-muted">{curl}</pre>
        <p className="text-2xs text-fg-subtle">Typed clients for TypeScript and Python are in sdk/clients.</p>
      </div>
    </div>
  );
}

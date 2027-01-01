// Pieces shared by the node cards, the detail sheet and the join sheet.
import { MoreHorizontal } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import type { ReactNode } from "react";
import { Bar } from "@/insight/Bar";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { CommandLine, FixLine } from "@/screens/doctor-parts";
import { SettingLink, SettingText } from "@/settings/SettingLink";
import { IconButton } from "@/ui/button";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { SpinnerClassic } from "@/ui/spinners";
import { toneText } from "@/ui/status";
import { Tip } from "@/ui/tooltip";
import type { Listener, Node } from "./api";
import { clock, describe, dims, dimText, memoryDim, sentence, type Fix } from "./logic";

export { sentence };

/** The state dot: a change of state springs in, in a fixed slot, so nothing beside it moves. */
export function StateDot({ tone }: { tone: ReturnType<typeof describe>["tone"] }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <span aria-hidden className={cn("on-cap relative grid size-3 shrink-0 place-items-center", toneText[tone])}>
      <AnimatePresence initial={false} mode="popLayout">
        <motion.span
          key={tone}
          initial={{ opacity: 0, scale: reduce ? 1 : 0.3 }}
          animate={{ opacity: 1, scale: 1 }}
          exit={{ opacity: 0, scale: reduce ? 1 : 0.3 }}
          transition={spring}
          className="grid place-items-center"
        >
          {tone === "building" ? <SpinnerClassic size={12} /> : <span className="size-2 rounded-full bg-current" />}
        </motion.span>
      </AnimatePresence>
    </span>
  );
}

/** The dot and its word: colour never says it alone. */
export function StateWord({ n, now, className }: { n: Node; now: number; className?: string }) {
  const s = describe(n, now);
  return (
    <span className={cn("inline-flex min-w-0 items-baseline gap-1.5 text-xs leading-4", className)}>
      <StateDot tone={s.tone} />
      <span className={cn("tabular truncate font-medium", toneText[s.tone])}>{s.word}</span>
    </span>
  );
}

/** Processor, memory and disk as the machine last said. Three rows of a fixed height, also before it said anything. */
export function UsageBars({ n }: { n: Node }) {
  const d = dims(n.usage);
  const u = n.usage;
  const tip = (what: string) => (n.usage ? (n.stale ? `${what}, from its last answer` : what) : "It has not sent its numbers yet");
  return (
    <div className={cn("flex flex-col gap-2 transition-opacity duration-[calc(240ms*var(--k-dur,1))]", n.stale && "opacity-55")}>
      <Bar label="Processor" kind="cpu" d={d.cpu} text={dimText("cpu", d.cpu)} tip={tip("Load over the last minute, against its cores")} />
      <MemoryBars total={u?.memoryTotal ?? 0} available={u?.memoryAvailable ?? 0} swapTotal={u?.swapTotal} swapFree={u?.swapFree} tip={tip("Memory in use on the whole machine")} swapTip={u?.swapTotal ? tip("Swap in use: memory that was moved to the disk") : undefined} />
      <Bar label="Disk" kind="disk" d={d.disk} text={dimText("disk", d.disk)} tip={tip("Disk in use where Kild keeps its data")} />
    </div>
  );
}

/** A machine's memory, with a thin bar for its swap under it: there also without any, so nothing moves when some is added. */
export function MemoryBars({ total, available, swapTotal = 0, swapFree = 0, tip = "Memory in use on the whole machine", swapTip }: { total: number; available: number; swapTotal?: number; swapFree?: number; tip?: string; swapTip?: string }) {
  const spring = useSpring("gentle");
  const d = memoryDim(total, available);
  const swap = memoryDim(swapTotal, swapFree);
  return (
    <div className="flex flex-col gap-1">
      <Bar label="Memory" kind="memory" d={d} text={dimText("memory", d) + (swap.known ? ` · swap ${dimText("memory", swap)}` : "")} tip={tip} />
      <Tip content={swapTip ?? (swap.known ? "Swap in use: memory that was moved to the disk" : total ? "No swap here. Its menu has Manage swap, which says how to add some" : "It has not sent its numbers yet")}>
        {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- drawn like the bars around it, which a <meter> cannot be */}
        <div role="meter" aria-label="Swap" aria-valuenow={Math.round(swap.usedPct)} aria-valuemin={0} aria-valuemax={100} aria-valuetext={swap.known ? dimText("memory", swap) : "none"} className="relative h-1 overflow-hidden rounded-full bg-tint/[0.06]">
          <motion.span className="absolute inset-y-0 left-0 rounded-full bg-accent/60" initial={false} animate={{ width: `${swap.usedPct}%` }} transition={spring} />
        </div>
      </Tip>
    </div>
  );
}

/** Why the numbers may be old. Empty while the machine answers. */
export const asOf = (n: Node, now: number) => (n.stale && n.lastSeen ? `as of ${clock(n.lastSeen, now)}` : "");

export function MoreButton({ n, entries }: { n: Pick<Node, "name">; entries: MenuEntry[] }) {
  return <DropdownMenu align="end" entries={entries} trigger={<IconButton label={`More for ${n.name}`} size="icon-sm" icon={MoreHorizontal} />} />;
}

/** A failed check: what it is, what was found, and the fix with its exact command. */
export function CheckFix({ check }: { check: Fix }) {
  return (
    <div className="flex flex-col gap-1">
      {(check.name || check.detail) && (
        <p className="text-xs text-pretty text-fg-muted select-text">
          {check.name && <span className="font-medium text-fg">{check.name}</span>}
          {check.name && check.detail && ": "}
          {check.detail}
        </p>
      )}
      <FixLine fix={check.fix} command={check.command} />
      {check.rule && <CommandLine command={check.rule} what="rule" />}
    </div>
  );
}

export function Notice({ tone, role, children }: { tone: "danger" | "warning"; role?: "alert"; children: ReactNode }) {
  const spring = useSpring("bouncy");
  return (
    <motion.div
      role={role}
      initial={{ opacity: 0, scale: 0.98 }}
      animate={{ opacity: 1, scale: 1 }}
      exit={{ opacity: 0, scale: 0.98 }}
      transition={spring}
      className={cn("rounded-md px-3 py-2 text-xs text-pretty text-fg select-text", tone === "danger" ? "bg-danger/[0.08]" : "bg-warning/10")}
    >
      {children}
    </motion.div>
  );
}

/** What stops other machines from reaching this server, with the setting that fixes it. */
export function ListenerNotice({ l }: { l: Listener }) {
  return (
    <>
      {l.error && (
        <Notice tone="danger" role="alert">
          <span className="font-medium">Nodes cannot connect now.</span> <SettingText text={sentence(l.error)} /> The address it opens is <SettingLink k="cluster.listen" />, or <SettingLink k="cluster.listen.default" /> while that is empty.
        </Notice>
      )}
      {l.warning && (
        <Notice tone="warning">
          <SettingText text={sentence(l.warning)} />
        </Notice>
      )}
    </>
  );
}

/** Which machine something is on, beside its name in lists. Nothing where the server gave no name: one machine looks as it always did. */
export function NodeTag({ name, className }: { name?: string; className?: string }) {
  if (!name) return null;
  return (
    <span title={`On node ${name}`} className={cn("inline-block max-w-32 shrink-0 truncate rounded-full bg-tint/[0.07] px-1.5 align-middle font-sans text-[10px] leading-4 font-medium text-fg-muted", className)}>
      <span className="sr-only">On node </span>
      {name}
    </span>
  );
}

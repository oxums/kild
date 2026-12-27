// Shared pieces of the DNS UI: a compact record list (each row copyable and
// with its context menu), the three live steps with drawn checkmarks, and the
// warning box. Records are a grid with fixed columns, so values arriving or a
// row's buttons showing never move the others.
import { CircleDashed, Clock3, Copy, FileCode2, TriangleAlert } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type ReactNode } from "react";
import type { DnsRec } from "@/gen/api/types.gen";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { copy } from "@/panel/ops";
import { SettingText } from "@/settings/SettingLink";
import { useContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { Tip } from "@/ui/tooltip";
import { absName, isMarker, type Step, zoneLine } from "./logic";

/** The copy actions of one record, for every record context menu. */
export function recordMenu(r: DnsRec, zone?: string): MenuEntry[] {
  return [
    { kind: "item", label: "Copy name", icon: Copy, onSelect: () => void copy(absName(r.name, zone), "name") },
    { kind: "item", label: "Copy value", icon: Copy, onSelect: () => void copy(r.data, "value") },
    { kind: "item", label: "Copy as zone-file line", icon: FileCode2, onSelect: () => void copy(zoneLine(r, zone), "zone-file line") },
  ];
}

const ttlCell = "@max-[22rem]:hidden";

/** Records as a compact table: type, name, value, TTL, copy. `zone` set: names are relative to it (shown as written, full name on hover). Fixed columns, so nothing moves as values arrive. A narrow panel leaves out the TTL: the value is what people type at their provider. */
export function RecordList({ records, zone, badge, className }: { records: DnsRec[]; zone?: string; badge?: (r: DnsRec) => ReactNode; className?: string }) {
  return (
    <div className="@container">
      <table className={cn("w-full table-fixed rounded-xs bg-bg/60 text-2xs", className)}>
        <colgroup>
          <col className="w-14" />
          <col className="w-[38%]" />
          <col />
          <col className={cn("w-12", ttlCell)} />
          <col className="w-8" />
        </colgroup>
        <thead className="text-left text-fg-subtle">
          <tr>
            <th className="px-2 pt-1 font-normal">Type</th>
            <th className="pr-2 pt-1 font-normal">Name</th>
            <th className="pr-2 pt-1 font-normal">Value</th>
            <th className={cn("pr-1 pt-1 text-right font-normal", ttlCell)}>TTL</th>
            <th className="pt-1 font-normal">
              <span className="sr-only">Copy</span>
            </th>
          </tr>
        </thead>
        <tbody>
          {records.map((r, i) => (
            <RecordRow key={`${r.type}:${r.name}:${r.data}:${i}`} r={r} zone={zone} badge={badge?.(r)} />
          ))}
        </tbody>
      </table>
    </div>
  );
}

function RecordRow({ r, zone, badge }: { r: DnsRec; zone?: string; badge?: ReactNode }) {
  const menu = useContextMenu(() => recordMenu(r, zone));
  const full = absName(r.name, zone);
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- right-click shortcut only: the copy button and the visible text are the keyboard path
    <tr onContextMenu={menu} className="group/rec">
      <td className="h-6 px-2 font-mono text-fg">{r.type}</td>
      <td className="pr-2">
        <span className="flex min-w-0 items-center gap-1">
          <Tip content={full}>
            <span className="truncate font-mono text-fg-muted">{r.name}</span>
          </Tip>
          {isMarker(r) && (
            <Tip content="Kild's ownership marker: it says Kild made this domain's records, so Kild may change and delete them. Leave it in place.">
              <span className="shrink-0 rounded-full bg-accent/12 px-1.5 text-[10px] leading-4 text-accent">owner</span>
            </Tip>
          )}
          {badge}
        </span>
      </td>
      {/* oxlint-disable-next-line jsx-a11y/control-has-associated-label -- the value is the text inside */}
      <td className="pr-2">
        <Tip content={r.data}>
          <span className="block truncate font-mono text-fg-muted">{r.data}</span>
        </Tip>
      </td>
      <td className={cn("pr-1 text-right text-fg-subtle tabular", ttlCell)}>{r.ttl ? `${r.ttl}s` : "auto"}</td>
      {/* oxlint-disable-next-line jsx-a11y/control-has-associated-label -- the copy button inside carries its label */}
      <td className="opacity-60 transition-opacity duration-150 group-hover/rec:opacity-100">
        <CopyButton text={r.data} what="record value" />
      </td>
    </tr>
  );
}

/** A check drawn in when its step is done (stroke, then the tick), springing in; a clock while waited on, a dashed ring before. */
export function StepMark({ step }: { step: Pick<Step, "done" | "active"> }) {
  const bouncy = useSpring("bouncy");
  const reduce = useReduce();
  const key = step.done ? "done" : step.active ? "wait" : "todo";
  return (
    <span className="relative grid size-4 shrink-0 place-items-center">
      <AnimatePresence initial={false} mode="popLayout">
        <motion.span
          key={key}
          className={cn("grid place-items-center", step.done ? "text-live" : step.active ? "text-warning" : "text-fg-subtle")}
          initial={{ scale: reduce ? 1 : 0.5, opacity: 0 }}
          animate={{ scale: 1, opacity: 1 }}
          exit={{ scale: reduce ? 1 : 0.5, opacity: 0 }}
          transition={bouncy}
        >
          {step.done ? (
            <svg width={14} height={14} viewBox="0 0 16 16" fill="none" aria-hidden>
              <motion.circle cx={8} cy={8} r={6.5} stroke="currentColor" strokeWidth={1.6} initial={{ pathLength: reduce ? 1 : 0 }} animate={{ pathLength: 1 }} transition={{ duration: 0.28, ease: [0.23, 1, 0.32, 1] }} />
              <motion.path
                d="M5.2 8.3 7.2 10.2 10.9 6"
                stroke="currentColor"
                strokeWidth={1.8}
                strokeLinecap="round"
                strokeLinejoin="round"
                initial={{ pathLength: reduce ? 1 : 0 }}
                animate={{ pathLength: 1 }}
                transition={{ duration: 0.22, delay: reduce ? 0 : 0.18, ease: [0.23, 1, 0.32, 1] }}
              />
            </svg>
          ) : step.active ? (
            <Clock3 size={13} aria-hidden />
          ) : (
            <CircleDashed size={13} aria-hidden />
          )}
        </motion.span>
      </AnimatePresence>
    </span>
  );
}

/** The three steps, one line each; the open one says what it waits for. */
export function Steps({ steps }: { steps: Step[] }) {
  return (
    <ol className="flex flex-col gap-0.5" aria-label="DNS setup steps">
      {steps.map((s) => (
        <li key={s.key} className="flex min-h-5 items-start gap-1.5 text-2xs" aria-current={s.active ? "step" : undefined}>
          <span className="mt-0.5">
            <StepMark step={s} />
          </span>
          <span className="min-w-0">
            <span className={cn("transition-colors duration-200", s.done ? "text-fg" : s.active ? "text-fg-muted" : "text-fg-subtle")}>{s.label}</span>
            {s.note && <span className="block text-pretty text-fg-subtle">{s.note}</span>}
            <span className="sr-only">{s.done ? ", done" : s.active ? ", in progress" : ", to do"}</span>
          </span>
        </li>
      ))}
    </ol>
  );
}

/** A compact warning: what happened, why and the fix (setting keys in it become links), then its actions. */
export function Warning({ text, tone = "warning", children }: { text: string; tone?: "warning" | "danger"; children?: ReactNode }) {
  return (
    <div role="alert" className={cn("k-rise flex flex-col gap-1.5 rounded-xs px-2 py-1.5 text-2xs", tone === "danger" ? "bg-danger/10 text-danger" : "bg-warning/10 text-warning")}>
      <span className="flex items-start gap-1.5">
        <TriangleAlert size={12} className="mt-px shrink-0" aria-hidden />
        <span className="min-w-0 text-pretty text-fg-muted">
          <SettingText text={text} />
        </span>
      </span>
      {children && <span className="flex flex-wrap gap-1 pl-[18px]">{children}</span>}
    </div>
  );
}

/** Springs its height to its content as states change (nothing, a line, the steps), so the rows under it glide instead of jumping. */
export function AutoHeight({ children, className }: { children: ReactNode; className?: string }) {
  const inner = useRef<HTMLDivElement>(null);
  const [h, setH] = useState<number | "auto">(0);
  const spring = useSpring("snappy");
  useEffect(() => {
    const el = inner.current;
    if (!el) return;
    const ro = new ResizeObserver(() => setH(el.offsetHeight));
    ro.observe(el);
    return () => ro.disconnect();
  }, []);
  return (
    <motion.div initial={false} animate={{ height: h }} transition={spring} className="overflow-hidden">
      <div ref={inner} className={className}>
        {children}
      </div>
    </motion.div>
  );
}

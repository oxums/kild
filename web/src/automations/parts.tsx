// Small pieces of the automations page: the last runs as dots, the month's
// budget as a meter, a run's state in a glyph and a word, and what is missing
// before anything can run.
import { Ban, CircleCheck, CircleDashed, CircleX, Clock, Globe, Hand, MinusCircle, MoreHorizontal, TriangleAlert, type LucideIcon } from "lucide-react";
import { useQuery } from "@tanstack/react-query";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { sessionQuery } from "@/api/queries";
import { router } from "@/app/router";
import { DocsLink } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { SettingText } from "@/settings/SettingLink";
import { Button, IconButton } from "@/ui/button";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { rovingKeys } from "@/ui/roving";
import { SpinnerClassic } from "@/ui/spinners";
import { Tip } from "@/ui/tooltip";
import type { Automation, AutomationProblem } from "./api";
import { RUN_LABEL, type Shown, shown, spent } from "./logic";
import { turnOnHere } from "./ops";

const GUIDE = "../site/src/content/docs/guides/automations.mdx";
/** What each message means and how to fix it. */
export const HELP = `${GUIDE}#troubleshooting`;
export const GuideLink = () => <DocsLink href={GUIDE}>Guide</DocsLink>;

/** How many fit the strip (w-40, each dot w-2), which is as wide in every row. automations.recent decides how many come. */
const DOTS = 20;
/** Each state has a shape of its own, so colour is never the only sign. */
const DOT: Record<Shown, string> = {
  asks: "size-[7px] rotate-45 rounded-[1px] shadow-[inset_0_0_0_1.5px_var(--color-staged)] motion-safe:animate-pulse",
  done: "size-[7px] rounded-full bg-live",
  failed: "h-3.5 w-[5px] rounded-[2px] bg-crashed",
  held: "size-[7px] rotate-45 rounded-[1px] bg-staged",
  nothing: "size-[7px] rounded-full shadow-[inset_0_0_0_1.5px_var(--color-fg-subtle)]",
  cancelled: "h-[2px] w-[7px] rounded-full bg-old",
  skipped: "h-[2px] w-[7px] rounded-full bg-old",
  waiting: "size-[5px] rounded-full shadow-[inset_0_0_0_1px_var(--color-queued)]",
  running: "size-[7px] rounded-full bg-building motion-safe:animate-pulse",
};

/** The last runs, newest on the right. Each opens its run; one tab stop, arrow keys move between them. */
export function RunDots({ a, now, onOpen }: { a: Automation; now: number; onOpen(run: string): void }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const dots = a.recent.slice(-DOTS);
  const [focused, setFocused] = useState("");
  const stop = dots.some((d) => d.id === focused) ? focused : dots.at(-1)?.id;
  return (
    <div
      className="flex h-5 w-40 items-center justify-end outline-none"
      role="toolbar"
      tabIndex={-1}
      aria-label="Last runs, oldest first"
      onKeyDown={(e) => {
        const strip = e.currentTarget;
        rovingKeys(e, dots.map((d) => ({ value: d.id })), stop!, (id) => strip.querySelector<HTMLElement>(`[data-run="${id}"]`)?.focus());
      }}
    >
      {!dots.length && <span className="text-2xs text-fg-faint">No runs yet</span>}
      <AnimatePresence initial={false} mode="popLayout">
        {dots.map((d) => {
          const label = `${RUN_LABEL[shown(d)]}, ${ago(d.at, now)}`;
          return (
            <motion.span key={d.id} layout={reduce ? false : "position"} initial={{ opacity: 0, scale: reduce ? 1 : 0 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0 }} transition={spring} className="flex">
              <Tip content={label}>
                <button
                  type="button"
                  aria-label={`Run: ${label}`}
                  data-run={d.id}
                  tabIndex={d.id === stop ? 0 : -1}
                  onFocus={() => setFocused(d.id)}
                  onClick={() => onOpen(d.id)}
                  className="grid h-5 w-2 place-items-center rounded-xs outline-none transition-[scale] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:scale-125 active:scale-95 k-ring"
                >
                  <span aria-hidden className={DOT[shown(d)]} />
                </button>
              </Tip>
            </motion.span>
          );
        })}
      </AnimatePresence>
    </div>
  );
}

/** This month's cost of the budget. */
export function BudgetMeter({ a, now, className }: { a: Automation; now: number; className?: string }) {
  const m = spent(a, now);
  const full = m.fill >= 1;
  const tip = full ? "The budget of this month is used up: nothing starts until the next one (UTC), or until you raise it." : `What its runs cost this month (UTC). At the budget it stops.`;
  return (
    <Tip content={tip}>
      <span className={cn("flex w-40 items-center gap-2", className)}>
        <span className="block h-1 min-w-0 flex-1 overflow-hidden rounded-full bg-surface-3">
          <span
            className={cn("block h-full origin-left rounded-full transition-[scale,background-color] duration-[calc(400ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.56,0.64,1)]", full ? "bg-warning" : "bg-fg-muted")}
            style={{ scale: `${m.fill} 1` }}
          />
        </span>
        <span className={cn("tabular shrink-0 text-2xs leading-4", full ? "text-warning" : "text-fg-subtle")}>{m.label}</span>
      </span>
    </Tip>
  );
}

const GLYPH: Record<Exclude<Shown, "running">, [LucideIcon, string]> = {
  asks: [Globe, "text-staged"],
  waiting: [Clock, "text-queued"],
  held: [Hand, "text-staged"],
  done: [CircleCheck, "text-live"],
  nothing: [CircleDashed, "text-fg-subtle"],
  failed: [CircleX, "text-crashed"],
  cancelled: [Ban, "text-old"],
  skipped: [MinusCircle, "text-old"],
};

export function RunGlyph({ state }: { state: Shown }) {
  if (state === "running") return <SpinnerClassic size={14} className="shrink-0 text-building" />;
  const [Icon, tone] = GLYPH[state];
  return <Icon size={14} aria-hidden className={cn("k-rise shrink-0", tone)} key={state} />;
}

export function MoreButton({ name, entries }: { name: string; entries: MenuEntry[] }) {
  return <DropdownMenu align="end" entries={entries} trigger={<IconButton label={`More for ${name}`} size="icon-sm" icon={MoreHorizontal} />} />;
}

/** Where a problem is fixed. "coding" covers the switch of coding tasks, a model provider and a source provider: its message names the page. */
function fixOf(p: AutomationProblem): { label: string; open(): void } {
  const page = /Settings → (Components|Coding)/.exec(p.message)?.[1];
  if (page === "Components") return { label: "Open components", open: () => void router.navigate({ to: "/components" }) };
  if (page === "Coding") return { label: "Open setting", open: () => void router.navigate({ to: "/settings", hash: "coding.enabled" }) };
  return { label: p.code === "price" ? "Set a price" : "Open AI settings", open: () => void router.navigate({ to: "/settings", search: { section: "AI" } }) };
}

/** What keeps automations from running here, each with its fix as a button. */
export function Problems({ problems, projectId }: { problems: AutomationProblem[]; projectId: string }) {
  const spring = useSpring("bouncy");
  const admin = useQuery(sessionQuery).data?.user.role !== "user";
  return (
    <AnimatePresence initial={false}>
      {problems.map((p) => (
        <motion.div
          key={p.code}
          // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a spring-animated block, which <output> is not
          role="status"
          initial={{ opacity: 0, scale: 0.98 }}
          animate={{ opacity: 1, scale: 1 }}
          exit={{ opacity: 0, scale: 0.98 }}
          transition={spring}
          className="flex items-start gap-2.5 rounded-md bg-warning/[0.08] p-2.5 shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-warning)_28%,transparent)]"
        >
          <TriangleAlert aria-hidden size={14} className="mt-0.5 shrink-0 text-warning" />
          <p className="min-w-0 flex-1 text-xs text-pretty text-fg-muted select-text">
            <SettingText text={p.message} scope={`project:${projectId}`} /> <DocsLink href={HELP}>Troubleshooting</DocsLink>
          </p>
          {p.code === "off" ? (
            <Button size="xs" disabled={!admin} title={admin ? undefined : "Only an instance admin can turn this on"} onClick={() => turnOnHere(projectId)}>
              Turn on for this project
            </Button>
          ) : (
            <Button size="xs" onClick={() => fixOf(p).open()}>
              {fixOf(p).label}
            </Button>
          )}
        </motion.div>
      ))}
    </AnimatePresence>
  );
}

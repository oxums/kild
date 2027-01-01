// Small pieces of the workflows page: a run's state as a glyph, the last runs
// as squares, a clock that counts down, and what stands in the way right now.
import { Ban, CircleCheck, CirclePause, CircleX, Clock, MinusCircle, Moon, Power, RotateCcw, Radio, TriangleAlert, type LucideIcon } from "lucide-react";
import { useQuery } from "@tanstack/react-query";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState, type ReactNode } from "react";
import { sessionQuery } from "@/api/queries";
import { DocsLink } from "@/forms/widgets/common";
import { Note } from "@/issues/parts";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { serverNow } from "@/live/client";
import { SettingText } from "@/settings/SettingLink";
import { Button } from "@/ui/button";
import { EmptyState } from "@/ui/empty-state";
import { rovingKeys } from "@/ui/roving";
import { SpinnerClassic } from "@/ui/spinners";
import { Tip } from "@/ui/tooltip";
import { STATUS_LABEL } from "./logic";
import type { FlowUi } from "./menus";
import * as ops from "./ops";
import type { RunStatus, WorkflowGlance, WorkflowStep, WorkflowsView } from "./types";

const GUIDE = "../site/src/content/docs/guides/workflows.mdx";
/** What a message means and how to fix it: its heading in the guide. */
export const HELP = { none: `${GUIDE}#no-workflows-found-in-the-running-version`, unreachable: `${GUIDE}#the-app-cannot-be-reached`, stopped: `${GUIDE}#a-run-stopped`, paused: `${GUIDE}#nothing-goes-on`, storage: `${GUIDE}#the-file-of-workflows` };
export const GuideLink = ({ children = "Guide", to = GUIDE }: { children?: string; to?: string }) => <DocsLink href={to}>{children}</DocsLink>;

/** The server's time, which is what runs go by, read again every `every` ms. */
export function useClock(every: number): number {
  const [now, setNow] = useState(serverNow);
  useEffect(() => {
    const t = setInterval(() => setNow(serverNow()), every);
    return () => clearInterval(t);
  }, [every]);
  return now;
}

const GLYPH: Record<Exclude<RunStatus, "running">, [LucideIcon, string]> = {
  waiting: [Clock, "text-queued"],
  paused: [CirclePause, "text-paused"],
  stopped: [TriangleAlert, "text-warning"],
  done: [CircleCheck, "text-live"],
  failed: [CircleX, "text-crashed"],
  cancelled: [Ban, "text-old"],
};

/** The state of a run. What works right now has the building spinner. */
export function StatusGlyph({ status, size = 14 }: { status: RunStatus; size?: number }) {
  if (status === "running") return <SpinnerClassic size={size} className="shrink-0 text-building" />;
  const [Icon, tone] = GLYPH[status];
  return <Icon key={status} size={size} aria-hidden className={cn("k-rise shrink-0", tone)} />;
}

/** The state of a step. over: its run has ended. */
export function StepGlyph({ s, over }: { s: WorkflowStep; over: boolean }) {
  if (s.busy) return <SpinnerClassic size={14} className="shrink-0 text-building" />;
  const [Icon, tone]: [LucideIcon, string] =
    s.state === "done"
      ? [CircleCheck, s.takenOver ? "text-fg-subtle" : "text-live"]
      : s.state === "failed"
        ? [CircleX, "text-crashed"]
        : s.state === "skipped" || over
          ? [MinusCircle, "text-old"]
          : s.kind === "sleep"
            ? [Moon, "text-queued"]
            : s.kind === "wait"
              ? [Radio, "text-queued"]
              : s.attempt
                ? [RotateCcw, "text-warning"]
                : [Clock, "text-queued"];
  return <Icon key={s.state} size={14} aria-hidden className={cn("k-rise shrink-0", tone)} />;
}

/** Each state has a shape of its own, so colour is never the only sign. */
const SQUARE: Record<RunStatus, string> = {
  done: "size-2 rounded-[2.5px] bg-live",
  failed: "h-3.5 w-2 rounded-[2.5px] bg-crashed",
  running: "size-2 rounded-[2.5px] bg-building motion-safe:animate-pulse",
  waiting: "size-2 rounded-[2.5px] shadow-[inset_0_0_0_1.5px_var(--color-queued)]",
  paused: "h-2 w-2 rounded-[1px] border-x-[3px] border-paused",
  stopped: "size-2 rotate-45 rounded-[1.5px] bg-warning",
  cancelled: "h-[2px] w-2 rounded-full bg-old",
};
/** How many fit the strip, which is as wide in every card. workflows.overview.runs decides how many come. */
const SQUARES = 14;

/** The last runs, the newest on the right. Each opens its run; one tab stop, arrow keys move between them. */
export function RunSquares({ last, now, onOpen }: { last: readonly WorkflowGlance[]; now: number; onOpen(run: string): void }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const list = last.slice(0, SQUARES).reverse();
  const [focused, setFocused] = useState("");
  const stop = list.some((d) => d.id === focused) ? focused : list.at(-1)?.id;
  return (
    <div
      // On a phone the newest eight, or they would stand on the counts.
      className="flex h-6 w-[154px] shrink-0 items-center justify-end outline-none @max-lg:w-[88px] @max-lg:[&>*:nth-last-child(n+9)]:hidden"
      role="toolbar"
      tabIndex={-1}
      aria-label="Last runs, oldest first"
      onKeyDown={(e) => {
        const strip = e.currentTarget;
        rovingKeys(e, list.map((d) => ({ value: d.id })), stop!, (id) => strip.querySelector<HTMLElement>(`[data-run="${id}"]`)?.focus());
      }}
    >
      {!list.length && <span className="text-2xs text-fg-faint">No runs yet</span>}
      <AnimatePresence initial={false} mode="popLayout">
        {list.map((d) => {
          const status = d.status as RunStatus;
          const label = `${STATUS_LABEL[status]}, ${ago(d.createdAt, now)}`;
          return (
            <motion.span key={d.id} layout={reduce ? false : "position"} initial={{ opacity: 0, scale: reduce ? 1 : 0 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0 }} transition={spring} className="flex">
              <Tip content={label}>
                <button
                  type="button"
                  aria-label={`Run: ${label}`}
                  data-run={d.id}
                  tabIndex={d.id === stop ? 0 : -1}
                  onFocus={() => setFocused(d.id)}
                  onClick={(e) => {
                    e.stopPropagation();
                    onOpen(d.id);
                  }}
                  className="grid h-6 w-[11px] place-items-center rounded-xs outline-none transition-[scale] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:scale-125 active:scale-95 k-ring"
                >
                  <span aria-hidden className={SQUARE[status]} />
                </button>
              </Tip>
            </motion.span>
          );
        })}
      </AnimatePresence>
    </div>
  );
}

/** Whoever may turn on workflows for the server does it here; the others learn whom to ask. */
function useSwitch(projectId: string) {
  const admin = (useQuery(sessionQuery).data?.user.role ?? "user") !== "user";
  return admin ? (
    <Button size="sm" icon={Power} onClick={() => ops.turnOnHere(projectId)}>
      Turn on
    </Button>
  ) : undefined;
}
const OFF = "workflows.enabled turned them off for this server. Runs wait until they are on again.";
const ASK = " Ask an instance admin to turn it on.";

export function OffState({ projectId }: { projectId: string }) {
  const button = useSwitch(projectId);
  return <EmptyState icon={Power} title="Workflows are off" body={<SettingText text={OFF + (button ? "" : ASK)} />} action={button} />;
}

/** A card that comes and goes with a spring, above what it is about. */
const Comes = ({ children }: { children: ReactNode }) => {
  const spring = useSpring("bouncy");
  return (
    <motion.div initial={{ opacity: 0, scale: 0.98 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.98 }} transition={spring}>
      {children}
    </motion.div>
  );
};

/** What keeps runs from going on right now, each with its fix. They stand below the list, so none of them moves a row. */
export function Notices({ v, env, service, ui, off, stale }: { /** Why it is not read any more. */ stale?: ReactNode; v: WorkflowsView; env?: string; service?: string; ui: FlowUi; off: boolean }) {
  const button = useSwitch(ui.projectId);
  const here = (x: { environmentId: string; serviceId?: string }) => (!env || x.environmentId === env) && (!service || !x.serviceId || x.serviceId === service);
  const scope = `project:${ui.projectId}`;
  return (
    <AnimatePresence initial={false}>
      {stale && (
        <Comes key="stale">
          <Note tone="warn">{stale}</Note>
        </Comes>
      )}
      {off && (
        <Comes key="off">
          <Note tone="warn" action={button}>
            <span className="font-medium text-fg">Workflows are off.</span> <SettingText text={OFF + (button ? "" : ASK)} scope={scope} />
          </Note>
        </Comes>
      )}
      {v.paused.filter(here).map((p) => (
        <Comes key={`p${p.environmentId}`}>
          <Note
            tone="warn"
            action={
              <Button size="xs" disabled={!!ui.no(p.environmentId)} title={ui.no(p.environmentId) || undefined} onClick={() => ops.goOn(ui.projectId, p, ui.envName(p.environmentId))}>
                Continue
              </Button>
            }
          >
            <span className="font-medium text-fg">{ui.envName(p.environmentId)} is paused.</span> <SettingText text={p.reason.slice(0, 1).toUpperCase() + p.reason.slice(1)} scope={scope} />
          </Note>
        </Comes>
      ))}
      {v.problems.filter(here).map((p) => (
        <Comes key={`e${p.environmentId}`}>
          <Note tone="warn">
            <span className="font-medium text-fg">{ui.envName(p.environmentId)}:</span> <SettingText text={p.problem} scope={scope} /> <GuideLink to={HELP.storage}>What to do</GuideLink>
          </Note>
        </Comes>
      ))}
      {v.apps.filter(here).map((a) => {
        const text = a.unreachable ?? a.problem;
        return (
          text && (
            <Comes key={`a${a.serviceId}`}>
              <Note
                tone="warn"
                action={
                  <Button size="xs" disabled={!!ui.no(a.environmentId)} title={ui.no(a.environmentId) || undefined} onClick={() => ops.refresh(ui.projectId, a)}>
                    Ask again
                  </Button>
                }
              >
                <span className="font-medium text-fg">{a.unreachable ? `${a.serviceName} cannot be reached.` : `No workflows found in the running version of ${a.serviceName}.`}</span> <SettingText text={text} scope={scope} />{" "}
                <GuideLink to={a.unreachable ? HELP.unreachable : HELP.none}>What to do</GuideLink>
              </Note>
            </Comes>
          )
        );
      })}
    </AnimatePresence>
  );
}

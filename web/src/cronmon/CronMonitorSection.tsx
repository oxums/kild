// Monitoring of a cron service, at the top of its Cron tab: is the job healthy
// (missed, late, failed, ran too long, unusually long), when the next run is due,
// and a strip of recent runs. One click sets it up. Patterns: Healthchecks.io's
// check card (status, last ping, grace) and run log; Cronitor's per-run
// assertions; a GitHub-Actions-style run strip (newest right).
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate, useParams } from "@tanstack/react-router";
import {
  BellRing,
  CircleCheck,
  CirclePause,
  Clock3,
  Copy,
  ExternalLink,
  Hourglass,
  Pause,
  Play,
  Radar,
  ShieldAlert,
  Trash2,
} from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef } from "react";
import type { Resource } from "@/api/types";
import { mentionItem, monitorMention } from "@/assistant/mention-menu";
import type { Event } from "@/gen/kild/live/v1/live_pb";
import { cn } from "@/lib/cn";
import { duration } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { deleteMonitor, saveMonitor, setEnabled } from "@/monitors/queries";
import { until } from "@/panel/cron/logic";
import { copy, errorText } from "@/panel/ops";
import { useNow } from "@/traces/parts";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Skeleton } from "@/ui/skeleton";
import { SettingText } from "@/settings/SettingLink";
import {
  cronmonApi,
  PROBLEM_HINT,
  PROBLEM_LABEL,
  type CronMonitorView,
  type CronRunProblem,
} from "./api";

type State = CronMonitorView["status"]["state"];
type Run = NonNullable<CronMonitorView["runs"]>[number];

const STATE: Record<
  State,
  { icon: typeof BellRing; cls: string; label: string }
> = {
  new: {
    icon: Hourglass,
    cls: "bg-tint/[0.06] text-fg-muted",
    label: "Waiting for the first run",
  },
  up: { icon: CircleCheck, cls: "bg-live/12 text-live", label: "Healthy" },
  running: {
    icon: Radar,
    cls: "bg-building/12 text-building",
    label: "Running",
  },
  late: { icon: Clock3, cls: "bg-warning/14 text-warning", label: "Late" },
  down: { icon: BellRing, cls: "bg-danger/14 text-danger", label: "Down" },
};

export const cronmonKey = (resourceId: string) =>
  ["cronmon", resourceId] as const;

/** Refetches on what changes a cron monitor: its runs, pings, state and edits. */
function useCronmonLive(
  projectId: string | undefined,
  envId: string,
  resourceId: string,
) {
  const qc = useQueryClient();
  const refresh = (ev: Event) => {
    if (
      ev.kind === "cron.run" ||
      ev.kind === "cronmon.ping" ||
      ev.kind.startsWith("monitor.")
    )
      void qc.invalidateQueries({ queryKey: cronmonKey(resourceId) });
  };
  useTopic(projectId ? `project.${projectId}` : null, refresh);
  useTopic(envId ? `env.${envId}` : null, refresh);
  const status = useLiveStatus();
  const was = useRef(status);
  useEffect(() => {
    if (status === "open" && was.current !== "open")
      void qc.invalidateQueries({ queryKey: cronmonKey(resourceId) });
    was.current = status;
  }, [qc, status, resourceId]);
}

export function CronMonitorSection({
  envId,
  resource,
}: {
  envId: string;
  resource: Resource;
}) {
  const qc = useQueryClient();
  const projectId = (useParams({ strict: false }) as { projectId?: string })
    .projectId;
  const { data, isPending, error, refetch } = useQuery({
    queryKey: cronmonKey(resource.id),
    queryFn: () => cronmonApi.forResource(resource.id),
  });
  useCronmonLive(projectId, envId, resource.id);

  const create = async () => {
    if (!projectId) return;
    await saveMonitor(qc, projectId, null, {
      name: `${resource.name} runs on time`,
      kind: "cron",
      enabled: true,
      notify: true,
      severity: "warning",
      environmentId: envId,
      serviceId: resource.id,
      cron: { source: "service" },
    });
    await qc.invalidateQueries({ queryKey: cronmonKey(resource.id) });
  };

  if (isPending) return <Skeleton className="h-[76px] rounded-[14px]" />;
  if (error)
    return (
      <section className="flex items-center gap-3 rounded-[14px] bg-surface p-3 text-xs shadow-[0_0_0_1px_var(--color-line)]">
        <ShieldAlert size={16} className="shrink-0 text-danger" aria-hidden />
        <p className="min-w-0 flex-1 text-pretty text-fg-muted">
          Couldn't load this job's monitoring: <SettingText text={errorText(error)} />
        </p>
        <Button size="sm" onClick={() => refetch()}>
          Try again
        </Button>
      </section>
    );
  if (!data.length)
    return (
      <section
        aria-label="Monitoring"
        className="flex items-center gap-3 rounded-[14px] bg-surface p-3 shadow-[0_0_0_1px_var(--color-line)]"
      >
        <span className="grid size-9 shrink-0 place-items-center rounded-md bg-tint/[0.06] text-fg-muted">
          <BellRing size={17} strokeWidth={1.8} aria-hidden />
        </span>
        <div className="min-w-0 flex-1">
          <div className="text-[13px] text-fg">Not monitored</div>
          <p className="text-2xs text-pretty text-fg-subtle">
            Get alerted when a run is missed, starts late, fails or runs too
            long.
          </p>
        </div>
        <Button
          size="sm"
          variant="primary"
          icon={BellRing}
          disabled={!projectId}
          onClick={create}
        >
          Monitor this job
        </Button>
      </section>
    );
  return (
    <div className="flex flex-col gap-2">
      {data.map((v) => (
        <MonitorCard key={v.monitor.id} view={v} resourceId={resource.id} />
      ))}
    </div>
  );
}

function MonitorCard({
  view,
  resourceId,
}: {
  view: CronMonitorView;
  resourceId: string;
}) {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const m = {
    ...view.monitor,
    enabled: view.monitor.enabled ?? true,
    notify: view.monitor.notify ?? true,
  };
  const st = m.enabled
    ? STATE[view.status.state]
    : {
        icon: CirclePause,
        cls: "bg-tint/[0.06] text-fg-muted",
        label: "Paused",
      };
  const open = () =>
    void navigate({
      to: "/p/$projectId/monitors",
      params: { projectId: m.projectId },
      search: { monitor: m.id },
    });
  const after = () =>
    qc.invalidateQueries({ queryKey: cronmonKey(resourceId) });
  const menu = useContextMenu(() => [
    { kind: "item", label: "Open monitor", icon: ExternalLink, onSelect: open },
    {
      kind: "item",
      label: m.enabled ? "Pause monitoring" : "Resume monitoring",
      icon: m.enabled ? Pause : Play,
      onSelect: () => void setEnabled(qc, m, !m.enabled).then(after),
    },
    mentionItem(monitorMention(m)),
    {
      kind: "item",
      label: "Copy monitor ID",
      icon: Copy,
      onSelect: () => void copy(m.id, "Monitor ID"),
    },
    { kind: "separator" },
    {
      kind: "item",
      label: "Stop monitoring…",
      icon: Trash2,
      danger: true,
      onSelect: () =>
        void deleteMonitor(qc, m).then((ok) => void (ok && after())),
    },
  ]);
  const runs = (view.runs ?? []).slice(0, 20).reverse(); // oldest left, newest right
  const now = useNow();
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu only adds shortcuts; Open and the monitor page reach every action
    <section
      aria-label={`Monitoring: ${m.name}`}
      onContextMenu={menu}
      className="rounded-[14px] bg-surface p-3 shadow-[0_0_0_1px_var(--color-line)]"
    >
      <div className="flex items-start gap-3">
        <motion.span
          key={view.status.state}
          initial={reduce ? false : { scale: 0.7, opacity: 0 }}
          animate={{ scale: 1, opacity: 1 }}
          transition={spring}
          className={cn(
            "grid size-9 shrink-0 place-items-center rounded-md",
            st.cls,
          )}
          // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- an icon tile, not an image file
          role="img"
          aria-label={st.label}
        >
          <st.icon size={17} strokeWidth={1.9} aria-hidden />
        </motion.span>
        <div className="min-w-0 flex-1">
          <div className="flex items-baseline gap-2">
            <span className="truncate text-[13px] text-fg">{st.label}</span>
            {view.status.nextAt && (
              <span className="ml-auto shrink-0 text-2xs text-fg-subtle tabular">
                next due {until(Date.parse(view.status.nextAt) - now)}
              </span>
            )}
          </div>
          <p className="line-clamp-2 text-2xs text-pretty text-fg-muted">
            {view.error
              ? `Can't read the job: ${view.error}`
              : view.status.message}
          </p>
        </div>
        <Button
          size="sm"
          variant="ghost"
          icon={ExternalLink}
          onClick={open}
          aria-label="Open monitor"
        />
      </div>
      {runs.length > 0 && (
        <ol
          aria-label="Recent runs, oldest first"
          className="mt-2.5 flex h-4 items-end gap-[3px]"
        >
          <AnimatePresence initial={false}>
            {runs.map((r) => (
              <motion.li
                key={r.id}
                layout={!reduce}
                initial={reduce ? false : { scaleY: 0 }}
                animate={{ scaleY: 1 }}
                transition={spring}
                className="h-full origin-bottom"
              >
                <RunTick run={r} />
              </motion.li>
            ))}
          </AnimatePresence>
        </ol>
      )}
    </section>
  );
}

function RunTick({ run }: { run: Run }) {
  const problems = (run.problems ?? []) as CronRunProblem[];
  const bad = problems.some(
    (p) => p === "missed" || p === "failed" || p === "overrun",
  );
  const cls =
    run.status === "running"
      ? "bg-building"
      : bad
        ? "bg-danger"
        : problems.length
          ? "bg-warning"
          : "bg-live";
  const when = run.startedAt ?? run.scheduledAt;
  const title = [
    when ? new Date(when).toLocaleString() : "",
    run.status === "running" ? "Running" : run.status,
    run.durationMs ? duration(run.durationMs) : "",
    ...problems.map((p) => `${PROBLEM_LABEL[p]}: ${PROBLEM_HINT[p]}`),
  ]
    .filter(Boolean)
    .join(" · ");
  return (
    <span
      title={title}
      className={cn(
        "block h-full w-[6px] rounded-full",
        cls,
        run.status === "running" && "animate-pulse",
      )}
    />
  );
}

// Pieces shared by the traces, dashboards and monitors screens: the
// project's environments and service names, the environment picker, service
// colours, compact log and trace lists.
import { Link } from "@tanstack/react-router";
import { CircleAlert, Waypoints, Workflow } from "lucide-react";
import { useEffect, useState } from "react";
import { useEnvironmentView, useProjects } from "@/api/queries";
import type { Environment, Resource } from "@/api/types";
import { lastLocation } from "@/app/last";
import { router } from "@/app/router";
import { mentionItem, traceMention } from "@/assistant/mention-menu";
import { whole } from "@/data/ha/parts";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { openContextMenu } from "@/ui/context-menu";
import { Select } from "@/ui/select";
import { copy } from "@/panel/ops";
import { fmtUs } from "./logic";
import { parsePalette, useObsSetting } from "./settings";
import type { LogRecord, TraceSummary } from "./types";

/** A clock for relative times; ticks every `every` ms while mounted. */
export function useNow(every = 15_000): number {
  const [now, setNow] = useState(Date.now);
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), every);
    return () => clearInterval(t);
  }, [every]);
  return now;
}

/** The project's environments, the one to default to (where the user last was), and its services. */
export function useProjectEnv(projectId: string, picked: string | undefined) {
  const { data, isPending } = useProjects();
  const envs: Environment[] = data?.environments.filter((e) => e.projectId === projectId) ?? [];
  const project = data?.projects.find((p) => p.id === projectId);
  const fallback = envs.find((e) => e.id === lastLocation().envByProject[projectId])?.id ?? envs[0]?.id;
  // "all": every environment (no filter). Undefined: the default one.
  const envId = picked === "all" ? undefined : (envs.find((e) => e.id === picked)?.id ?? fallback);
  const view = useEnvironmentView(envId ?? fallback ?? "").data;
  const resources: Resource[] = whole(view?.resources ?? []).filter((r) => r.kind !== "volume");
  const names: Record<string, string> = Object.fromEntries((view?.resources ?? []).map((r) => [r.id, r.name]));
  return { project, envs, envId, resources, names, loaded: !isPending };
}

export function EnvSelect({ envs, value, onChange, allowAll = true }: { envs: Environment[]; value: string | undefined; onChange: (v: string) => void; allowAll?: boolean }) {
  return (
    <Select
      aria-label="Environment"
      className="w-44"
      value={value ?? "all"}
      onChange={onChange}
      items={[...(allowAll ? [{ value: "all", label: "All environments" }] : []), ...envs.map((e) => ({ value: e.id, label: e.name }))]}
    />
  );
}

/** The run of a workflow that a trace shows. */
export const openRun = (projectId: string, run: string) => void router.navigate({ to: "/p/$projectId/workflows", params: { projectId }, search: { run } });

const hashOf = (s: string) => [...s].reduce((h, c) => (Math.imul(h, 31) + c.charCodeAt(0)) | 0, 7) >>> 0;

/** A service's colour: picked from the panel palette by its name, so it is the same in every list and waterfall. */
export function useServiceColor() {
  const pal = parsePalette(useObsSetting("ui.dashboards.palette")).filter((c) => c.name !== "red");
  return (service: string) => pal[hashOf(service) % Math.max(1, pal.length)]?.hex ?? "#8b8b90";
}

const levelTone: Record<string, string> = { error: "text-danger", fatal: "text-danger", warn: "text-warning", warning: "text-warning", debug: "text-fg-subtle", trace: "text-fg-subtle" };
const timeFmt = new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit", second: "2-digit", fractionalSecondDigits: 3 });

/** Telemetry log records, newest first, each linking to its trace. */
export function LogRows({ items, projectId, names, currentTrace, dense }: { items: LogRecord[]; projectId: string; names: Record<string, string>; currentTrace?: string; dense?: boolean }) {
  return (
    <ul className="flex flex-col font-mono text-2xs">
      {items.map((l, i) => (
        // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the context menu is a shortcut; copy and the trace link are reachable without it
        <li
          key={`${l.timeMs}-${i}`}
          onContextMenu={(e) =>
            openContextMenu(e, [
              { kind: "item", label: "Copy line", onSelect: () => void copy(l.body, "the line") },
              { kind: "item", label: "Copy timestamp", onSelect: () => void copy(new Date(l.timeMs).toISOString(), "the timestamp") },
              ...(l.traceId ? [{ kind: "item" as const, label: "Copy trace id", onSelect: () => void copy(l.traceId!, "the trace id") }, mentionItem(traceMention(projectId, { traceId: l.traceId }))] : []),
            ])
          }
          className={cn("group flex min-w-0 items-baseline gap-2 rounded-xs px-2 hover:bg-tint/[0.04]", dense ? "py-px" : "py-0.5")}
        >
          <time className="shrink-0 text-fg-subtle tabular-nums">{timeFmt.format(l.timeMs)}</time>
          <span className={cn("w-10 shrink-0 uppercase", levelTone[l.level] ?? "text-fg-muted")}>{l.level || "info"}</span>
          {l.resourceId && <span className="max-w-28 shrink-0 truncate text-fg-muted">{names[l.resourceId] ?? l.resourceId}</span>}
          <span className="min-w-0 flex-1 truncate text-fg" title={l.body}>
            {l.body}
          </span>
          {l.traceId && l.traceId !== currentTrace && (
            <Link
              to="/p/$projectId/traces/$traceId"
              params={{ projectId, traceId: l.traceId }}
              className="shrink-0 rounded-xs px-1 text-accent opacity-60 outline-none k-ring transition-opacity duration-[calc(160ms*var(--k-dur,1))] group-hover:opacity-100 focus-visible:opacity-100"
              title="Open this line's trace"
            >
              <Waypoints size={12} className="inline" aria-hidden /> trace
            </Link>
          )}
        </li>
      ))}
    </ul>
  );
}

/** Compact trace rows (dashboard panels, monitor context). */
export function TraceRows({ items, projectId }: { items: TraceSummary[]; projectId: string }) {
  const color = useServiceColor();
  const max = Math.max(1, ...items.map((t) => t.durationUs));
  return (
    <ul className="flex flex-col text-xs">
      {items.map((t) => (
        // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the context menu is a shortcut
        <li
          key={t.traceId}
          onContextMenu={(e) =>
            openContextMenu(e, [mentionItem(traceMention(projectId, { traceId: t.traceId, name: t.rootName })), { kind: "item", label: "Copy trace id", onSelect: () => void copy(t.traceId, "the trace id") }])
          }
        >
          <Link
            to="/p/$projectId/traces/$traceId"
            params={{ projectId, traceId: t.traceId }}
            className="flex min-w-0 items-center gap-2 rounded-xs px-2 py-1 outline-none k-ring hover:bg-tint/[0.04]"
          >
            {t.run ? <Workflow size={11} className="-mx-0.5 shrink-0 text-fg-subtle" aria-label="Workflow" /> : <span className="size-1.5 shrink-0 rounded-full" style={{ background: color(t.service) }} />}
            <span className="min-w-0 flex-1 truncate text-fg">{t.rootName}</span>
            {t.run?.running && <span className="shrink-0 text-2xs text-fg-subtle">In progress</span>}
            {t.error && <CircleAlert size={12} className="shrink-0 text-danger" aria-label="Has errors" />}
            <span className="relative h-1 w-16 shrink-0 overflow-hidden rounded-full bg-tint/[0.06]">
              <span className={cn("absolute inset-y-0 left-0 rounded-full", t.error ? "bg-danger" : "bg-fg-subtle")} style={{ width: `${Math.max(3, (t.durationUs / max) * 100)}%` }} />
            </span>
            <span className="w-14 shrink-0 text-right font-mono text-2xs text-fg-muted tabular-nums">{fmtUs(t.durationUs)}</span>
            <span className="w-14 shrink-0 text-right text-2xs text-fg-subtle tabular-nums">{ago(t.startMs)}</span>
          </Link>
        </li>
      ))}
    </ul>
  );
}

/**
 * A key that changes each time `open` turns true: give it to a dialog's form
 * so every opening starts from fresh state, while the closing animation still
 * shows the last values.
 */
export function useOpenKey(open: boolean): number {
  const [s, setS] = useState({ open, key: 0 });
  if (open !== s.open) setS({ open, key: open ? s.key + 1 : s.key });
  return s.key;
}

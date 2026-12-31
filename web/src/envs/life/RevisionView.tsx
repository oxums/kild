// A revision: the environment's settings as they were, what changed since,
// variable names with their markers (never values), and what was deployed.
import { useQuery } from "@tanstack/react-query";
import { Clock3, History } from "lucide-react";
import { stamp } from "@/backups/pitr/time";
import { localZone } from "@/gates/time";
import { cn } from "@/lib/cn";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { Tabs } from "@/ui/tabs";
import { DiffRow } from "../parts";
import { lifeApi, lifeKeys, type HistoryEntry, type HistoryPoint, type VarMark } from "./api";
import { Pill, relative, Unread } from "./parts";

export type Tab = "changes" | "variables" | "deployments";

const markTone: Record<VarMark, string> = {
  same: "text-fg-subtle",
  changed: "text-accent",
  gone: "text-danger",
};
const markWord: Record<VarMark, string> = {
  same: "",
  changed: "differs today",
  gone: "gone today",
};

/** against: the revision it is compared with, "head" for now. */
export function RevisionView({
  envId,
  selected,
  items,
  tab,
  onTab: setTab,
  against,
  onAgainst: setAgainst,
}: {
  envId: string;
  selected: number;
  items: HistoryEntry[];
  tab: Tab;
  onTab(v: Tab): void;
  against: string;
  onAgainst(v: string): void;
}) {
  const point = useQuery({
    queryKey: lifeKeys.point(envId, selected),
    queryFn: () => lifeApi.point(envId, selected),
    placeholderData: (p) => p,
  });
  const cmp = useQuery({
    queryKey: ["env-history-cmp", envId, selected, against],
    queryFn: () => lifeApi.compare(envId, selected, Number(against)),
    enabled: against !== "head",
  });
  const diff = against === "head" ? point.data?.diff : cmp.data;
  if (point.error && !point.data)
    return <Unread error={point.error} again={() => point.refetch()} />;
  return (
    <>
      {!point.data ? (
        <Skeleton className="h-14" />
      ) : (
        <PointHeader p={point.data} />
      )}
      <div className="flex items-center gap-2 max-sm:flex-col max-sm:items-stretch">
        <Tabs
          aria-label="Show"
          value={tab}
          onChange={setTab}
          className="flex-1"
          items={[
            { value: "changes", label: "Changes" },
            { value: "variables", label: "Variables" },
            { value: "deployments", label: "Deployments" },
          ]}
        />
        {tab === "changes" && (
          <div className="w-44 max-sm:w-full">
            <Select
              aria-label="Compare with"
              value={against}
              onChange={setAgainst}
              items={[
                { value: "head", label: "Compared with now" },
                ...items
                  .filter((i) => i.number !== selected && !i.head)
                  .map((i) => ({
                    value: String(i.number),
                    label: `Compared with r${i.number}`,
                  })),
              ]}
            />
          </div>
        )}
      </div>
      <div className="min-h-0 flex-1 overflow-y-auto">
        {tab === "changes" && against !== "head" && cmp.error && (
          <Unread error={cmp.error} again={() => cmp.refetch()} />
        )}
        {(!point.data || (tab === "changes" && !diff && !cmp.error)) &&
          [0, 1, 2].map((i) => <Skeleton key={i} className="mb-1 h-9" />)}
        {point.data && tab === "changes" && (
          <div className="flex flex-col">
            {diff &&
              diff.resources.length === 0 &&
              !(diff.fields ?? []).length && (
                <p className="py-6 text-center text-fg-muted">
                  No differences.
                </p>
              )}
            {diff?.resources.map((d) => (
              <DiffRow key={d.id} d={d} />
            ))}
            {(diff?.fields ?? []).length > 0 && (
              <p className="px-2 py-1 text-2xs text-fg-subtle">
                Shared variables or bindings differ too.
              </p>
            )}
          </div>
        )}
        {point.data && tab === "variables" && <Variables p={point.data} />}
        {point.data && tab === "deployments" && (
          <Deployments p={point.data} />
        )}
      </div>
    </>
  );
}

function PointHeader({ p }: { p: HistoryPoint }) {
  const n = Object.keys(p.document.resources).length;
  return (
    <div className="k-rise flex items-start gap-3 rounded-md bg-surface-2/60 px-3 py-2.5">
      <History
        size={18}
        className="mt-0.5 shrink-0 text-fg-subtle"
        aria-hidden
      />
      <div className="min-w-0 flex-1">
        <div className="truncate text-fg">
          {p.revision.message || `Revision ${p.revision.number}`}
        </div>
        <div className="text-2xs text-fg-subtle tabular-nums">
          r{p.revision.number} · {stamp(Date.parse(p.revision.createdAt), localZone())} (
          {relative(p.revision.createdAt)}) · {p.revision.author || "system"} ·{" "}
          {n} resource{n === 1 ? "" : "s"}
        </div>
      </div>
    </div>
  );
}

function Variables({ p }: { p: HistoryPoint }) {
  const groups = [
    ...(p.marks[""]
      ? [{ id: "", name: "Shared variables", marks: p.marks[""] ?? {} }]
      : []),
    ...Object.entries(p.document.resources)
      .filter(([id]) => p.marks[id])
      .map(([id, r]) => ({ id, name: r.name, marks: p.marks[id] ?? {} }))
      .sort((a, b) => a.name.localeCompare(b.name)),
  ];
  if (!groups.length)
    return (
      <p className="py-6 text-center text-fg-muted">
        No variables at this point.
      </p>
    );
  return (
    <div className="flex flex-col gap-3">
      <p className="text-2xs text-fg-subtle">
        Values are never shown here; a marker says when one differs from today.
      </p>
      {groups.map((g) => (
        <div key={g.id}>
          <div className="mb-1 text-xs font-medium text-fg-muted">{g.name}</div>
          <ul className="flex flex-col">
            {Object.entries(g.marks)
              .sort(([a], [b]) => a.localeCompare(b))
              .map(([k, m]) => (
                <li
                  key={k}
                  className="flex min-h-7 items-center gap-2 rounded-sm px-2 hover:bg-surface-2/60"
                >
                  <span className="truncate font-mono text-[12px] text-fg">
                    {k}
                  </span>
                  <span className="text-fg-subtle">•••</span>
                  <span
                    className={cn("ml-auto text-2xs font-medium", markTone[m])}
                  >
                    {markWord[m]}
                  </span>
                </li>
              ))}
          </ul>
        </div>
      ))}
    </div>
  );
}

function Deployments({ p }: { p: HistoryPoint }) {
  const rows = Object.entries(p.document.resources)
    .filter(([, r]) => r.kind !== "volume" && r.kind !== "bucket")
    .sort(([, a], [, b]) => a.name.localeCompare(b.name));
  if (!rows.length)
    return (
      <p className="py-6 text-center text-fg-muted">
        Nothing that deploys at this point.
      </p>
    );
  return (
    <ul className="flex flex-col">
      {rows.map(([id, r]) => {
        const d = p.deployments[id];
        return (
          <li
            key={id}
            className="flex min-h-8 items-center gap-2 rounded-sm px-2 hover:bg-surface-2/60"
          >
            <span className="truncate text-fg">{r.name}</span>
            {d ? (
              <span className="ml-auto flex items-center gap-2 text-2xs text-fg-subtle tabular-nums">
                <Clock3 size={11} aria-hidden /> r{d.revision} ·{" "}
                {relative(d.createdAt)}{" "}
                <Pill
                  tone={
                    d.state === "active"
                      ? "live"
                      : d.state === "failed"
                        ? "danger"
                        : "neutral"
                  }
                >
                  {d.state}
                </Pill>
              </span>
            ) : (
              <span className="ml-auto text-2xs text-fg-subtle">
                not deployed yet
              </span>
            )}
          </li>
        );
      })}
    </ul>
  );
}

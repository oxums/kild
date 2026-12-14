/* oxlint-disable jsx-a11y/prefer-tag-over-role -- the timeline is an ARIA listbox: <select>/<option> cannot hold rich rows */
// Environment history (Google Docs / Figma version history, Git revert):
// a timeline of revisions; scrubbing it (click, or ↑ ↓) shows the environment
// as it was: what changed since, variable names with changed markers (never
// values), and what was deployed. "Restore configuration to this point"
// stages the difference as a normal draft; history is never rewritten.
// Right-click a revision for restore, compare and copy.
import {
  useInfiniteQuery,
  useQuery,
  useQueryClient,
} from "@tanstack/react-query";
import { ArrowLeftRight, Clock3, Copy, History, RotateCcw } from "lucide-react";
import {
  Fragment,
  useEffect,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent,
  type MouseEvent,
} from "react";
import { qk, useProjects } from "@/api/queries";
import { cn } from "@/lib/cn";
import { errorText } from "@/panel/ops";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { openContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { Sheet } from "@/ui/dialog";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { Tabs } from "@/ui/tabs";
import { toast } from "@/ui/toast";
import { openReview } from "../review";
import { DiffRow, ErrorNote } from "../parts";
import {
  lifeApi,
  lifeKeys,
  type HistoryEntry,
  type HistoryPoint,
  type VarMark,
} from "./api";
import { Pill, relative, when } from "./parts";

type Tab = "changes" | "variables" | "deployments";

const dayFmt = new Intl.DateTimeFormat(undefined, {
  weekday: "long",
  month: "short",
  day: "numeric",
});
const timeFmt = new Intl.DateTimeFormat(undefined, {
  hour: "2-digit",
  minute: "2-digit",
});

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

export function HistorySheet({
  envId,
  revision,
  open,
  onClose,
}: {
  envId: string;
  revision?: number;
  open: boolean;
  onClose: () => void;
}) {
  const { data: projects } = useProjects();
  const env = projects?.environments.find((e) => e.id === envId);
  const qc = useQueryClient();
  const list = useInfiniteQuery({
    queryKey: lifeKeys.history(envId),
    queryFn: ({ pageParam }) => lifeApi.history(envId, pageParam),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (p) => p.next || undefined,
    enabled: open,
  });
  const items = useMemo(
    () => list.data?.pages.flatMap((p) => p.items) ?? [],
    [list.data],
  );
  const [sel, setSel] = useState<number | undefined>(revision);
  const [tab, setTab] = useState<Tab>("changes");
  const [against, setAgainst] = useState<string>("head");
  const [error, setError] = useState<string | null>(null);
  const listRef = useRef<HTMLDivElement>(null);
  const selected =
    sel ?? items.find((i) => !i.head)?.number ?? items[0]?.number;

  const point = useQuery({
    queryKey: lifeKeys.point(envId, selected ?? 0),
    queryFn: () => lifeApi.point(envId, selected!),
    enabled: open && !!selected,
    placeholderData: (p) => p,
  });
  const cmp = useQuery({
    queryKey: ["env-history-cmp", envId, selected, against],
    queryFn: () => lifeApi.compare(envId, selected!, Number(against)),
    enabled: open && !!selected && against !== "head",
  });
  const diff = against === "head" ? point.data?.diff : cmp.data;

  // Keep the selected row in view while scrubbing with the keyboard.
  useEffect(() => {
    listRef.current
      ?.querySelector(`[data-rev="${selected}"]`)
      ?.scrollIntoView({ block: "nearest" });
  }, [selected]);

  const onKey = (e: KeyboardEvent) => {
    const i = items.findIndex((x) => x.number === selected);
    const to =
      e.key === "ArrowDown"
        ? items[i + 1]
        : e.key === "ArrowUp" && i > 0
          ? items[i - 1]
          : undefined;
    if (!to) return;
    setSel(to.number);
    e.preventDefault();
  };

  const restore = async (n: number) => {
    setError(null);
    try {
      const plan = await qc.fetchQuery({
        queryKey: lifeKeys.restorePlan(envId, n),
        queryFn: () => lifeApi.restorePlan(envId, n),
        staleTime: 0,
      });
      if (!plan.diff.resources.length && !(plan.diff.fields ?? []).length) {
        toast({
          title: `Already as revision ${n}`,
          description: "Your draft (or the live configuration) matches it.",
          tone: "info",
        });
        return;
      }
      const name = env?.name ?? "";
      const ok = await confirm({
        title: `Restore “${name}” to revision ${n}?`,
        body: (
          <div className="flex flex-col gap-2 text-pretty">
            <p>
              {plan.diff.resources.length} resource
              {plan.diff.resources.length === 1 ? "" : "s"} change in your
              draft. Nothing runs until you review and deploy it. Data is not
              rolled back.
            </p>
            {plan.removes.length > 0 && (
              <p className="text-danger">
                Removed on deploy, with their data:{" "}
                <span className="font-medium">{plan.removes.join(", ")}</span>.
              </p>
            )}
            {plan.empty.length > 0 && (
              <p className="text-fg-muted">
                Come back without their old data: {plan.empty.join(", ")}.
              </p>
            )}
          </div>
        ),
        confirmLabel: "Stage restore",
        danger: plan.removes.length > 0,
        typeToConfirm: plan.removes.length > 0 ? name : undefined,
      });
      if (!ok) return;
      await lifeApi.restore(
        envId,
        n,
        plan.removes.length > 0 ? name : undefined,
      );
      await qc.invalidateQueries({ queryKey: qk.env(envId) });
      toast({
        title: `Staged a restore to revision ${n}`,
        description: "It's in your draft. Review it, then deploy.",
        tone: "success",
        action: { label: "Review", onClick: () => openReview(envId) },
      });
      onClose();
    } catch (e) {
      setError(errorText(e));
    }
  };

  const rowMenu = (it: HistoryEntry) => (e: MouseEvent) =>
    openContextMenu(
      e,
      revisionMenu(it, {
        restore: () => void restore(it.number),
        compareHead: () => {
          setSel(it.number);
          setAgainst("head");
          setTab("changes");
        },
        comparePrev: () => {
          setSel(it.number);
          setAgainst(String(Math.max(1, it.number - 1)));
          setTab("changes");
        },
      }),
    );

  return (
    <Sheet
      open={open}
      onOpenChange={(o) => !o && onClose()}
      className="w-[min(860px,calc(100vw-16px))]"
      title={`History of “${env?.name ?? "environment"}”`}
      description="Every applied change, newest first. Pick a point to see the environment as it was; restoring stages it as a new draft."
      footer={
        <>
          <span className="mr-auto text-2xs text-fg-subtle">
            ↑ ↓ to scrub · right-click a revision for more
          </span>
          <Button
            variant="primary"
            icon={RotateCcw}
            disabled={
              !selected || !!items.find((i) => i.number === selected)?.head
            }
            onClick={() => (selected ? restore(selected) : undefined)}
          >
            Restore configuration to this point
          </Button>
        </>
      }
    >
      <div className="grid h-full min-h-0 grid-cols-[240px_1fr] gap-4">
        {/* Timeline */}
        <div
          ref={listRef}
          role="listbox"
          aria-label="Revisions"
          tabIndex={0}
          onKeyDown={onKey}
          className="k-ring -ml-1 flex min-h-0 flex-col overflow-y-auto rounded-md pr-1"
        >
          {list.isLoading &&
            Array.from({ length: 6 }, (_, i) => (
              <Skeleton key={i} className="mb-1 h-11" />
            ))}
          {items.map((it, i) => {
            const day = dayFmt.format(new Date(it.createdAt));
            const newDay =
              i === 0 ||
              dayFmt.format(new Date(items[i - 1]?.createdAt ?? 0)) !== day;
            const active = it.number === selected;
            return (
              <Fragment key={it.number}>
                {newDay && (
                  <div className="sticky top-0 z-10 bg-surface px-2 pt-2 pb-1 text-2xs font-medium text-fg-subtle">
                    {day}
                  </div>
                )}
                {/* oxlint-disable-next-line jsx-a11y/click-events-have-key-events -- the listbox handles keys */}
                <div
                  role="option"
                  tabIndex={-1}
                  aria-selected={active}
                  data-rev={it.number}
                  onClick={() => setSel(it.number)}
                  onContextMenu={rowMenu(it)}
                  className={cn(
                    "relative ml-3 cursor-default rounded-sm border-l border-line py-1.5 pr-2 pl-3 transition-[background-color] duration-[calc(120ms*var(--k-dur,1))] ease-out",
                    active ? "bg-accent/12" : "hover:bg-surface-2/70",
                  )}
                >
                  <span
                    aria-hidden
                    className={cn(
                      "absolute top-3 -left-[4.5px] size-2 rounded-full ring-2 ring-surface transition-[scale,background-color] duration-[calc(200ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.36,0.64,1)]",
                      active
                        ? "scale-125 bg-accent"
                        : it.head
                          ? "bg-live"
                          : "bg-line-strong",
                    )}
                  />
                  <div className="flex items-center gap-1.5">
                    <span className="truncate text-fg">
                      {it.message || `Revision ${it.number}`}
                    </span>
                    {it.head && <Pill tone="live">Now</Pill>}
                  </div>
                  <div className="truncate text-2xs text-fg-subtle tabular-nums">
                    r{it.number} · {timeFmt.format(new Date(it.createdAt))}
                    {it.author ? ` · ${it.author}` : ""}
                  </div>
                </div>
              </Fragment>
            );
          })}
          {list.hasNextPage && (
            <Button
              size="xs"
              variant="ghost"
              className="m-2 self-start"
              onClick={() => list.fetchNextPage()}
            >
              Older revisions
            </Button>
          )}
        </div>

        {/* The selected point */}
        <div className="flex min-h-0 min-w-0 flex-col gap-3">
          {!point.data ? (
            <Skeleton className="h-24" />
          ) : (
            <PointHeader p={point.data} />
          )}
          <div className="flex items-center gap-2">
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
              <div className="w-44">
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
          <ErrorNote text={error} />
        </div>
      </div>
    </Sheet>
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
          r{p.revision.number} · {when(p.revision.createdAt)} (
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

/** The revision row's context menu (fast paths; the footer and tabs reach the same things). */
function revisionMenu(
  it: HistoryEntry,
  f: { restore: () => void; compareHead: () => void; comparePrev: () => void },
): MenuEntry[] {
  return [
    {
      kind: "item",
      label: "Restore configuration to this point",
      icon: RotateCcw,
      disabled: it.head ? "This is the live configuration" : false,
      onSelect: f.restore,
    },
    { kind: "separator" },
    {
      kind: "item",
      label: "Compare with now",
      icon: ArrowLeftRight,
      disabled: it.head ? "This is now" : false,
      onSelect: f.compareHead,
    },
    {
      kind: "item",
      label: "Compare with the revision before",
      icon: ArrowLeftRight,
      disabled: it.number <= 1 ? "The first revision" : false,
      onSelect: f.comparePrev,
    },
    { kind: "separator" },
    {
      kind: "item",
      label: `Copy revision number (r${it.number})`,
      icon: Copy,
      onSelect: () => void navigator.clipboard.writeText(String(it.number)),
    },
  ];
}

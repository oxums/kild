// Recorded requests and the picked one with its answer. Two layouts, chosen
// by the width there is (ui.inspector.split_min_width), not the window's: side
// by side when both fit, else one column where a request opens over the list
// and Back or Escape returns to its row (Android's list-detail layout, one
// pane when compact, two when expanded). Used by a service's Webhooks tab and
// by a capture URL. References: Hookdeck's request inspector (retry, bookmark,
// request details), GitHub's Recent Deliveries (redeliver, request and
// response tabs), CKEditor's webhook request list (status first).
//
// New rows spring in at the top and glow for ui.inspector.new_highlight.
// Every row's context menu has the fast actions: Replay…, Replay to…, Copy as
// cURL, Copy body, Copy header value, Compare with previous, Delete. The
// detail's buttons reach the same. The arrow keys move through the list
// without animation (keyboard actions never animate).
import type { InfiniteData, UseInfiniteQueryResult } from "@tanstack/react-query";
import { ArrowLeftRight, ChevronDown, ChevronLeft, ChevronRight, ChevronUp, Copy, Eye, EyeOff, FileCode2, Hash, Lock, MoreHorizontal, Repeat, Scissors, SearchX, Send, ShieldAlert, Trash2, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useLayoutEffect, useMemo, useRef, useState, type KeyboardEvent, type ReactNode } from "react";
import { queryClient } from "@/app/queryClient";
import { ago, bytes } from "@/lib/format";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu, refreshContextMenu, useContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { SearchInput } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { FitSegmented, Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerScan } from "@/ui/spinners";
import { Tip } from "@/ui/tooltip";
import { inspectorApi, inspectorKey } from "./api";
import { bodyText, compare, copyableHeaders, flatten, previousOf, rulePath, signatureWindows, statusLabel, statusTone, type Tone } from "./logic";
import { copyBody, copyCurl, openReplay, removeCapture } from "./ops";
import { useCapture, useFresh } from "./queries";
import type { CaptureBody, CaptureDetail, CaptureHeader, CapturePage, CaptureQuery, CaptureSummary } from "./types";

export type StatusFilter = NonNullable<CaptureQuery["status"]>;
export type Filter = { status: StatusFilter; q: string };

const tonePill: Record<Tone, string> = {
  ok: "bg-live/12 text-live",
  redirect: "bg-accent/12 text-accent",
  client: "bg-warning/12 text-warning",
  server: "bg-danger/12 text-danger",
  failed: "bg-danger/12 text-danger",
  none: "bg-tint/[0.06] text-fg-subtle",
};
const methodTone: Record<string, string> = {
  GET: "text-accent",
  POST: "text-live",
  PUT: "text-warning",
  PATCH: "text-warning",
  DELETE: "text-danger",
};

/** The cached detail of a recording, or a fetch that refreshes an open menu when it lands. */
function detailFor(envId: string, id: string): CaptureDetail | undefined {
  const d = queryClient.getQueryData<CaptureDetail>(inspectorKey.detail(id, false));
  if (!d)
    void queryClient
      .fetchQuery({ queryKey: inspectorKey.detail(id, false), queryFn: () => inspectorApi.get(envId, id), staleTime: 60_000 })
      .then(refreshContextMenu, () => undefined);
  return d;
}

export function captureMenu(o: { envId: string; s: CaptureSummary; list: CaptureSummary[]; canEdit: boolean; canSend: boolean; curlBase: string; onCompare(): void; onDeleted(): void }): MenuEntry[] {
  const { envId, s } = o;
  const d = detailFor(envId, s.id);
  const loading = "Loading the recording…";
  const cantSend = o.canSend ? false : "Replaying needs Deploy on this environment";
  const headers = copyableHeaders(d?.requestHeaders);
  return [
    { kind: "item", label: "Replay…", icon: Repeat, disabled: cantSend, onSelect: () => openReplay({ envId, capture: s, pick: "same", canEdit: o.canEdit }) },
    { kind: "item", label: "Replay to…", icon: Send, disabled: cantSend, onSelect: () => openReplay({ envId, capture: s, pick: "other", canEdit: o.canEdit }) },
    { kind: "separator" },
    { kind: "item", label: "Copy as cURL", icon: FileCode2, onSelect: () => void copyCurl(envId, s, o.curlBase) },
    { kind: "item", label: "Copy body", icon: Copy, disabled: !d ? loading : d.request.kind === "empty" ? "The body is empty" : false, onSelect: () => d && void copyBody(d) },
    {
      kind: "submenu",
      label: "Copy header value",
      icon: Hash,
      disabled: !d ? loading : headers.length ? false : "No headers to copy (masked ones need Reveal)",
      items: headers.map((h) => ({ kind: "item", label: h.name, onSelect: () => void copy(h.value, h.name) })),
    },
    { kind: "item", label: "Copy id", icon: Hash, onSelect: () => void copy(s.id, "recording id") },
    { kind: "separator" },
    { kind: "item", label: "Compare with previous", icon: ArrowLeftRight, disabled: previousOf(o.list, s.id) ? false : "No earlier recording to compare with", onSelect: o.onCompare },
    { kind: "separator" },
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, disabled: o.canEdit ? false : "Deleting needs Edit on this environment", onSelect: () => void removeCapture(envId, s).then((ok) => ok && o.onDeleted()) },
  ];
}

export function Captures({
  envId,
  q,
  filter,
  onFilter,
  settling = false,
  canEdit,
  canSend,
  curlBase,
  above,
  empty,
  dropped = 0,
}: {
  envId: string;
  q: UseInfiniteQueryResult<InfiniteData<CapturePage>>;
  filter: Filter;
  onFilter(f: Filter): void;
  /** The typed filter has not reached the query yet. */
  settling?: boolean;
  canEdit: boolean;
  canSend: boolean;
  curlBase: string;
  /** Shown over the list, and covered by an open request in the narrow layout. */
  above?: ReactNode;
  /** Shown instead of the list and its filters while nothing is recorded. */
  empty: ReactNode;
  dropped?: number;
}) {
  const listWidth = useSetting("ui.inspector.list_width");
  const splitAt = useSetting("ui.inspector.split_min_width");
  const box = useRef<HTMLDivElement>(null);
  const [width, setWidth] = useState(0);
  // Measured before paint, so the first frame already has the right layout.
  useLayoutEffect(() => {
    const el = box.current;
    if (!el) return;
    const read = () => setWidth(el.clientWidth);
    read();
    const ro = new ResizeObserver(read);
    ro.observe(el);
    return () => ro.disconnect();
  }, []);
  const split = width >= splitAt;
  const reduce = useReduce();
  const spring = useSpring("snappy");

  const list = useMemo(() => flatten(q.data?.pages), [q.data]);
  const [picked, setPicked] = useState<string | null>(null);
  const [view, setView] = useState<View>("request");
  const chosen = list.find((s) => s.id === picked) ?? null;
  // Side by side, the newest shows until you pick one. In one column nothing opens by itself.
  const selected = chosen ?? (split ? (list[0] ?? null) : null);
  const pushed = !split && !!chosen;
  const filtered = !!filter.status || !!filter.q || settling;
  const at = selected ? list.indexOf(selected) : -1;

  const end = useRef<HTMLDivElement>(null);
  const { hasNextPage, isFetchingNextPage, fetchNextPage } = q;
  useEffect(() => {
    const el = end.current;
    if (!el || !hasNextPage) return;
    const io = new IntersectionObserver((es) => es.some((e) => e.isIntersecting) && !isFetchingNextPage && void fetchNextPage(), { rootMargin: "200px" });
    io.observe(el);
    return () => io.disconnect();
  }, [hasNextPage, isFetchingNextPage, fetchNextPage]);

  const focusRow = (id: string) => document.getElementById(`capture-${id}`)?.focus();
  const onKey = (e: KeyboardEvent, from: CaptureSummary) => {
    if (e.key !== "ArrowDown" && e.key !== "ArrowUp") return;
    e.preventDefault();
    const next = list[Math.max(0, Math.min(list.length - 1, list.indexOf(from) + (e.key === "ArrowDown" ? 1 : -1)))];
    if (!next) return;
    if (split) setPicked(next.id);
    focusRow(next.id);
  };
  const back = () => {
    const id = picked;
    setPicked(null);
    // After the list is interactive again.
    if (id) requestAnimationFrame(() => focusRow(id));
  };
  const detail = selected && (
    <Detail key={selected.id} envId={envId} s={selected} list={list} view={view} onView={setView} canEdit={canEdit} canSend={canSend} curlBase={curlBase} onDeleted={() => setPicked(null)} />
  );

  const rows = q.isPending ? (
    <div className="flex min-h-0 flex-1 flex-col gap-1 overflow-hidden" aria-busy aria-label="Loading recordings">
      {[0, 1, 2, 3, 4, 5].map((i) => (
        <Skeleton key={i} className="h-12 w-full shrink-0" />
      ))}
    </div>
  ) : q.isError ? (
    <EmptyState icon={X} title="Couldn't load the recordings" body={q.error instanceof Error ? q.error.message : String(q.error)} action={<Button onClick={() => q.refetch()}>Try again</Button>} />
  ) : !list.length ? (
    <EmptyState
      icon={SearchX}
      title="No requests match"
      body="Nothing recorded fits this filter."
      action={
        <Button size="sm" onClick={() => onFilter({ status: "", q: "" })}>
          Clear filter
        </Button>
      }
    />
  ) : (
    <div className="flex min-h-0 flex-1 gap-3">
      <div className="-mx-1 min-h-0 flex-1 overflow-y-auto px-1 pt-0.5 [scrollbar-width:thin]" style={split ? { flex: `0 0 ${listWidth}px`, scrollbarGutter: "stable" } : undefined}>
        <ul aria-label="Recorded requests" className="flex flex-col gap-0.5">
          <AnimatePresence initial={false}>
            {list.map((s) => (
              <Row
                key={s.id}
                envId={envId}
                s={s}
                active={split && s.id === selected?.id}
                opens={!split}
                onPick={() => setPicked(s.id)}
                onKey={(e) => onKey(e, s)}
                menu={() =>
                  captureMenu({
                    envId,
                    s,
                    list,
                    canEdit,
                    canSend,
                    curlBase,
                    onCompare: () => {
                      setPicked(s.id);
                      setView("compare");
                    },
                    onDeleted: () => setPicked(null),
                  })
                }
              />
            ))}
          </AnimatePresence>
        </ul>
        <div ref={end} className="grid h-9 place-items-center">
          {isFetchingNextPage ? <SpinnerScan size={14} className="text-fg-subtle" /> : hasNextPage ? <Button size="xs" variant="ghost" onClick={() => fetchNextPage()}>Load more</Button> : null}
        </div>
      </div>
      {split && detail}
    </div>
  );

  return (
    <div ref={box} className="relative flex min-h-0 flex-1 flex-col">
      <motion.div
        inert={pushed}
        initial={false}
        animate={{ opacity: pushed ? 0 : 1, x: pushed && !reduce ? -16 : 0 }}
        transition={spring}
        className="flex min-h-0 flex-1 flex-col gap-3"
      >
        {above}
        {q.isSuccess && !list.length && !filtered ? (
          empty
        ) : (
          <>
            {!q.isError && (
              <div className="flex shrink-0 items-center gap-2">
                <SearchInput className="min-w-28 flex-1" placeholder="Filter by path" value={filter.q} onChange={(v) => onFilter({ ...filter, q: v })} aria-label="Filter by path" />
                {/* As wide as its five segments; a pop-up select when the panel is too narrow for them. */}
                <div className="min-w-0 flex-[0_1_15rem]">
                  <FitSegmented<StatusFilter>
                    aria-label="Status"
                    value={filter.status}
                    onChange={(status) => onFilter({ ...filter, status })}
                    items={[
                      { value: "", label: "All" },
                      { value: "2xx", label: "2xx" },
                      { value: "4xx", label: "4xx" },
                      { value: "5xx", label: "5xx" },
                      { value: "failed", label: "Failed", title: "Kild could not reach the service, the sender left early, or a replay loop was stopped" },
                    ]}
                  />
                </div>
              </div>
            )}
            {dropped > 0 && (
              <Tip content="They reached the service but were not recorded: the recording queue (inspector.queue) or the project's data file (inspector.file.max_bytes) was full. Nothing was refused.">
                <p className="k-rise flex shrink-0 items-center gap-1.5 self-start rounded-full bg-warning/12 px-2.5 py-1 text-2xs text-fg">
                  <ShieldAlert size={12} className="text-warning" />
                  <span className="tabular">{dropped}</span> not recorded
                </p>
              </Tip>
            )}
            {rows}
          </>
        )}
      </motion.div>
      {/* One column (Android's list-detail, iOS navigation): the request covers the list, Back and Escape return to its row. */}
      <AnimatePresence initial={false}>
        {pushed && (
          <motion.div
            key="detail"
            initial={{ opacity: 0, x: reduce ? 0 : 32 }}
            animate={{ opacity: 1, x: 0 }}
            exit={{ opacity: 0, x: reduce ? 0 : 32, transition: { duration: 0.14 } }}
            transition={spring}
            className="absolute inset-0 flex min-h-0 flex-col gap-2"
            onKeyDown={(e) => {
              // Escape goes back one step; the panel closes on the next one.
              if (e.key !== "Escape" || e.defaultPrevented || (e.target as HTMLElement).closest("input, textarea, [role=dialog]")) return;
              e.preventDefault();
              back();
            }}
          >
            <div className="flex shrink-0 items-center gap-1">
              <Button autoFocus size="sm" variant="ghost" icon={ChevronLeft} className="-ml-1.5" onClick={back}>
                Requests
              </Button>
              <span className="flex-1" />
              <IconButton label="Newer request" icon={ChevronUp} size="icon-sm" disabled={at <= 0} onClick={() => setPicked(list[at - 1]!.id)} />
              <IconButton label="Older request" icon={ChevronDown} size="icon-sm" disabled={at < 0 || at >= list.length - 1} onClick={() => setPicked(list[at + 1]!.id)} />
            </div>
            {detail}
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

function StatusPill({ s, className }: { s: CaptureSummary; className?: string }) {
  const tone = statusTone(s);
  return <span className={cn("grid h-5 min-w-10 shrink-0 place-items-center rounded-[6px] px-1.5 font-mono text-[11px] font-semibold tabular", tonePill[tone], className)}>{statusLabel(s)}</span>;
}

function Row({ envId, s, active, opens, onPick, onKey, menu }: { envId: string; s: CaptureSummary; active: boolean; /** Picking it opens it over the list. */ opens: boolean; onPick(): void; onKey(e: KeyboardEvent): void; menu: () => MenuEntry[] }) {
  const fresh = useFresh(s.id);
  const reduce = useReduce();
  const spring = useSpring("bouncy");
  const onMenu = useContextMenu(menu);
  const path = rulePath(s.source);
  return (
    <motion.li
      layout={reduce ? false : "position"}
      initial={{ opacity: 0, y: reduce ? 0 : -8, scale: reduce ? 1 : 0.98 }}
      animate={{ opacity: 1, y: 0, scale: 1 }}
      exit={{ opacity: 0, transition: { duration: 0.12 } }}
      transition={spring}
      onContextMenu={onMenu}
    >
      <button
        id={`capture-${s.id}`}
        type="button"
        aria-current={active ? "true" : undefined}
        onClick={onPick}
        onKeyDown={onKey}
        onPointerEnter={() => void queryClient.prefetchQuery({ queryKey: inspectorKey.detail(s.id, false), queryFn: () => inspectorApi.get(envId, s.id), staleTime: 60_000 }).catch(() => undefined)}
        className={cn(
          "group flex h-12 w-full items-center gap-2.5 rounded-md px-2 text-left outline-none",
          "transition-[background-color,box-shadow] duration-[calc(500ms*var(--k-dur,1))] ease-out focus-visible:ring-2 focus-visible:ring-accent/60",
          active ? "bg-accent/[0.1]" : "hover:bg-tint/[0.04]",
          fresh && !active && "bg-accent/[0.06] shadow-[inset_2px_0_0_var(--color-accent)]",
        )}
      >
        <StatusPill s={s} />
        <span className="flex min-w-0 flex-1 flex-col">
          <span className="flex min-w-0 items-center gap-1.5 font-mono text-xs">
            <span className={cn("shrink-0 text-[11px] font-semibold", methodTone[s.method] ?? "text-fg-muted")}>{s.method}</span>
            <Tip content={path ? `Recorded by the rule ${path}` : s.target ? `Sent to ${s.target}` : s.path} disabled={!path && !s.target}>
              <span className="truncate text-fg">{s.path}</span>
            </Tip>
          </span>
          <span className="flex min-w-0 items-center gap-1.5 text-2xs text-fg-subtle tabular">
            <span className="shrink-0">
              {bytes(s.requestBytes)} · {s.durationMs} ms
            </span>
            {s.replay && (
              <span className="flex shrink-0 items-center gap-0.5 text-accent">
                <Repeat size={10} aria-hidden /> Replay
              </span>
            )}
            {s.truncated && (
              <span className="flex shrink-0 items-center gap-0.5 text-warning">
                <Scissors size={10} aria-hidden /> Body cut
              </span>
            )}
          </span>
        </span>
        <span className="min-w-[7ch] shrink-0 text-right text-2xs text-fg-subtle tabular">{ago(s.at)}</span>
        {opens && <ChevronRight size={14} aria-hidden className="-ml-1 shrink-0 text-fg-faint transition-transform duration-[calc(160ms*var(--k-dur,1))] ease-out group-hover:translate-x-0.5" />}
      </button>
    </motion.li>
  );
}

type View = "request" | "answer" | "compare";

function Detail({
  envId,
  s,
  list,
  view,
  onView,
  canEdit,
  canSend,
  curlBase,
  onDeleted,
}: {
  envId: string;
  s: CaptureSummary;
  list: CaptureSummary[];
  view: View;
  onView(v: View): void;
  canEdit: boolean;
  canSend: boolean;
  curlBase: string;
  onDeleted(): void;
}) {
  const [reveal, setReveal] = useState(false);
  const q = useCapture(envId, s.id, reveal);
  const d = q.data;
  const prev = previousOf(list, s.id);
  const masked = !!d && [...(d.requestHeaders ?? []), ...(d.query ?? [])].some((h) => h.masked);
  const more = (e: { clientX: number; clientY: number }) =>
    openContextMenu(e, () => captureMenu({ envId, s, list, canEdit, canSend, curlBase, onCompare: () => onView("compare"), onDeleted }));
  return (
    <div className="flex min-h-0 min-w-0 flex-1 flex-col rounded-[14px] bg-surface-2 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="flex items-center gap-2.5 px-3 pt-3">
        <StatusPill s={s} />
        <div className="min-w-0 flex-1">
          <div className="flex min-w-0 items-baseline gap-1.5 font-mono">
            <span className={cn("shrink-0 text-xs font-semibold", methodTone[s.method] ?? "text-fg-muted")}>{s.method}</span>
            <span className="truncate text-[13px] text-fg" title={s.path}>
              {s.path}
            </span>
          </div>
          <div className="truncate text-2xs text-fg-subtle tabular">
            {new Date(s.at).toLocaleTimeString()} · {s.durationMs} ms · {bytes(s.requestBytes)}
          </div>
        </div>
      </div>
      <div className="flex h-11 items-center gap-1 px-3">
        <Tip content={!canSend ? "Replaying needs Deploy on this environment" : d && !d.replayable ? d.notReplayable : "Send it again to the same service: signatures and credentials are left out"}>
          <span>
            <Button size="sm" variant="primary" icon={Repeat} disabled={!canSend || (!!d && !d.replayable)} onClick={() => openReplay({ envId, capture: s, pick: "same", canEdit })}>
              Replay…
            </Button>
          </span>
        </Tip>
        <Button size="sm" variant="ghost" icon={Send} disabled={!canSend || (!!d && !d.replayable)} onClick={() => openReplay({ envId, capture: s, pick: "other", canEdit })}>
          Replay to…
        </Button>
        <IconButton label="Copy as cURL" icon={FileCode2} size="icon-sm" onClick={() => copyCurl(envId, s, curlBase, reveal)} />
        <span className="flex-1" />
        {canEdit && (masked || reveal) && (
          <IconButton label={reveal ? "Hide secret values" : "Reveal secret values (audited)"} icon={reveal ? EyeOff : Eye} size="icon-sm" variant={reveal ? "secondary" : "ghost"} onClick={() => setReveal((r) => !r)} />
        )}
        <IconButton label="More actions" icon={MoreHorizontal} size="icon-sm" onClick={(e) => more(e)} />
      </div>
      <div className="flex h-10 items-center border-b border-line px-3 pb-2">
        <Segmented<View>
          aria-label="Show"
          size="sm"
          value={view}
          onChange={onView}
          items={[
            { value: "request", label: "Request" },
            { value: "answer", label: "Answer" },
            { value: "compare", label: "Compare", disabled: prev ? undefined : "No earlier recording to compare with" },
          ]}
        />
      </div>
      <div className="min-h-0 flex-1 overflow-y-auto px-3 pt-2 pb-4 [scrollbar-width:thin]" style={{ scrollbarGutter: "stable" }}>
        {q.isPending ? (
          <div className="flex flex-col gap-2 pt-1" aria-busy aria-label="Loading the recording">
            <Skeleton className="h-4 w-1/2" />
            <Skeleton className="h-24 w-full" />
            <Skeleton className="h-40 w-full" />
          </div>
        ) : q.isError || !d ? (
          <EmptyState icon={X} title="Couldn't load this recording" body={q.error instanceof Error ? q.error.message : "It may have aged out (inspector.keep.age)."} action={<Button onClick={() => q.refetch()}>Try again</Button>} />
        ) : view === "compare" && prev ? (
          <Compare envId={envId} older={prev} newer={d} />
        ) : (
          <Body d={d} view={view === "answer" ? "answer" : "request"} />
        )}
      </div>
    </div>
  );
}

function Notice({ tone, icon, children }: { tone: "warn" | "danger" | "info"; icon?: ReactNode; children: ReactNode }) {
  return (
    <div
      className={cn(
        "k-rise flex gap-2 rounded-md px-3 py-2 text-xs text-pretty",
        tone === "warn" ? "bg-warning/10 text-fg" : tone === "danger" ? "bg-danger/10 text-fg" : "bg-accent/[0.07] text-fg",
      )}
    >
      {icon}
      <div className="min-w-0 flex-1">{children}</div>
    </div>
  );
}

function Body({ d, view }: { d: CaptureDetail; view: "request" | "answer" }) {
  const answer = view === "answer";
  return (
    <div className="flex flex-col gap-4 pt-1">
      {!answer && d.error && <Notice tone="danger">{d.error}</Notice>}
      {!answer && d.signature && <SignatureNote d={d} />}
      {!answer && !d.replayable && d.notReplayable && (
        <Notice tone="warn" icon={<Lock size={14} className="mt-0.5 shrink-0 text-warning" />}>
          {d.notReplayable}
        </Notice>
      )}
      <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 text-xs">
        {answer ? (
          <>
            <Meta label="Status">{d.status || "none"}</Meta>
            <Meta label="Took">{d.durationMs} ms</Meta>
            <Meta label="Size">{bytes(d.responseBytes)}</Meta>
          </>
        ) : (
          <>
            {d.host && <Meta label="Host">{d.host}</Meta>}
            {d.remote && <Meta label="From">{d.remote}</Meta>}
            <Meta label="Received">{new Date(d.at).toLocaleString()}</Meta>
            {d.replayOf && <Meta label="Replay of">{d.replayOf}</Meta>}
            {d.target && <Meta label="Sent to">{d.target}</Meta>}
          </>
        )}
      </dl>
      {!answer && !!d.query?.length && <Table title="Query" rows={d.query} />}
      <Table title="Headers" rows={(answer ? d.responseHeaders : d.requestHeaders) ?? []} />
      <BodyView b={answer ? d.response : d.request} streamed={answer && d.streamed} />
      {!answer && !!d.forwards?.length && (
        <section className="flex flex-col gap-1.5">
          <h4 className="text-xs font-medium text-fg-muted">Forwards</h4>
          <ul className="flex flex-col gap-1 text-xs">
            {d.forwards.map((f) => (
              <li key={f.target} className="flex items-center gap-2 rounded-md bg-surface-3 px-2.5 py-1.5">
                <span className={cn("size-1.5 shrink-0 rounded-full", f.state === "done" ? "bg-live" : f.state === "failed" ? "bg-danger" : "bg-warning")} />
                <span className="min-w-0 flex-1 truncate font-mono">{f.target}</span>
                <span className="text-fg-subtle tabular">
                  {f.state === "pending" && f.nextAt ? `try ${f.attempts + 1} ${ago(f.nextAt).replace(" ago", "")}` : f.status ? f.status : f.state}
                </span>
                {f.error && (
                  <Tip content={f.error}>
                    <ShieldAlert size={12} className="text-danger" />
                  </Tip>
                )}
              </li>
            ))}
          </ul>
        </section>
      )}
    </div>
  );
}

/** A signed request: who signed it, and whether a replay will be refused for its age (the brief's table). */
function SignatureNote({ d }: { d: CaptureDetail }) {
  const sig = d.signature!;
  const [open, setOpen] = useState(false);
  const old = sig.timestamped && !!sig.toleranceSeconds && (sig.ageSeconds ?? 0) > sig.toleranceSeconds;
  return (
    <Notice tone={old ? "warn" : "info"} icon={<ShieldAlert size={14} className={cn("mt-0.5 shrink-0", old ? "text-warning" : "text-accent")} />}>
      <div>
        Signed by <b className="font-medium">{sig.provider}</b> ({sig.header}). {sig.note}{" "}
        <button type="button" className="text-accent underline-offset-2 hover:underline" onClick={() => setOpen((o) => !o)}>
          {open ? "Hide the windows" : "How long providers accept a signature"}
        </button>
      </div>
      <AnimatePresence initial={false}>
        {open && (
          <motion.table
            initial={{ opacity: 0, height: 0 }}
            animate={{ opacity: 1, height: "auto" }}
            exit={{ opacity: 0, height: 0 }}
            transition={{ type: "spring", duration: 0.3, bounce: 0.15 }}
            className="mt-2 w-full overflow-hidden text-left text-2xs"
          >
            <tbody>
              {signatureWindows.map((w) => (
                <tr key={w.provider} className="align-top">
                  <td className="py-0.5 pr-3 font-medium whitespace-nowrap">{w.provider}</td>
                  <td className="py-0.5 pr-3 whitespace-nowrap tabular">{w.window}</td>
                  <td className="py-0.5 text-fg-muted">{w.note}</td>
                </tr>
              ))}
            </tbody>
          </motion.table>
        )}
      </AnimatePresence>
    </Notice>
  );
}

function Meta({ label, children }: { label: string; children: ReactNode }) {
  return (
    <>
      <dt className="text-fg-subtle">{label}</dt>
      <dd className="min-w-0 truncate font-mono text-fg-muted">{children}</dd>
    </>
  );
}

function Table({ title, rows }: { title: string; rows: CaptureHeader[] }) {
  return (
    <section className="flex flex-col gap-1.5">
      <h4 className="text-xs font-medium text-fg-muted">
        {title} <span className="text-fg-subtle tabular">{rows.length}</span>
      </h4>
      {rows.length ? (
        <table className="w-full table-fixed text-left font-mono text-[11px]">
          <tbody>
            {rows.map((h, i) => (
              <HeaderRow key={`${h.name}-${i}`} h={h} />
            ))}
          </tbody>
        </table>
      ) : (
        <p className="text-xs text-fg-subtle">None</p>
      )}
    </section>
  );
}

function HeaderRow({ h }: { h: CaptureHeader }) {
  const menu = useContextMenu(() => [
    { kind: "item", label: "Copy value", icon: Copy, disabled: h.masked ? "Masked: Reveal first (needs Edit)" : false, onSelect: () => void copy(h.value, h.name) },
    { kind: "item", label: "Copy name", icon: Hash, onSelect: () => void copy(h.name, "header name") },
  ]);
  return (
    <tr className="group align-top hover:bg-tint/[0.03]" onContextMenu={menu}>
      <td className="w-[38%] truncate py-0.5 pr-3 text-fg-subtle" title={h.name}>
        {h.name}
      </td>
      <td className={cn("py-0.5 break-all", h.masked ? "text-fg-subtle" : "text-fg")}>
        {h.masked && <Lock size={10} className="mr-1 inline align-[-1px]" />}
        {h.value}
      </td>
    </tr>
  );
}

function BodyView({ b, streamed }: { b: CaptureBody; streamed: boolean }) {
  const max = useSetting("ui.inspector.body_max_chars");
  const text = useMemo(() => bodyText(b, true), [b]);
  const shown = text.length > max ? text.slice(0, max) : text;
  return (
    <section className="flex flex-col gap-1.5">
      <h4 className="flex items-center gap-2 text-xs font-medium text-fg-muted">
        Body
        <span className="font-normal text-fg-subtle tabular">
          {bytes(b.size)}
          {b.encoding ? ` · ${b.encoding}${b.decoded ? ", shown decoded" : ""}` : ""}
          {b.kind !== "empty" && b.kind !== "text" ? ` · ${b.kind}` : ""}
        </span>
        <span className="flex-1" />
        {b.kind !== "empty" && <IconButton label="Copy body" icon={Copy} size="icon-sm" onClick={() => copy(bodyText(b), "body")} />}
      </h4>
      {b.truncated && (
        <Notice tone="warn" icon={<Scissors size={14} className="mt-0.5 shrink-0 text-warning" />}>
          Kept the first {bytes(b.kept)} of {bytes(b.size)} (inspector.body.max_bytes). The service got all of it.
        </Notice>
      )}
      {b.note && <p className="text-xs text-pretty text-fg-muted">{b.note}</p>}
      {streamed ? (
        <p className="text-xs text-fg-subtle">A stream (server-sent events): passed on as it came, not kept.</p>
      ) : b.kind === "empty" ? (
        <p className="text-xs text-fg-subtle">Empty</p>
      ) : b.kind === "multipart" ? (
        <div className="flex flex-col gap-1.5">
          {(b.parts ?? []).map((p, i) => (
            <div key={i} className="rounded-md bg-surface-3 p-2">
              <div className="mb-1 font-mono text-2xs text-fg-subtle">
                {p.name}
                {p.filename ? ` · ${p.filename}` : ""}
                {p.contentType ? ` · ${p.contentType}` : ""} · {bytes(p.size)}
              </div>
              <pre className="overflow-auto font-mono text-[11px] whitespace-pre-wrap break-all text-fg">{p.text ?? p.base64}</pre>
            </div>
          ))}
        </div>
      ) : (
        <pre className="min-h-16 rounded-md bg-surface-3 p-3 font-mono text-[11px] leading-[1.55] whitespace-pre-wrap break-all text-fg [scrollbar-width:thin]">
          {shown}
          {shown.length < text.length && <span className="text-fg-subtle">{`\n… ${text.length - shown.length} more characters (ui.inspector.body_max_chars). Copy body copies all of them.`}</span>}
        </pre>
      )}
    </section>
  );
}

function Compare({ envId, older, newer }: { envId: string; older: CaptureSummary; newer: CaptureDetail }) {
  const q = useCapture(envId, older.id, false);
  const rows = useMemo(() => (q.data ? compare(q.data, newer) : []), [q.data, newer]);
  if (q.isPending)
    return (
      <div className="flex flex-col gap-1 pt-1" aria-busy aria-label="Loading the earlier recording">
        {[0, 1, 2, 3].map((i) => (
          <Skeleton key={i} className="h-4 w-full" />
        ))}
      </div>
    );
  if (!q.data) return <EmptyState icon={X} title="Couldn't load the earlier recording" body="It may have aged out (inspector.keep.age)." />;
  const changed = rows.filter((r) => r.type !== "context").length;
  return (
    <div className="flex flex-col gap-2 pt-1">
      <p className="text-xs text-fg-muted">
        Against {older.method} {older.path} from {ago(older.at)} · <span className="tabular">{changed}</span> changed line{changed === 1 ? "" : "s"}
      </p>
      <pre className="overflow-auto rounded-md bg-surface-3 py-2 font-mono text-[11px] leading-[1.55] [scrollbar-width:thin]">
        {rows.map((r, i) => (
          <div key={i} className={cn("px-3 whitespace-pre-wrap break-all", r.type === "added" ? "bg-live/12 text-fg" : r.type === "removed" ? "bg-danger/12 text-fg" : "text-fg-muted")}>
            <span className="mr-2 inline-block w-2 text-fg-subtle select-none">{r.type === "added" ? "+" : r.type === "removed" ? "-" : " "}</span>
            {r.text}
          </div>
        ))}
      </pre>
    </div>
  );
}

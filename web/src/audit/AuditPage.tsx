// /audit — the audit log (docs/25-teams.md "Audit log", OXU-640).
//
// A filter bar whose every value lives in the URL (shareable links), a
// virtualised list of fixed-height rows paged back by the seq cursor, a live
// "N new" pill fed by the audit topic that never moves the scroll, an entry
// sheet with the before/after diff, CSV/JSONL export of the current filters,
// and the hash-chain integrity check.
// Patterns: Cloudflare's audit log v2 (detail sidebar, JSON view, infinite
// scroll), SigNoz (CSV/JSONL export with a row cap) and WorkOS (pivot on actor
// / action / target, say when the range reaches past retention).
import { useInfiniteQuery, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate } from "@tanstack/react-router";
import { useVirtualizer } from "@tanstack/react-virtual";
import { ArrowLeft, ArrowUp, Braces, CalendarArrowDown, CalendarArrowUp, Download, ExternalLink, FileSpreadsheet, FileText, Filter, Hash, Link2, Lock, MoreHorizontal, PanelRightOpen, ScrollText, Settings2, ShieldCheck, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useCallback, useEffect, useRef, useState, type KeyboardEvent } from "react";
import { api, ApiError } from "@/api/api";
import { projectsQuery, sessionQuery } from "@/api/queries";
import { auditRoute } from "@/app/router";
import { setAppContext } from "@/app/context";
import type { LiveEvent } from "@/live/client";
import { parseJsonBytes } from "@/live/frames";
import { useTopic } from "@/live/LiveProvider";
import { ago } from "@/lib/format";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { ProblemCard, problemOf } from "@/tokens/parts";
import { AutocompleteInput } from "@/ui/autocomplete";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { useSetting } from "@/settings/store";
import { EmptyState } from "@/ui/empty-state";
import { SearchInput } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerScan } from "@/ui/spinners";
import { Tip } from "@/ui/tooltip";
import { auditApi, type AuditPage as Page } from "./api";
import { Detail } from "./Detail";
import {
  actionSuggestions,
  AUDIT_UI,
  beyondRetention,
  familyOf,
  filterOf,
  fullTime,
  humanDuration,
  isFiltered,
  KINDS,
  matches,
  RANGES,
  shortTime,
  targetLink,
  type ActorKind,
  type AuditEntry,
  type AuditFilter,
  type AuditSearch,
  type ExportFormat,
  type RangePreset,
  type TargetLink,
} from "./logic";
import { ActionPill, actorLabel, Avatar, useNow } from "./parts";
import { VerifyDialog, type VerifyState } from "./Verify";

const ANY = "*";
const grid = "grid grid-cols-[84px_minmax(0,210px)_minmax(0,220px)_minmax(0,1fr)_116px_28px] items-center gap-3";
const RANGE_LABEL: Record<RangePreset, string> = { "1h": "Last hour", "24h": "Last 24 hours", "7d": "Last 7 days", "30d": "Last 30 days", "90d": "Last 90 days" };

/** The audit.* server settings shown on the page (values from GET /v1/settings, shared with the Settings screen's cache). */
function useAuditSettings() {
  const q = useQuery({ queryKey: ["settings"], queryFn: () => api.settings(), staleTime: 60_000, retry: false });
  const num = (key: string): number | undefined => {
    const v = q.data?.values.find((x) => x.key === key)?.value ?? q.data?.defs.find((d) => d.key === key)?.default;
    return typeof v === "number" ? v : undefined;
  };
  return { retention: num("audit.retention.age"), maxRows: num("audit.export.max_rows") };
}

export function AuditPage() {
  "use no memo"; // @tanstack/react-virtual returns a mutable instance the React Compiler must not memoise
  const search = auditRoute.useSearch();
  const navigate = useNavigate({ from: auditRoute.fullPath });
  const qc = useQueryClient();
  useEffect(() => setAppContext({ view: "settings", selection: [] }), []);

  const filter = filterOf(search);
  const filterKey = JSON.stringify(filter);
  const role = useQuery(sessionQuery).data?.user.role;
  const admin = role === "owner" || role === "admin";
  const needWorkspace = role !== undefined && !admin && !filter.workspaceId;
  const { retention, maxRows } = useAuditSettings();
  const now = useNow();

  const set = useCallback((patch: Partial<AuditSearch>, push = false) => void navigate({ search: (s: AuditSearch) => ({ ...s, ...patch }), replace: !push }), [navigate]);

  // ---- data ----
  const queryKey = ["audit", "list", filterKey] as const;
  const q = useInfiniteQuery({
    queryKey,
    queryFn: ({ pageParam }) => auditApi.list(filter, pageParam || undefined),
    initialPageParam: "",
    getNextPageParam: (last: Page) => last.next,
    enabled: role !== undefined && !needWorkspace,
    retry: (n, err) => !(err instanceof ApiError && err.status >= 400 && err.status < 500) && n < 2,
  });
  const rows = q.data?.pages.flatMap((p) => p.items) ?? [];
  const users = useQuery({ queryKey: ["audit", "users"], queryFn: () => auditApi.users(), enabled: admin, staleTime: 60_000, retry: false }).data;
  const workspaces = useQuery({ queryKey: ["audit", "workspaces"], queryFn: () => auditApi.workspaces(), staleTime: 60_000, retry: false }).data;
  const projects = useQuery(projectsQuery).data?.projects;

  // ---- live: count new matching entries; the list only changes when the pill is pressed ----
  const [fresh, setFresh] = useState({ key: filterKey, n: 0 });
  const freshN = fresh.key === filterKey ? fresh.n : 0;
  const onLive = (ev: LiveEvent) => {
    if (ev.kind !== "audit.recorded" || ev.payload.case !== "json") return;
    const e = parseJsonBytes<AuditEntry>(ev.payload.value);
    if (matches(e, filter) && !rows.some((r) => r.id === e.id)) setFresh((f) => ({ key: filterKey, n: (f.key === filterKey ? f.n : 0) + 1 }));
  };
  useTopic(admin ? "audit" : null, onLive);

  // ---- virtual list ----
  const rowHeight = useSetting("ui.audit.row_height");
  const scroller = useRef<HTMLDivElement>(null);
  const extra = q.hasNextPage || rows.length ? 1 : 0; // the footer row (loading more / start of the log)
  // oxlint-disable-next-line react/incompatible-library -- the component opts out of the compiler ("use no memo" above)
  const v = useVirtualizer({
    count: rows.length + extra,
    getScrollElement: () => scroller.current,
    estimateSize: () => rowHeight,
    overscan: 12,
    getItemKey: (i) => rows[i]?.id ?? "footer",
  });
  useEffect(() => v.measure(), [rowHeight, v]); // ui.audit.row_height changed: drop cached sizes
  const items = v.getVirtualItems();
  const lastIndex = items.at(-1)?.index ?? 0;
  useEffect(() => {
    if (q.hasNextPage && !q.isFetchingNextPage && !q.isError && lastIndex >= rows.length - AUDIT_UI.prefetchRows) void q.fetchNextPage();
  }, [lastIndex, rows.length, q]);

  const showNew = () => {
    setFresh({ key: filterKey, n: 0 });
    scroller.current?.scrollTo({ top: 0 });
    void qc.resetQueries({ queryKey });
  };

  // ---- the open entry ----
  const openIdx = search.entry ? rows.findIndex((r) => r.id === search.entry) : -1;
  const open = (e: AuditEntry) => set({ entry: e.id }, true);
  const step = (dir: 1 | -1) => {
    const next = rows[openIdx + dir];
    if (!next) return;
    v.scrollToIndex(openIdx + dir, { align: "auto" });
    set({ entry: next.id });
  };
  const goTarget = (l: TargetLink) => void navigate(l as Parameters<typeof navigate>[0]);

  // ---- verify ----
  const [verify, setVerify] = useState<VerifyState>(null);
  const runVerify = () =>
    auditApi.verify().then(
      (result) => setVerify({ result }),
      (err) => setVerify({ problem: problemOf(err) }),
    );
  const verifyOnOpen = useRef(search.verify);
  useEffect(() => {
    if (!verifyOnOpen.current || !admin) return;
    verifyOnOpen.current = undefined;
    set({ verify: undefined });
    void runVerify();
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- once, when the palette opened the page with ?verify=1
  }, [admin]);

  // ---- export ----
  const doExport = (format: ExportFormat) => void auditApi.download(filter, format);
  const exportEntries = (): MenuEntry[] => {
    const why = needWorkspace ? "Pick a workspace first" : false;
    return [
      { kind: "label", label: `${isFiltered(filter) ? "Matching the filters" : "Every entry"} · up to ${maxRows ? maxRows.toLocaleString() : "the server's limit of"} rows` },
      { kind: "item", label: "CSV (spreadsheets)", icon: FileSpreadsheet, disabled: why, onSelect: () => doExport("csv") },
      { kind: "item", label: "JSON Lines (SIEM, scripts)", icon: FileText, disabled: why, onSelect: () => doExport("jsonl") },
      { kind: "separator" },
      { kind: "item", label: "Copy export link (JSONL)", icon: Link2, disabled: why, onSelect: () => void copy(new URL(`/v1/audit/export?${new URLSearchParams({ ...apiQueryRecord(filter), format: "jsonl" })}`, location.origin).href, "export link") },
      { kind: "item", label: "Change the row limit…", icon: Settings2, onSelect: () => void navigate({ to: "/settings", search: { section: "audit.export" } }) },
    ];
  };

  // ---- names ----
  const names = {
    workspace: (id: string) => workspaces?.find((w) => w.id === id)?.name,
    project: (id: string) => projects?.find((p) => p.id === id)?.name,
  };
  const seenActions = [...new Set(rows.map((r) => r.action))];

  const rowMenu = (e: AuditEntry): MenuEntry[] => {
    const link = targetLink(e);
    const fam = familyOf(e.action);
    return [
      { kind: "item", label: "Open details", icon: PanelRightOpen, shortcut: ["enter"], onSelect: () => open(e) },
      { kind: "separator" },
      { kind: "item", label: `Only ${actorLabel(e)}`, icon: Filter, disabled: e.actorId ? false : "System entries have no user to filter by", onSelect: () => set({ actor: e.actorId }) },
      { kind: "item", label: `Only ${KINDS[e.actorKind as ActorKind]}`, icon: Filter, onSelect: () => set({ actorKind: e.actorKind as ActorKind }) },
      { kind: "item", label: `Only ${e.action}`, icon: Filter, onSelect: () => set({ action: e.action }) },
      { kind: "item", label: `Only ${fam}.*`, icon: Filter, onSelect: () => set({ action: `${fam}.*` }) },
      {
        kind: "item",
        label: `Only this ${e.targetKind || "target"}`,
        icon: Filter,
        disabled: e.targetId ? false : "This entry has no target",
        onSelect: () => set({ targetKind: e.targetKind, target: e.targetId }),
      },
      { kind: "item", label: "Show from here", icon: CalendarArrowUp, onSelect: () => set({ since: e.time, range: undefined }) },
      { kind: "item", label: "Show until here", icon: CalendarArrowDown, onSelect: () => set({ until: e.time, range: undefined }) },
      { kind: "separator" },
      { kind: "item", label: "Open target", icon: ExternalLink, disabled: link ? false : `A ${e.targetKind || "target"} has no page to open`, onSelect: () => link && goTarget(link) },
      { kind: "item", label: "Copy entry id", icon: Hash, onSelect: () => void copy(e.id, "entry id") },
      { kind: "item", label: "Copy as JSON", icon: Braces, onSelect: () => void copy(JSON.stringify(e, null, 2), "entry as JSON") },
      { kind: "item", label: "Copy link", icon: Link2, onSelect: () => void copy(new URL(`/audit?${new URLSearchParams({ ...apiQueryRecord(filter), entry: e.id })}`, location.origin).href, "link to this entry") },
    ];
  };

  // ---- keyboard: ↑/↓ between rows, Enter opens ----
  const onRowKey = (ev: KeyboardEvent<HTMLDivElement>, i: number, e: AuditEntry) => {
    if (ev.key === "Enter" || ev.key === " ") return (ev.preventDefault(), open(e));
    const d = ev.key === "ArrowDown" ? 1 : ev.key === "ArrowUp" ? -1 : 0;
    if (!d || !rows[i + d]) return;
    ev.preventDefault();
    v.scrollToIndex(i + d, { align: "auto" });
    requestAnimationFrame(() => scroller.current?.querySelector<HTMLElement>(`[data-row="${i + d}"]`)?.focus());
  };

  const retentionText = retention === undefined ? undefined : humanDuration(retention);
  const empty = q.isSuccess && !rows.length;

  return (
    <div className="mx-auto flex h-full max-w-6xl flex-col px-2 pt-4 pb-4">
      <div className="mb-3 flex items-center gap-3">
        <IconButton label="Back to settings" icon={ArrowLeft} onClick={() => navigate({ to: "/settings" })} />
        <h1 className="font-display text-2xl font-semibold">Audit log</h1>
        <span className="flex items-center gap-1 text-xs text-fg-subtle">
          <Lock size={11} aria-hidden />
          Append-only, hash-chained
          {retentionText && (
            <>
              {" · kept "}
              {retentionText}
              <Link to="/settings" search={{ section: "audit.retention" }} className="k-ring ml-1 rounded-[4px] text-fg-muted underline decoration-line-strong underline-offset-2 outline-none hover:text-fg">
                Change
              </Link>
            </>
          )}
        </span>
        <span className="flex-1" />
        <Tip content={admin ? "Check every entry's hash and link" : "Only instance admins can check the whole chain"}>
          <span>
            <Button size="sm" icon={ShieldCheck} disabled={!admin} onClick={runVerify}>
              Verify integrity
            </Button>
          </span>
        </Tip>
        <DropdownMenu
          align="end"
          entries={exportEntries()}
          trigger={
            <Button size="sm" icon={Download}>
              Export
            </Button>
          }
        />
      </div>

      <FilterBar filter={filter} set={set} admin={admin} users={users} rows={rows} workspaces={workspaces} projects={projects} seenActions={seenActions} needWorkspace={needWorkspace} />

      <div className="relative mt-2 flex min-h-0 flex-1 flex-col overflow-hidden rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]">
        <div className={cn(grid, "h-8 shrink-0 border-b border-line px-4 text-2xs text-fg-subtle")}>
          <span>Time</span>
          <span>Actor</span>
          <span>Action</span>
          <span>Target</span>
          <span>Address</span>
          <span />
        </div>
        <NewPill n={freshN} onClick={showNew} />
        {needWorkspace ? (
          <EmptyState
            icon={ScrollText}
            title="Pick a workspace you administer"
            body="Instance admins read the whole log; workspace admins read their own workspace's entries. Choose one in the workspace filter above."
          />
        ) : q.isPending ? (
          <SkeletonRows />
        ) : q.isError && !rows.length ? (
          <ErrorState err={q.error} onRetry={() => q.refetch()} />
        ) : empty ? (
          <EmptyState
            icon={ScrollText}
            title={isFiltered(filter) ? "No entries match" : "Nothing recorded yet"}
            body={
              isFiltered(filter)
                ? `Nothing in the log matches these filters${retentionText && beyondRetention(filter, retention ?? 0, now) ? `; entries older than ${retentionText} have been pruned` : ""}. Loosen a filter or widen the time range.`
                : "Kild records security-relevant actions here: sign-ins, member and invite changes, SSO, tokens, deletions and exports."
            }
            action={
              isFiltered(filter) && (
                <Button size="sm" icon={X} onClick={() => navigate({ search: {}, replace: true })}>
                  Clear filters
                </Button>
              )
            }
          />
        ) : (
          <div ref={scroller} className="min-h-0 flex-1 overflow-y-auto" style={{ scrollbarGutter: "stable" }}>
            <div className="relative w-full" style={{ height: v.getTotalSize() }}>
              {items.map((it) => {
                const e = rows[it.index];
                return (
                  <div key={it.key} className="absolute inset-x-0 top-0" style={{ height: rowHeight, transform: `translateY(${it.start}px)` }}>
                    {e ? (
                      <Row e={e} i={it.index} now={now} selected={e.id === search.entry} onOpen={() => open(e)} onKey={(ev) => onRowKey(ev, it.index, e)} menu={() => rowMenu(e)} />
                    ) : (
                      <Footer loading={q.isFetchingNextPage || q.hasNextPage} error={q.isError ? q.error : null} onRetry={() => q.fetchNextPage()} retention={retentionText} count={rows.length} />
                    )}
                  </div>
                );
              })}
            </div>
          </div>
        )}
      </div>

      <Detail
        open={!!search.entry}
        entry={rows[openIdx]}
        missingId={search.entry}
        onClose={() => set({ entry: undefined })}
        onStep={step}
        canStep={{ newer: openIdx > 0, older: openIdx >= 0 && openIdx < rows.length - 1 }}
        names={names}
        onFilterActor={(e) => set({ actor: e.actorId, entry: undefined })}
        onOpenTarget={goTarget}
      />
      <VerifyDialog state={verify} onClose={() => setVerify(null)} retention={retentionText} onExport={() => doExport("jsonl")} />
    </div>
  );
}

/** The filter as plain query values (for copied links). */
function apiQueryRecord(f: AuditFilter): Record<string, string> {
  return Object.fromEntries(Object.entries(f).filter(([, v]) => typeof v === "string")) as Record<string, string>;
}

// ---------------------------------------------------------------- filter bar

/** Local text that reaches the URL after AUDIT_UI.typeDebounce, and follows the URL when it changes elsewhere (a context menu). */
function useDraft(url: string | undefined, commit: (v: string | undefined) => void): [string, (v: string) => void] {
  const [draft, setDraft] = useState({ url, text: url ?? "" });
  const text = draft.url === url ? draft.text : (url ?? "");
  if (draft.url !== url && draft.text !== text) setDraft({ url, text });
  const timer = useRef<ReturnType<typeof setTimeout>>(undefined);
  useEffect(() => () => clearTimeout(timer.current), []);
  const change = (v: string) => {
    setDraft({ url, text: v });
    clearTimeout(timer.current);
    timer.current = setTimeout(() => commit(v.trim() || undefined), AUDIT_UI.typeDebounce);
  };
  return [text, change];
}

interface FilterBarProps {
  filter: AuditFilter;
  set(patch: Partial<AuditSearch>): void;
  admin: boolean;
  users?: { id: string; name: string; email: string }[];
  rows: AuditEntry[];
  workspaces?: { id: string; name: string }[];
  projects?: { id: string; name: string }[];
  seenActions: string[];
  needWorkspace: boolean;
}

function FilterBar({ filter, set, admin, users, rows, workspaces, projects, seenActions, needWorkspace }: FilterBarProps) {
  const [q, setQ] = useDraft(filter.q, (v) => set({ q: v }));
  const [action, setAction] = useDraft(filter.action, (v) => set({ action: v }));

  // People: everyone (admins), else whoever appears in the loaded entries; the current actor is always offered.
  const people = new Map<string, string>();
  for (const u of users ?? []) people.set(u.id, u.email || u.name);
  for (const r of rows) if (r.actorId && !people.has(r.actorId)) people.set(r.actorId, r.actorName || r.actorId);
  if (filter.actor && !people.has(filter.actor)) people.set(filter.actor, filter.actor);

  const custom = filter.since || filter.until;
  const chips: { label: string; clear: Partial<AuditSearch> }[] = [];
  if (filter.actorKind) chips.push({ label: KINDS[filter.actorKind], clear: { actorKind: undefined } });
  if (filter.targetKind || filter.target) chips.push({ label: `${filter.targetKind ?? "target"}: ${rows.find((r) => r.targetId === filter.target)?.targetName ?? filter.target ?? "any"}`, clear: { targetKind: undefined, target: undefined } });
  if (custom) chips.push({ label: `${filter.since ? shortTime(filter.since) : "…"} → ${filter.until ? shortTime(filter.until) : "now"}`, clear: { since: undefined, until: undefined } });

  return (
    <div className="flex flex-wrap items-center gap-2">
      <SearchInput value={q} onChange={setQ} placeholder="Search action, target, email, IP…" aria-label="Search the audit log" className="w-52" />
      <AutocompleteInput value={action} onChange={setAction} items={actionSuggestions(action, seenActions)} mono placeholder="action, e.g. member.*" aria-label="Action" className="w-40" />
      <Select<string>
        aria-label="Actor"
        value={filter.actor ?? ANY}
        onChange={(v) => set({ actor: v === ANY ? undefined : v })}
        items={[{ value: ANY, label: "Anyone" }, ...[...people].map(([id, label]) => ({ value: id, label }))]}
        className="w-40"
      />
      <Select<string>
        aria-label="Workspace"
        value={filter.workspaceId ?? (needWorkspace ? null : ANY)}
        placeholder="Pick a workspace"
        onChange={(v) => set({ workspaceId: v === ANY ? undefined : v })}
        items={[...(admin ? [{ value: ANY, label: "All workspaces" }] : []), ...(workspaces ?? []).map((w) => ({ value: w.id, label: w.name }))]}
        className={cn("w-36", needWorkspace && "shadow-[0_0_0_1px_var(--color-accent)]")}
      />
      <Select<string>
        aria-label="Project"
        value={filter.projectId ?? ANY}
        onChange={(v) => set({ projectId: v === ANY ? undefined : v })}
        items={[{ value: ANY, label: "All projects" }, ...(projects ?? []).map((p) => ({ value: p.id, label: p.name }))]}
        className="w-36"
      />
      <Select<string>
        aria-label="Time range"
        value={custom ? "custom" : (filter.range ?? ANY)}
        onChange={(v) => v !== "custom" && set({ range: v === ANY ? undefined : (v as RangePreset), since: undefined, until: undefined })}
        items={[{ value: ANY, label: "All time" }, ...RANGES.map((r) => ({ value: r, label: RANGE_LABEL[r] })), ...(custom ? [{ value: "custom", label: "Custom range" }] : [])]}
        className="w-36"
      />
      <AnimatePresence initial={false} mode="popLayout">
        {chips.map((c) => (
          <Chip key={c.label} label={c.label} onClear={() => set(c.clear)} />
        ))}
      </AnimatePresence>
      <Button size="sm" variant="ghost" icon={X} className={cn("ml-auto", !isFiltered(filter) && "invisible")} onClick={() => set({ actor: undefined, actorKind: undefined, action: undefined, targetKind: undefined, target: undefined, workspaceId: needWorkspace ? filter.workspaceId : undefined, projectId: undefined, range: undefined, since: undefined, until: undefined, q: undefined })}>
        Clear
      </Button>
    </div>
  );
}

function Chip({ label, onClear }: { label: string; onClear(): void }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <motion.span
      layout
      initial={{ opacity: 0, scale: reduce ? 1 : 0.8 }}
      animate={{ opacity: 1, scale: 1 }}
      exit={{ opacity: 0, scale: reduce ? 1 : 0.8 }}
      transition={spring}
      className="inline-flex h-7 items-center gap-1 rounded-full bg-accent/12 pr-1 pl-2.5 text-xs text-accent"
    >
      <span className="max-w-56 truncate tabular">{label}</span>
      <button type="button" aria-label={`Remove ${label}`} onClick={onClear} className="k-ring grid size-5 place-items-center rounded-full outline-none transition-[background-color,scale] duration-150 hover:bg-accent/20 active:scale-90">
        <X size={11} strokeWidth={2.4} />
      </button>
    </motion.span>
  );
}

// ---------------------------------------------------------------- rows

function Row({ e, i, now, selected, onOpen, onKey, menu }: { e: AuditEntry; i: number; now: number; selected: boolean; onOpen(): void; onKey(ev: KeyboardEvent<HTMLDivElement>): void; menu(): MenuEntry[] }) {
  const onMenu = useContextMenu(menu);
  return (
    <div
      // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a <button> can't hold the row's own "More" button; Enter/Space open it like one
      role="button"
      tabIndex={0}
      data-row={i}
      aria-label={`${e.action} by ${actorLabel(e)}, ${ago(e.time, now)}`}
      onClick={onOpen}
      onKeyDown={onKey}
      onContextMenu={onMenu}
      className={cn(
        grid,
        "group h-full cursor-default border-b border-line/60 px-4 outline-none transition-[background-color] duration-150 hover:bg-tint/[0.025] focus-visible:bg-tint/[0.04] focus-visible:shadow-[inset_2px_0_0_var(--color-accent)]",
        selected && "bg-accent/8 hover:bg-accent/10",
      )}
    >
      <Tip content={`${fullTime(e.time)} · #${e.seq}`}>
        <span className="truncate text-xs text-fg-muted tabular">{ago(e.time, now)}</span>
      </Tip>
      <span className="flex min-w-0 items-center gap-2">
        <Avatar e={e} />
        <span className="truncate text-[13px] text-fg">{actorLabel(e)}</span>
      </span>
      <span className="min-w-0">
        <ActionPill action={e.action} />
      </span>
      <span className="flex min-w-0 items-center gap-2">
        {e.targetKind && <span className="shrink-0 rounded-full bg-tint/[0.06] px-1.5 text-[10px] leading-4 text-fg-subtle">{e.targetKind}</span>}
        <span className="truncate text-[13px] text-fg-muted">{e.targetName || e.targetId}</span>
      </span>
      <span className="truncate font-mono text-[11px] text-fg-subtle tabular" title={e.userAgent}>
        {e.ip}
      </span>
      <span className="flex justify-end opacity-0 transition-opacity duration-150 group-hover:opacity-100 group-focus-visible:opacity-100">
        <IconButton
          label="More"
          icon={MoreHorizontal}
          size="icon-sm"
          onClick={(ev) => {
            ev.stopPropagation();
            openContextMenu({ clientX: ev.clientX, clientY: ev.clientY, currentTarget: ev.currentTarget }, menu());
          }}
        />
      </span>
    </div>
  );
}

function Footer({ loading, error, onRetry, retention, count }: { loading: boolean; error: unknown; onRetry(): void; retention?: string; count: number }) {
  return (
    <div className="flex h-full items-center justify-center gap-2 text-xs text-fg-subtle">
      {error ? (
        <>
          <span className="text-crashed">Couldn't load older entries: {problemOf(error).why}</span>
          <Button size="xs" onClick={onRetry}>
            Retry
          </Button>
        </>
      ) : loading ? (
        <>
          <SpinnerScan size={14} />
          Loading older entries…
        </>
      ) : (
        <span className="tabular">
          {count.toLocaleString()} {count === 1 ? "entry" : "entries"} · start of the log{retention ? ` (entries older than ${retention} are pruned)` : ""}
        </span>
      )}
    </div>
  );
}

function SkeletonRows() {
  return (
    <div aria-busy className="flex-1 overflow-hidden">
      {Array.from({ length: 10 }, (_, i) => (
        <div key={i} className={cn(grid, "border-b border-line/60 px-4")} style={{ height: AUDIT_UI.rowHeight }}>
          <Skeleton className="h-3.5 w-14" />
          <span className="flex items-center gap-2">
            <Skeleton className="size-5 rounded-full" />
            <Skeleton className="h-3.5 w-28" />
          </span>
          <Skeleton className="h-5 w-32 rounded-full" />
          <Skeleton className="h-3.5 w-40" />
          <Skeleton className="h-3.5 w-20" />
          <span />
        </div>
      ))}
    </div>
  );
}

/** Floats over the list's top edge, so it never pushes rows. */
function NewPill({ n, onClick }: { n: number; onClick(): void }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <div className="pointer-events-none absolute inset-x-0 top-10 z-10 flex justify-center">
      <AnimatePresence>
        {n > 0 && (
          <motion.button
            type="button"
            onClick={onClick}
            initial={{ opacity: 0, y: reduce ? 0 : -10, scale: reduce ? 1 : 0.9 }}
            animate={{ opacity: 1, y: 0, scale: 1 }}
            exit={{ opacity: 0, y: reduce ? 0 : -10, scale: reduce ? 1 : 0.9 }}
            transition={spring}
            whileTap={{ scale: 0.96 }}
            className="k-ring pointer-events-auto inline-flex h-7 items-center gap-1.5 rounded-full bg-fg px-3 text-xs font-medium text-bg shadow-float outline-none"
          >
            <ArrowUp size={13} strokeWidth={2.4} />
            <span className="tabular">
              {n} new {n === 1 ? "entry" : "entries"}
            </span>
          </motion.button>
        )}
      </AnimatePresence>
    </div>
  );
}

function ErrorState({ err, onRetry }: { err: unknown; onRetry(): void }) {
  if (err instanceof ApiError && err.status === 403)
    return (
      <EmptyState
        icon={Lock}
        title="The audit log is for admins"
        body={
          <>
            Instance admins read every entry; a workspace admin reads their own workspace's entries by picking it in the workspace filter. Ask the instance owner to make you an admin (Team › Members › Role), or a workspace admin to give you the admin role there.
            {err.detail && <span className="mt-2 block text-xs text-fg-subtle">Server: {err.detail}</span>}
          </>
        }
      />
    );
  return (
    <div className="p-3">
      <ProblemCard problem={problemOf(err)} actions={<Button size="sm" onClick={onRetry}>Retry</Button>} />
    </div>
  );
}


// The list of errors with its filters, bulk bar and keys, for the page of a
// project and the panel of a service. Whoever draws it keeps the filters (the
// page in the address).
//
// Research: Sentry's issue stream (states, resolve in the next release, ignore
// until: https://docs.sentry.io/product/issues/states-triage/), Google Error
// Reporting (a bar chart, count and "seen in" per group:
// https://cloud.google.com/error-reporting/docs/viewing-errors), Linear's and
// GitHub's list keys as in our inbox, and X's "n new posts" button: what comes
// in never moves what someone reads.
//
// Keys: arrows (j, k) move, Shift extends, Space or x selects, Enter (o) opens,
// e resolves, i ignores, a assigns to you, Delete deletes, Ctrl+A, Escape.
import { ArrowUp, Bug, Check, CheckCheck, EyeOff, FilterX, Merge, RotateCcw, Trash2, UserRoundCheck, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useEffectEvent, useRef, useState, type MouseEvent } from "react";
import type { Environment, Resource } from "@/api/types";
import { Problem } from "@/data/parts";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { rangeIds } from "@/notify/logic";
import { ResourceIcon } from "@/panel/ResourceIcon";
import { useSetting } from "@/settings/store";
import { useDebounced } from "@/templates/queries";
import { EnvSelect, useNow } from "@/traces/parts";
import { SlowSpinner } from "@/traces/TracesPage";
import { Button, IconButton } from "@/ui/button";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import { SearchInput } from "@/ui/input";
import { Kbd } from "@/ui/kbd";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import { useIssueUi } from "./dialogs";
import { IssueRow } from "./IssueRow";
import { IssueSheet } from "./IssueSheet";
import { RUNS } from "./sdk";
import { SdkButton, SdkMenu, SdkSheet } from "./SdkSheet";
import { compact, hold, MAX_QUERY, noEdit, noMerge, queryOf, shaOf, STATUS_LABEL, type ErrorsSearch } from "./logic";
import { assignEntries, bulkMenu, ignoreEntries, issueMenu, resolveEntries } from "./menus";
import * as ops from "./ops";
import { GuideLink, HealthNotes, OffNote, OffState } from "./parts";
import { cachedIssues, useIssues, useIssuesLive } from "./queries";
import type { IssueKind, IssueStatus, IssueView } from "./types";

/** The focus is where letters mean something else: a field, a filter's select or its open choices. own: the errors themselves. */
const elsewhere = (t: EventTarget | null, own: HTMLElement | null) => {
  const el = t as HTMLElement | null;
  if (!el?.closest) return false;
  const box = el.closest("[role=listbox]");
  return el.isContentEditable || !!el.closest("input, textarea, select, [role=combobox]") || (!!box && box !== own);
};
/** A dialog, menu or popover has the keyboard: the list's keys stay out of its way. */
const overlayOpen = () => !!document.querySelector("[role=dialog],[role=alertdialog],[role=menu]");
/** A count as wide as three digits even before it is known, so the tabs keep their places. */
const tab = (s: IssueStatus, n: number | undefined) => `${STATUS_LABEL[s]} ${(n === undefined ? "" : compact(n)).padEnd(3, "\u2007")}`;
/** This close to its start, the list counts as at the top. */
const TOP = 8;

interface Props {
  projectId: string;
  search: ErrorsSearch;
  /** replace: not a step of its own for Back. */
  onSearch(patch: Partial<ErrorsSearch>, replace: boolean): void;
  /** Absent in the panel of one service, which has neither to choose from. */
  page?: { envs: Environment[]; resources: Resource[] };
  /** In the panel: only what the panel is about, so no filter of the person's. */
  env?: { id: string; name: string };
  /** The panel's service. */
  resource?: Resource;
}

const KINDS: { value: IssueKind | "all"; label: string }[] = [
  { value: "all", label: "All sources" },
  { value: "log", label: "From logs" },
  { value: "sdk", label: "Only from SDKs" },
  { value: "noise", label: "Noise" },
];
export function IssueList({ projectId, search, onSearch, page, env: panelEnv, resource }: Props) {
  useIssuesLive(projectId);
  const query = queryOf(search);
  const res = useIssues(projectId, query);
  const now = useNow();
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const { ui, dialogs } = useIssueUi(projectId, true);
  const first = res.data?.pages[0];
  const loaded = res.data?.pages.flatMap((p) => p.items) ?? [];
  const byId = new Map(loaded.map((i) => [i.id, i]));
  const env = panelEnv ?? page?.envs.find((e) => e.id === search.env);

  // ---- what is shown while someone reads further down
  const scroller = useRef<HTMLDivElement>(null);
  const [atTop, setAtTop] = useState(true);
  const filterKey = JSON.stringify(query);
  const ids = [...byId.keys()];
  const [held, setHeld] = useState<{ key: string; ids: string[] }>({ key: filterKey, ids: [] });
  const next = hold(held.key === filterKey ? held.ids : [], ids, atTop);
  if (held.key !== filterKey || next.ids.length !== held.ids.length || next.ids.some((id, k) => id !== held.ids[k])) setHeld({ key: filterKey, ids: next.ids });
  const items = next.ids.flatMap((id) => byId.get(id) ?? []);
  const shown = items.map((i) => i.id);
  const toTop = () => {
    scroller.current?.scrollTo({ top: 0, behavior: reduce ? "auto" : "smooth" });
    setAtTop(true);
  };
  useEffect(() => {
    scroller.current?.scrollTo?.({ top: 0 });
  }, [filterKey]);

  // ---- search: after a pause in typing
  const [q, setQ] = useState(search.q ?? "");
  const [seenQ, setSeenQ] = useState(search.q);
  if (seenQ !== search.q) {
    setSeenQ(search.q);
    // What they typed since is newer than the address.
    if (q.trim() !== (search.q ?? "")) setQ(search.q ?? "");
  }
  const settled = useDebounced(q, useSetting("ui.logs.search_debounce"));
  const say = useEffectEvent((v: string) => {
    if ((search.q ?? "") !== v) onSearch({ q: v || undefined }, true);
  });
  useEffect(() => say(settled.trim()), [settled]);

  // ---- selection
  const [selected, setSelected] = useState<ReadonlySet<string>>(new Set());
  const [active, setActive] = useState<string | null>(null);
  const anchor = useRef<string | null>(null);
  const rows = useRef(new Map<string, HTMLDivElement>());
  // Only what is still listed: a filter or a change drops the rest.
  const sel = items.filter((i) => selected.has(i.id));
  const current = active && byId.has(active) ? active : null;
  const clear = () => setSelected(new Set());
  const toggle = (id: string) => {
    anchor.current = id;
    setActive(id);
    setSelected((s) => {
      const n = new Set(s);
      if (!n.delete(id)) n.add(id);
      return n;
    });
  };
  const focusRow = (id: string) => {
    setActive(id);
    const el = rows.current.get(id);
    el?.focus({ preventScroll: true });
    el?.scrollIntoView({ block: "nearest" });
  };
  const open = (i: IssueView) => {
    setActive(i.id);
    onSearch({ issue: i.id }, false);
  };

  /** Does it to the selected ones or the one with the focus, then moves on to the next that stays. */
  const act = (f: (list: IssueView[]) => Promise<boolean>, leaves: boolean) => {
    const list = sel.length ? sel : current ? [byId.get(current)!] : [];
    if (!list.length) return;
    const no = noEdit(list);
    if (no) return ops.refuse(no);
    const gone = new Set(list.map((i) => i.id));
    const after = leaves && (shown.find((id, k) => k > shown.indexOf(list.at(-1)!.id) && !gone.has(id)) ?? shown.findLast((id) => !gone.has(id)));
    void f(list).then((ok) => {
      if (!ok || !leaves) return;
      clear();
      if (after) focusRow(after);
    });
  };
  const resolveKey = () => act((l) => (l.every((i) => i.status === "resolved") ? ops.reopen(projectId, l) : ops.resolve(projectId, l)), true);
  const ignoreKey = () => act((l) => (l.every((i) => i.status === "ignored") ? ops.reopen(projectId, l) : ops.ignore(projectId, l)), true);
  const assignKey = () => act((l) => (ui.me ? ops.assign(projectId, l, l.every((i) => i.assignee?.id === ui.me!.id) ? undefined : ui.me, ui.me.id) : Promise.resolve(false)), false);
  const deleteKey = () => act((l) => ops.remove(projectId, l), true);

  /** Answers whether the key was the list's. */
  const onKey = (e: { key: string; shiftKey: boolean; metaKey: boolean; ctrlKey: boolean; altKey: boolean; target: EventTarget | null }): boolean => {
    if (elsewhere(e.target, scroller.current) || overlayOpen() || e.altKey) return false;
    const mod = e.metaKey || e.ctrlKey;
    const k = e.key;
    // A button with the focus keeps its own keys.
    if ((k === "Enter" || k === " ") && (e.target as HTMLElement | null)?.closest?.("button, a, [role=radio]")) return false;
    const step = (d: 1 | -1) => {
      const at = current ? shown.indexOf(current) : -1;
      const id = shown[at < 0 ? 0 : Math.max(0, Math.min(shown.length - 1, at + d))];
      if (!id) return;
      if (e.shiftKey) {
        anchor.current ??= current ?? id;
        setSelected(new Set(rangeIds(shown, anchor.current, id)));
      } else anchor.current = id;
      focusRow(id);
    };
    if (mod) {
      if (k !== "a" || !shown.length) return false;
      setSelected(new Set(shown));
    } else if (k === "ArrowDown" || k === "j" || k === "J") step(1);
    else if (k === "ArrowUp" || k === "k" || k === "K") step(-1);
    else if ((k === " " || k === "x") && current) toggle(current);
    else if ((k === "Enter" || k === "o") && current) open(byId.get(current)!);
    else if (k === "e") resolveKey();
    else if (k === "i") ignoreKey();
    else if (k === "a") assignKey();
    else if (k === "Delete" || k === "Backspace") deleteKey();
    else if (k === "Escape" && sel.length) clear();
    else return false;
    return true;
  };
  const isPage = !!page;
  const onPageKey = useEffectEvent((e: KeyboardEvent) => {
    if (!e.defaultPrevented && onKey(e)) e.preventDefault();
  });
  useEffect(() => {
    if (!isPage) return; // beside the canvas, whose keys these are too: only with the focus inside (below)
    const on = (e: KeyboardEvent) => onPageKey(e);
    window.addEventListener("keydown", on);
    return () => window.removeEventListener("keydown", on);
  }, [isPage]);

  const click = (i: IssueView, e: MouseEvent) => {
    if (e.shiftKey) {
      setSelected(new Set(rangeIds(shown, anchor.current ?? current ?? i.id, i.id)));
      return setActive(i.id);
    }
    if (e.metaKey || e.ctrlKey) return toggle(i.id);
    anchor.current = i.id;
    open(i);
  };
  const menuOf = (i: IssueView) => (sel.length > 1 && selected.has(i.id) ? bulkMenu(sel, ui, clear) : issueMenu(i, ui, () => open(i)));

  // ---- the next page, as its place comes near
  const sentinel = useRef<HTMLDivElement>(null);
  const { hasNextPage, isFetchingNextPage, fetchNextPage } = res;
  useEffect(() => {
    const el = sentinel.current;
    if (!el || !hasNextPage) return;
    const io = new IntersectionObserver((es) => es[0]?.isIntersecting && !isFetchingNextPage && void fetchNextPage(), { root: scroller.current, rootMargin: "300px" });
    io.observe(el);
    return () => io.disconnect();
  }, [hasNextPage, isFetchingNextPage, fetchNextPage]);

  // ---- what an empty list means
  const status = query.status as IssueStatus;
  const filtered = !!(search.q || search.deployment || search.kind || (page && (search.env || search.service)));
  const none = !!first && !first.counts.open && !first.counts.resolved && !first.counts.ignored;
  const clearFilters = () => {
    setQ("");
    onSearch({ q: undefined, deployment: undefined, kind: undefined, ...(page && { env: undefined, service: undefined }) }, true);
  };
  const depName = () => {
    const d = search.deployment && cachedIssues(projectId).flatMap((i) => [i.firstIn, i.lastIn, i.resolvedIn, i.returnedIn]).find((x) => x?.id === search.deployment);
    return d ? shaOf(d) : search.deployment;
  };
  const services = page ? serviceItems(projectId, search, page.resources) : [];
  // Which service the button for SDKs is about: the panel's, the chosen one, or one of a list.
  const sdkOf = (id: string) => {
    const envId = page?.resources.find((r) => r.id === id)?.environmentId ?? cachedIssues(projectId).find((i) => i.serviceId === id)?.environmentId;
    const kind = page?.resources.find((r) => r.id === id)?.kind;
    return envId && (!kind || RUNS.has(kind)) ? { envId, serviceId: id } : undefined;
  };
  const own = resource && panelEnv ? RUNS.has(resource.kind) && { envId: panelEnv.id, serviceId: resource.id } : search.service ? sdkOf(search.service) : undefined;
  const sdkButton = (label?: string) =>
    own ? (
      <SdkButton {...own} label={label} />
    ) : (
      page && <SdkMenu envs={search.env ? page.envs.filter((e) => e.id === search.env) : page.envs} label={label} />
    );
  const no = noEdit(sel);
  const noMer = noMerge(sel);

  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the keys of the list inside, where the canvas has the same ones
    <div
      className="@container flex min-h-0 flex-1 flex-col gap-2"
      onKeyDown={(e) => {
        if (isPage || e.defaultPrevented || !onKey(e)) return;
        e.preventDefault();
        e.stopPropagation();
      }}
    >
      <div className="flex shrink-0 flex-wrap items-center gap-2">
        <Segmented<IssueStatus>
          size="sm"
          aria-label="Which errors"
          className="tabular"
          value={status}
          onChange={(v) => onSearch({ status: v === "open" ? undefined : v }, true)}
          items={(["open", "resolved", "ignored"] as const).map((s) => ({ value: s, label: tab(s, first?.counts[s]) }))}
        />
        <SlowSpinner on={res.isFetching && !isFetchingNextPage} />
        {/* Filters and the bulk bar share one cell and crossfade, so selecting moves nothing. */}
        <div className="grid min-w-[min(100%,20rem)] flex-1 items-center [&>*]:col-start-1 [&>*]:row-start-1">
          <div className={cn("flex min-w-0 flex-wrap items-center gap-2 transition-[opacity,translate] duration-[calc(160ms*var(--k-dur,1))] ease-out", sel.length ? "pointer-events-none translate-y-1 opacity-0" : "opacity-100")} inert={!!sel.length}>
            <SearchInput value={q} onChange={setQ} maxLength={MAX_QUERY} placeholder="Search errors" aria-label="Search type, message or place" className="min-w-40 flex-1" />
            {page && (
              <>
                <EnvSelect envs={page.envs} value={search.env} onChange={(v) => onSearch({ env: v === "all" ? undefined : v, service: undefined, deployment: undefined }, true)} />
                <Select aria-label="Service" className="w-40" value={search.service ?? "all"} onChange={(v) => onSearch({ service: v === "all" ? undefined : v, deployment: undefined }, true)} items={[{ value: "all", label: "All services" }, ...services]} />
              </>
            )}
            <Select<IssueKind | "all">
              aria-label="Who reported them"
              className="w-36"
              value={search.kind ?? "all"}
              // Noise is ignored from the start, so it is only there.
              onChange={(v) => onSearch({ kind: v === "all" ? undefined : v, ...(v === "noise" ? { status: "ignored" } : search.kind === "noise" && { status: undefined }) }, true)}
              items={KINDS}
            />
            <Select
              aria-label="Sort"
              className="w-32"
              value={search.sort ?? "last"}
              onChange={(v) => onSearch({ sort: v === "count" ? "count" : undefined }, true)}
              items={[
                { value: "last", label: "Last seen" },
                { value: "count", label: "Most often" },
              ]}
            />
            {sdkButton()}
          </div>
          <div role="toolbar" aria-label="Selected errors" className={cn("flex min-w-0 items-center justify-end gap-1 transition-[opacity,translate] duration-[calc(160ms*var(--k-dur,1))] ease-out", sel.length ? "opacity-100" : "pointer-events-none -translate-y-1 opacity-0")} inert={!sel.length}>
            <span className="tabular mr-auto truncate pl-1 text-xs text-fg-muted">{sel.length} selected</span>
            <Tip content={no} disabled={!no}>
              <span className={cn("flex items-center gap-1", no && "opacity-45")} inert={!!no}>
                {status === "open" ? (
                  <DropdownMenu align="end" trigger={<IconButton label="Resolve" icon={Check} size="icon-sm" />} entries={resolveEntries(sel, ui)} />
                ) : (
                  <IconButton label="Reopen" icon={RotateCcw} size="icon-sm" onClick={() => ops.reopen(projectId, sel).then((ok) => ok && clear())} />
                )}
                <DropdownMenu align="end" trigger={<IconButton label="Ignore" icon={EyeOff} size="icon-sm" />} entries={ignoreEntries(sel, ui)} />
                <DropdownMenu align="end" trigger={<IconButton label="Assign" icon={UserRoundCheck} size="icon-sm" />} entries={assignEntries(sel, ui)} />
              </span>
            </Tip>
            <Tip content={noMer || "Merge…"}>
              <span className="inline-flex">
                <Button aria-label="Merge…" variant="ghost" icon={Merge} size="icon-sm" disabled={!!noMer} onClick={() => ops.merge(projectId, sel).then((ok) => ok && clear())} />
              </span>
            </Tip>
            <IconButton label="Delete…" shortcut={["delete"]} icon={Trash2} size="icon-sm" disabled={!!no} onClick={deleteKey} />
            <IconButton label="Clear selection" shortcut={["esc"]} icon={X} size="icon-sm" onClick={clear} />
          </div>
        </div>
      </div>

      {search.deployment && (
        <div className="flex h-6 shrink-0 items-center gap-1 text-xs text-fg-muted">
          <span className="min-w-0 truncate">
            Only what occurred in <span className="font-mono text-fg">{depName()}</span>
          </span>
          <IconButton label="Show every deployment" icon={X} size="icon-sm" className="size-6" onClick={() => onSearch({ deployment: undefined }, true)} />
        </div>
      )}

      <div className="relative flex min-h-0 flex-1 flex-col">
        <AnimatePresence>
          {next.fresh > 0 && (
            <motion.div
              className="absolute inset-x-0 top-2 z-10 mx-auto w-max"
              initial={{ opacity: 0, y: reduce ? 0 : -12, scale: reduce ? 1 : 0.9 }}
              animate={{ opacity: 1, y: 0, scale: 1 }}
              exit={{ opacity: 0, y: reduce ? 0 : -8, transition: { duration: 0.12 } }}
              transition={spring}
            >
              <Button size="xs" variant="primary" icon={ArrowUp} onClick={toTop} className="tabular rounded-full shadow-pop">
                {next.fresh} new
              </Button>
            </motion.div>
          )}
        </AnimatePresence>
        <div
          ref={scroller}
          // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- rich rows, not a native select
          role="listbox"
          tabIndex={-1}
          aria-label="Errors"
          aria-multiselectable
          aria-busy={res.isPending}
          onScroll={(e) => setAtTop(e.currentTarget.scrollTop < TOP)}
          className="min-h-0 flex-1 overflow-x-hidden overflow-y-auto rounded-lg bg-surface p-1 shadow-[0_0_0_1px_var(--color-line)] outline-none"
        >
          {res.isPending ? (
            <ListSkeleton />
          ) : res.isError && !first ? (
            <Problem error={res.error} onRetry={() => res.refetch()} className="m-2" />
          ) : !items.length && !hasNextPage ? (
            filtered ? (
              <EmptyState
                icon={FilterX}
                title={none ? "Nothing matches these filters" : `Nothing ${STATUS_LABEL[status].toLowerCase()} matches these filters`}
                body={none ? undefined : "The other tabs have some that do."}
                action={
                  <Button size="sm" icon={X} onClick={clearFilters}>
                    Clear filters
                  </Button>
                }
              />
            ) : none && !first!.enabled ? (
              <OffState projectId={projectId} h={first!} env={env} />
            ) : status !== "open" ? (
              <EmptyState icon={status === "resolved" ? Check : EyeOff} title={status === "resolved" ? "Nothing is resolved" : "Nothing is ignored"} body={status === "resolved" ? "Resolve an error once it is fixed. It opens again if a newer deployment still has it." : "Ignore what you do not want to see. It is counted all the same."} />
            ) : none && resource?.kind === "static" ? (
              <EmptyState icon={Bug} title="No errors so far" body={<>A site runs in browsers, so its errors come from an SDK. <GuideLink /></>} action={sdkButton("Errors from SDKs")} />
            ) : none ? (
              <EmptyState icon={Bug} title="No errors so far" body={<>Kild reads what your services print and groups stack traces here.{sdkButton() ? " An SDK adds those in browsers." : ""} <GuideLink /></>} action={sdkButton("Errors from SDKs")} />
            ) : (
              <EmptyState icon={CheckCheck} title="No open errors" body="All of them are resolved or ignored." />
            )
          ) : (
            <AnimatePresence initial={false} mode="popLayout">
              {items.map((i, k) => (
                <IssueRow
                  key={i.id}
                  ref={(el) => {
                    if (el) rows.current.set(i.id, el);
                    else rows.current.delete(i.id);
                  }}
                  i={i}
                  now={now}
                  place={!!page}
                  active={current === i.id}
                  // Something must be in the tab order before the first arrow key.
                  tab={!current && k === 0}
                  selected={selected.has(i.id)}
                  selecting={sel.length > 0}
                  menu={() => menuOf(i)}
                  onOpen={(e) => click(i, e)}
                  onToggle={() => toggle(i.id)}
                  onMenu={() => setActive(i.id)}
                />
              ))}
            </AnimatePresence>
          )}
          {/* Its space is always there, so the next page pushes nothing. */}
          {!!items.length && (
            <div ref={sentinel} className="flex h-9 items-center justify-center gap-2 text-2xs text-fg-subtle">
              {res.isFetchNextPageError ? (
                <Button size="xs" variant="ghost" onClick={() => fetchNextPage()}>
                  Couldn't load more. Try again
                </Button>
              ) : (
                <SlowSpinner on={isFetchingNextPage} />
              )}
            </div>
          )}
        </div>
      </div>
      {/* Below the list, which gives them the room at its end: they come with the rows or later, and move none of them. */}
      {first && <HealthNotes h={first} projectId={projectId} />}
      {first && !first.enabled && !(none && !filtered) && <OffNote projectId={projectId} h={first} env={env} />}
      {page && (
        <div className="hidden h-6 shrink-0 items-center gap-3 overflow-hidden text-2xs text-fg-subtle @2xl:flex">
          {([[["up", "down"], "move"], [["enter"], "open"], [["e"], "resolve"], [["i"], "ignore"], [["a"], "assign to me"], [["x"], "select"]] as const).map(([keys, what]) => (
            <span key={what} className="flex shrink-0 items-center gap-1">
              {keys.map((k) => (
                <Kbd key={k} keys={[k]} />
              ))}
              {what}
            </span>
          ))}
          <span className="ml-auto truncate">Right-click an error for more</span>
        </div>
      )}
      <IssueSheet projectId={projectId} id={search.issue} known={(id) => byId.get(id)} now={now} onClose={() => onSearch({ issue: undefined }, true)} />
      <SdkSheet projectId={projectId} onShow={(issue) => onSearch({ issue }, false)} />
      {dialogs}
    </div>
  );
}

/** The services to choose from: those of the environment, or in all of them those with errors seen here. */
function serviceItems(projectId: string, search: ErrorsSearch, resources: Resource[]) {
  if (search.env) return resources.map((r) => ({ value: r.id, label: r.name, icon: <ResourceIcon icon={r.icon} size={14} name={r.name} /> }));
  const seen = new Map(cachedIssues(projectId).map((i) => [i.serviceId, `${i.serviceName} · ${i.environmentName}`]));
  for (const r of resources) if (!seen.has(r.id)) seen.set(r.id, r.name);
  if (search.service && !seen.has(search.service)) seen.set(search.service, "This service");
  return [...seen].map(([value, label]) => ({ value, label })).sort((a, b) => a.label.localeCompare(b.label));
}

function ListSkeleton() {
  return Array.from({ length: 8 }, (_, k) => (
    <div key={k} className="flex h-14 items-center gap-2.5 pr-2 pl-8">
      <div className="flex-1 space-y-1.5">
        <Skeleton className="h-3.5 w-3/5" />
        <Skeleton className="h-3 w-2/5" />
      </div>
      <Skeleton className="hidden h-5 w-24 @lg:block" />
      <Skeleton className="h-4 w-10" />
    </div>
  ));
}

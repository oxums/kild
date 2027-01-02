// /templates: every template this server offers (bundled first, then the
// workspaces' own) as a grid of cards, with a filter rail (categories and
// tags with counts), fuzzy search with highlighted hits, and a details sheet
// at /templates/<id>. Search and filters live in the URL, so a link
// reproduces the view. Keyboard: / focuses search, arrows move between cards
// (roving focus, row-aware: WAI-ARIA APG layout grid), Enter opens the sheet,
// Escape clears the search then leaves it, Shift+F10 opens a card's menu.
import { useQuery } from "@tanstack/react-query";
import { useNavigate, useParams } from "@tanstack/react-router";
import { AlertTriangle, Lock, MoreHorizontal, SearchX, X } from "lucide-react";
import { motion } from "motion/react";
import { memo, useDeferredValue, useEffect, useMemo, useRef, useState, type KeyboardEvent } from "react";
import { useProjects } from "@/api/queries";
import { setAppContext, useAppContext } from "@/app/context";
import { templatesRoute } from "@/app/router";
import { NodeIcon } from "@/canvas/NodeIcon";
import { Problem } from "@/data/parts";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { SearchInput } from "@/ui/input";
import { Skeleton } from "@/ui/skeleton";
import { templateHubApi } from "../api";
import { CannotRunHere } from "../Gallery";
import { csv, templateIcon } from "../logic";
import { categoryLabel, facets, filterHits, gridMove, hubSearch, hubSummary, indexHub, searchHub, tagsOf, toggleTag, type HubFilter, type HubHit, type HubSearch } from "./logic";
import { cardMenu, hk, useTemplateWorkspaces, workspaceOf } from "./ops";
import { Highlight, SourceDialog } from "./parts";
import { HubSheet } from "./HubSheet";
import type { HubEntry } from "./types";

export function useHub() {
  const stale = useSetting("ui.templates.list_stale");
  return useQuery({ queryKey: hk.hub, queryFn: () => templateHubApi.hub(), staleTime: stale });
}

const isTyping = (t: EventTarget | null) => t instanceof HTMLElement && (t.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(t.tagName));

export function HubPage() {
  useEffect(() => setAppContext({ view: "other", selection: [] }), []);
  const projects = useProjects().data; // Deploy to… lists them
  const appCtx = useAppContext();
  useTemplateWorkspaces(); // the menus say why Delete is off
  const search = templatesRoute.useSearch();
  const id = (useParams({ strict: false }) as { id?: string }).id;
  const navigate = useNavigate();
  const q = useHub();
  const orderSetting = useSetting("ui.templates.categories");
  const order = useMemo(() => csv(orderSetting), [orderSetting]);
  const cardWidth = useSetting("ui.templates.hub_card_width");

  // The field answers at once; the URL follows (replace), and back/forward bring their text back.
  const urlQ = search.q ?? "";
  const [text, setText] = useState(urlQ);
  const [seen, setSeen] = useState(urlQ);
  const [written, setWritten] = useState(urlQ);
  if (urlQ !== seen) {
    setSeen(urlQ);
    if (urlQ !== written) {
      setText(urlQ);
      setWritten(urlQ);
    }
  }
  const f: HubFilter = useMemo(() => ({ cat: search.cat, tags: tagsOf({ tags: search.tags }) }), [search.cat, search.tags]);
  const go = (s: HubSearch, to: { id?: string; replace?: boolean } = {}) => {
    const target = "id" in to ? to.id : id;
    if (target) void navigate({ to: "/templates/$id", params: { id: target }, search: s, replace: to.replace });
    else void navigate({ to: "/templates", search: s, replace: to.replace });
  };
  const setQuery = (v: string) => {
    setText(v);
    setWritten(v);
    go(hubSearch(v, f), { replace: true });
  };
  const setFilter = (next: HubFilter) => go(hubSearch(text, next), { replace: true });
  const clearAll = () => {
    setText("");
    setWritten("");
    go({}, { replace: true });
  };

  const docs = useMemo(() => indexHub(q.data ?? []), [q.data]);
  const query = useDeferredValue(text);
  const hits = useMemo(() => searchHub(docs, query), [docs, query]);
  const shown = useMemo(() => filterHits(hits, f), [hits, f]);
  const rail = useMemo(() => facets(hits, f, order), [hits, f, order]);

  const searchRef = useRef<HTMLInputElement>(null);
  const gridRef = useRef<HTMLUListElement>(null);
  const [active, setActive] = useState(0);
  const cur = Math.min(active, Math.max(0, shown.length - 1));
  const [source, setSource] = useState<HubEntry | null>(null);
  const [sourceOpen, setSourceOpen] = useState(false);
  const openSheet = (e: HubEntry) => go({ ...hubSearch(text, f), ws: e.workspaceId }, { id: e.id });
  const viewSource = (e: HubEntry) => {
    setSource(e);
    setSourceOpen(true);
  };

  // "/" focuses search from anywhere on the page (not while typing, not under a dialog).
  useEffect(() => {
    const onKey = (e: globalThis.KeyboardEvent) => {
      if (e.key !== "/" || e.metaKey || e.ctrlKey || e.altKey || isTyping(e.target) || document.querySelector("[role=dialog]")) return;
      e.preventDefault();
      searchRef.current?.focus();
      searchRef.current?.select();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);

  const focusCard = (i: number) => {
    setActive(i);
    gridRef.current?.querySelector<HTMLElement>(`[data-card="${i}"]`)?.focus();
  };
  const onGridKey = (e: KeyboardEvent<HTMLUListElement>) => {
    const at = Number((e.target as HTMLElement).dataset.card);
    if (Number.isNaN(at)) return;
    const cols = gridRef.current ? getComputedStyle(gridRef.current).gridTemplateColumns.split(" ").filter(Boolean).length : 1;
    const next = gridMove(at, e.key, cols, shown.length, e.ctrlKey || e.metaKey);
    if (next === null) return;
    e.preventDefault();
    if (e.key === "ArrowUp" && next === at && at < cols) return void searchRef.current?.focus(); // up from the first row: back to search
    focusCard(next);
  };

  const filtered = !!(text || f.cat || f.tags.length);
  return (
    <div className="flex h-full min-h-0 gap-5 pt-4">
      <Rail rail={rail} f={f} filtered={filtered} setFilter={setFilter} clearAll={clearAll} loading={q.isPending} />
      <section className="flex min-w-0 flex-1 flex-col gap-3" aria-label="Templates">
        <header className="flex items-center gap-3">
          <h1 className="font-display text-2xl text-fg">Templates</h1>
          <span className="text-xs text-fg-subtle tabular" aria-live="polite">
            {q.data ? `${shown.length} of ${q.data.length}` : ""}
          </span>
          <SearchInput
            ref={searchRef}
            value={text}
            onChange={setQuery}
            shortcut={["/"]}
            placeholder="Search by name, tag, service or image"
            aria-label="Search templates"
            className="ml-auto w-80"
            onKeyDown={(e) => {
              if (e.key === "Escape" && !e.currentTarget.value) e.currentTarget.blur();
              else if (e.key === "ArrowDown" && shown.length) {
                e.preventDefault();
                focusCard(cur);
              } else if (e.key === "Enter" && shown[0]) {
                e.preventDefault();
                openSheet(shown[0].e);
              }
            }}
          />
        </header>
        <div className="-mx-2 min-h-0 flex-1 overflow-y-auto px-2 pt-1 pb-8">
          {q.isPending ? (
            <div className="grid gap-3" style={{ gridTemplateColumns: `repeat(auto-fill, minmax(${cardWidth}px, 1fr))` }}>
              {Array.from({ length: 12 }, (_, i) => (
                <Skeleton key={i} className="h-[124px] rounded-lg" />
              ))}
            </div>
          ) : q.isError ? (
            <Problem error={q.error} onRetry={() => q.refetch()} />
          ) : shown.length === 0 ? (
            <EmptyState
              icon={SearchX}
              title={q.data.length ? "No template matches" : "No templates here yet"}
              body={
                q.data.length
                  ? `Nothing matches${text ? ` “${text}”` : ""}${f.cat ? ` in ${categoryLabel(f.cat)}` : ""}${f.tags.length ? ` tagged ${f.tags.join(", ")}` : ""}. Try fewer words, or clear the filters.`
                  : "This server lists no templates: the bundled gallery is off (templates.gallery.enabled) and no workspace has saved one. Use Save as template… on an environment to add the first."
              }
              action={
                filtered ? (
                  <Button size="sm" icon={X} onClick={clearAll}>
                    Clear search and filters
                  </Button>
                ) : undefined
              }
            />
          ) : (
            // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- arrow keys move between the cards it holds (roving focus)
            <ul ref={gridRef} aria-label="Templates" onKeyDown={onGridKey} className="m-0 grid list-none gap-3 p-0" style={{ gridTemplateColumns: `repeat(auto-fill, minmax(${cardWidth}px, 1fr))` }}>
              {shown.map((h, i) => (
                <Card key={`${h.e.workspaceId ?? ""}/${h.e.id}`} h={h} index={i} tab={i === cur} onFocus={setActive} onOpen={openSheet} onSource={viewSource} />
              ))}
            </ul>
          )}
        </div>
      </section>
      <HubSheet id={id} list={q.data} loading={q.isPending} workspace={workspaceOf(projects, appCtx)} linked={search.ws} onClose={() => go(hubSearch(text, f), { id: undefined })} onPick={(e) => go({ ...hubSearch(text, f), ws: e.workspaceId }, { id: e.id, replace: true })} onSource={viewSource} />
      <SourceDialog entry={source} open={sourceOpen} onClose={() => setSourceOpen(false)} />
    </div>
  );
}

// ---------------------------------------------------------------- rail

function Rail({ rail, f, filtered, setFilter, clearAll, loading }: { rail: ReturnType<typeof facets>; f: HubFilter; filtered: boolean; setFilter(f: HubFilter): void; clearAll(): void; loading: boolean }) {
  const row = (on: boolean) =>
    cn(
      "k-ring flex h-7 w-full cursor-default items-center gap-2 rounded-sm px-2 text-left text-[13px] transition-[background-color,color,scale] duration-150 ease-out active:scale-[0.98]",
      on ? "bg-tint/[0.08] text-fg" : "text-fg-muted hover:bg-tint/[0.05] hover:text-fg",
    );
  return (
    <nav aria-label="Filters" className="flex w-52 shrink-0 flex-col gap-4 overflow-y-auto pt-12 pb-8">
      <div className="flex flex-col gap-0.5">
        <div className="flex h-6 items-center justify-between px-2 text-2xs font-medium text-fg-subtle">
          Categories
          <button
            type="button"
            onClick={clearAll}
            tabIndex={filtered ? 0 : -1}
            aria-hidden={!filtered}
            className={cn("k-ring rounded-xs px-1 text-2xs text-accent transition-opacity duration-150 hover:underline", filtered ? "opacity-100" : "pointer-events-none opacity-0")}
          >
            Clear all
          </button>
        </div>
        <button type="button" aria-pressed={!f.cat} className={row(!f.cat)} onClick={() => setFilter({ ...f, cat: undefined })}>
          <span className="flex-1">All</span>
          <span className="text-2xs text-fg-subtle tabular">{loading ? "" : rail.total}</span>
        </button>
        {loading
          ? Array.from({ length: 6 }, (_, i) => <Skeleton key={i} className="mx-2 my-1.5 h-4 rounded-xs" />)
          : rail.cats.map((c) => (
              <button key={c.value} type="button" aria-pressed={f.cat === c.value} className={row(f.cat === c.value)} onClick={() => setFilter({ ...f, cat: f.cat === c.value ? undefined : c.value })}>
                <span className="flex-1 truncate">{categoryLabel(c.value)}</span>
                <span className="text-2xs text-fg-subtle tabular">{c.count}</span>
              </button>
            ))}
      </div>
      {!loading && rail.tags.length > 0 && (
        <div className="flex flex-col gap-1.5">
          <div className="flex h-6 items-center px-2 text-2xs font-medium text-fg-subtle">Tags</div>
          <div className="flex flex-wrap gap-1 px-1.5">
            {rail.tags.map((t) => {
              const on = f.tags.includes(t.value);
              return (
                <button
                  key={t.value}
                  type="button"
                  aria-pressed={on}
                  disabled={!on && t.count === 0}
                  onClick={() => setFilter({ ...f, tags: toggleTag(f.tags, t.value) })}
                  className={cn(
                    "k-ring flex h-6 cursor-default items-center gap-1 rounded-full px-2 text-xs transition-[background-color,color,box-shadow,scale] duration-150 ease-out active:scale-95 disabled:opacity-40",
                    on ? "bg-accent/15 text-accent shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-accent)_35%,transparent)]" : "bg-tint/[0.05] text-fg-muted hover:bg-tint/[0.09] hover:text-fg",
                  )}
                >
                  {t.value}
                  <span className={cn("text-2xs tabular", on ? "text-accent/70" : "text-fg-subtle")}>{t.count}</span>
                </button>
              );
            })}
          </div>
        </div>
      )}
    </nav>
  );
}

// ---------------------------------------------------------------- card

const Card = memo(function Card({ h, index, tab, onFocus, onOpen, onSource }: { h: HubHit; index: number; tab: boolean; onFocus(i: number): void; onOpen(e: HubEntry): void; onSource(e: HubEntry): void }) {
  const { e } = h;
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const entries = () => cardMenu(e, { sheet: () => onOpen(e), source: () => onSource(e) });
  const menu = useContextMenu(entries);
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu is a shortcut; its entries are also in the sheet
    <motion.li
      whileHover={reduce ? undefined : { y: -3 }}
      transition={spring}
      onContextMenu={menu}
      className="group relative h-[124px] rounded-lg bg-surface-2 shadow-[0_0_0_1px_var(--color-line)] transition-[box-shadow,background-color] duration-150 ease-out hover:shadow-[0_0_0_1px_var(--color-line-strong),0_10px_24px_-12px_var(--color-shadow)]"
    >
      <motion.button
        type="button"
        data-card={index}
        tabIndex={tab ? 0 : -1}
        onFocus={() => onFocus(index)}
        onClick={() => onOpen(e)}
        whileTap={reduce ? undefined : { scale: 0.985 }}
        transition={spring}
        aria-label={`${e.title}${e.private ? `, ${e.workspaceName ?? "workspace"} template` : ""}${e.broken ? ", broken" : e.unavailable ? ", cannot run here" : ""}`}
        title={e.unavailable?.replaceAll("`", "")}
        className="k-ring flex h-full w-full cursor-default flex-col gap-1.5 rounded-lg p-3 text-left"
      >
        <span className="flex items-center gap-2.5 pr-7">
          <NodeIcon icon={templateIcon(e)} name={e.title} size={26} />
          <span className="min-w-0 flex-1 truncate font-display text-[15px] text-fg">
            <Highlight text={e.title} hits={h.titleHits} />
          </span>
        </span>
        {e.broken ? (
          <span className="line-clamp-2 text-xs leading-4 text-warning" title={`${e.broken.what}: ${e.broken.why}. ${e.broken.fix}`}>
            <AlertTriangle aria-hidden size={11} className="mr-1 inline -translate-y-px" />
            {e.broken.what}. {e.broken.fix}
          </span>
        ) : (
          <span className="line-clamp-2 text-xs leading-4 text-fg-muted" title={e.description}>
            <Highlight text={e.description ?? ""} hits={h.descHits} />
          </span>
        )}
        <span className="mt-auto flex h-5 min-w-0 items-center gap-1.5 overflow-hidden text-2xs text-fg-subtle">
          <span className="shrink-0 rounded-full bg-tint/[0.06] px-1.5 leading-5">{categoryLabel(e.category)}</span>
          {e.unavailable ? <CannotRunHere /> : <span className="shrink-0 tabular">{hubSummary(e)}</span>}
          {e.private && (
            <span className="ml-auto flex min-w-0 items-center gap-1 rounded-full bg-accent/10 px-1.5 leading-5 text-accent" title={`Saved in ${e.workspaceName ?? "a workspace"}${e.createdByName ? ` by ${e.createdByName}` : ""}`}>
              <Lock aria-hidden size={10} className="shrink-0" />
              <span className="truncate">Private · {e.workspaceName ?? "workspace"}</span>
            </span>
          )}
        </span>
      </motion.button>
      {/* Always in the layout; it only fades in, so hovering never moves the title. */}
      <div className="absolute top-2 right-2 opacity-0 transition-opacity duration-150 group-focus-within:opacity-100 group-hover:opacity-100">
        <button
          type="button"
          tabIndex={-1}
          aria-haspopup="menu"
          aria-label={`More for ${e.title}`}
          onClick={(ev) => openContextMenu(ev, entries)}
          className="k-ring grid size-6 cursor-default place-items-center rounded-sm text-fg-subtle transition-[background-color,color,scale] duration-150 hover:bg-tint/[0.08] hover:text-fg active:scale-90"
        >
          <MoreHorizontal size={14} aria-hidden />
        </button>
      </div>
    </motion.li>
  );
});

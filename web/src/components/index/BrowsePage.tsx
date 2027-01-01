// Components, Browse (D362): what other people publish for this Kild, as cards
// grouped by kind, for instance admins. Search and filters live in the URL, so
// a link reproduces the view; a card opens its details over the list. Filters
// apply at once and nothing shuffles: a list somebody is reading does not move
// for style. Keyboard: / focuses the search, Escape clears it, Tab goes card,
// button, card.
//
// Research: the App Store (a button that becomes the progress in its own
// place), VS Code's and Grafana's catalogues (publisher and trust on the card,
// what does not fit said there and not after the install), Chrome's extension
// prompt (what it asks for in plain words, and again when an update asks for
// more), Krew (several indexes, never merged).
import { useNavigate } from "@tanstack/react-router";
import { ArrowLeft, ChevronDown, CircleCheck, Download, FileUp, Flag, PackageSearch, Plus, RefreshCw, SearchX, Settings2, ShieldAlert } from "lucide-react";
import { memo, useEffect, useRef, useState } from "react";
import { ApiError } from "@/api/api";
import { qk } from "@/api/queries";
import { setAppContext } from "@/app/context";
import { queryClient } from "@/app/queryClient";
import { componentIndexRoute } from "@/app/router";
import { useNow } from "@/backups/parts";
import { Problem } from "@/data/parts";
import { DocsLink } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { useIsAdmin } from "@/nodes/queries";
import { AddComponentDialog } from "@/screens/AddComponentDialog";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import { SearchInput } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { Truncated } from "@/ui/tooltip";
import { clickCard } from "../card";
import type { IndexItem, IndexList } from "./api";
import { DetailSheet } from "./DetailSheet";
import { InstallButton } from "./InstallButton";
import { InstallDialog, type InstallTarget } from "./InstallDialog";
import { checkedText, emptyText, filterItems, groupByKind, isFiltered, kindChoices, nothing, phaseText, plural, statusOf, trustChoices, updatePlan, type Choice, type Filter, type View } from "./logic";
import { checkNow, itemMenu, updateAll, type PageActions } from "./ops";
import { ItemIcon, ItemTier, RevokedBanner, SourceRows, toneText } from "./parts";
import { useIndexList, useIndexLive } from "./queries";

/** Every card and every placeholder is this high. */
const CARD = "h-[116px]";
const GRID = "grid gap-3 md:grid-cols-2";
const isTyping = (t: EventTarget | null) => t instanceof HTMLElement && (t.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(t.tagName));

export function BrowsePage() {
  useEffect(() => setAppContext({ view: "components", selection: [] }), []);
  const admin = useIsAdmin();
  useIndexLive(admin === true);
  const q = useIndexList(admin === true);
  const list = q.data;
  const search = componentIndexRoute.useSearch();
  const go = componentIndexRoute.useNavigate();
  const navigate = useNavigate();
  const now = useNow();

  // The field answers at once; the URL follows (replace), and back or forward bring their text back.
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
  const f: Filter = { q: text, view: search.view ?? "all", kind: search.kind, trust: search.trust };
  const setFilter = (n: Filter) => {
    setText(n.q);
    setWritten(n.q);
    void go({ search: (s) => ({ ...s, q: n.q || undefined, view: n.view === "all" ? undefined : n.view, kind: n.kind, trust: n.trust }), replace: true });
  };

  const field = useRef<HTMLInputElement>(null);
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== "/" || e.metaKey || e.ctrlKey || e.altKey || isTyping(e.target) || document.querySelector("[role=dialog]")) return;
      e.preventDefault();
      field.current?.focus();
      field.current?.select();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);

  const [target, setTarget] = useState<InstallTarget>();
  const [openings, setOpenings] = useState(0);
  const [adding, setAdding] = useState<string>();
  const showUpdates = () => setFilter({ q: "", view: "updates" });
  const setUp = (id: string) => {
    // A catalog from before the installation does not have its form.
    queryClient.removeQueries({ queryKey: [...qk.components, "catalog"] });
    setAdding(id);
  };
  const page: PageActions = {
    open: (i) => void go({ search: (s) => ({ ...s, id: i.id, index: i.index, tab: undefined }) }),
    install: (i, version) => {
      setOpenings(openings + 1);
      setTarget({ id: i.id, index: i.index, version, n: openings + 1 });
    },
    setUp: (i) => setUp(i.id),
    showUpdates,
  };
  const closeDetail = () => void go({ search: (s) => ({ ...s, id: undefined, index: undefined, tab: undefined }), replace: true });

  const items = list?.items ?? [];
  const updates = items.filter((i) => i.update).length;
  const plan = updatePlan(items);
  const off = q.error instanceof ApiError && q.error.code === "feature_off";
  const ready = admin !== false && !off && !(q.isError && !list);

  return (
    <div className="mx-auto h-full max-w-4xl overflow-y-auto px-2 pt-4 pb-24" style={{ scrollbarGutter: "stable" }}>
      <header className="mb-3 flex h-8 items-center gap-3">
        <IconButton label="Back to components" icon={ArrowLeft} onClick={() => void navigate({ to: "/components" })} />
        <h1 className="font-display text-2xl font-semibold">Browse components</h1>
        <span className="flex-1" />
        {ready && plan.now.length > 0 && (
          <Button size="sm" icon={Download} onClick={() => void updateAll(items, showUpdates)}>
            Update all ({plan.now.length})
          </Button>
        )}
        {ready && (
          <Button size="sm" icon={RefreshCw} disabled={!list?.sources.some((s) => s.state !== "notReady")} onClick={checkNow}>
            Check now
          </Button>
        )}
        {ready && <IconButton label="Choose the indexes" icon={Settings2} size="icon-sm" onClick={() => void navigate(INDEXES)} />}
      </header>

      {admin === false ? (
        <EmptyState icon={ShieldAlert} title="Only instance admins install components" body="A component runs with the rights of Kild itself. Ask an owner or admin of this instance, or to be made an admin on the Team page." />
      ) : off ? (
        <EmptyState
          icon={Flag}
          title="The component index is turned off"
          body={
            <>
              An admin turned the feature off, so Kild reads no index and shows nothing here. Turn it on with Component index on the Flags page, or with: <span className="font-mono text-xs text-fg select-text">kild config set flags.component-index true</span>
            </>
          }
          action={
            <Button size="sm" icon={Flag} onClick={() => void navigate({ to: "/flags" })}>
              Open flags
            </Button>
          }
        />
      ) : q.isError && !list ? (
        <Problem error={q.error} onRetry={() => q.refetch()} />
      ) : (
        <>
          {/* Nothing to search in: it keeps its place, so a list that comes moves nothing. */}
          <div inert={list && !list.items.length} className="mb-3 flex items-center gap-2 transition-opacity duration-[calc(160ms*var(--k-dur,1))] ease-out inert:opacity-45">
            <SearchInput
              ref={field}
              value={text}
              onChange={(v) => setFilter({ ...f, q: v })}
              shortcut={["/"]}
              placeholder="Search components"
              aria-label="Search components"
              className="min-w-0 flex-1"
              onKeyDown={(e) => e.key === "Escape" && !e.currentTarget.value && e.currentTarget.blur()}
            />
            <Segmented<View>
              aria-label="Show"
              value={f.view}
              onChange={(view) => setFilter({ ...f, view })}
              items={[
                { value: "all", label: "All" },
                { value: "installed", label: "Installed" },
                // The figure space is as wide as a digit, so the count arriving moves nothing.
                { value: "updates", label: `Updates ${list ? updates : "\u2007"}` },
              ]}
            />
            <FilterMenu name="Kind" all="All kinds" value={f.kind} choices={kindChoices(items, f)} onChange={(kind) => setFilter({ ...f, kind })} />
            <FilterMenu name="Trust" all="Any trust" value={f.trust} choices={trustChoices(items, f)} onChange={(trust) => setFilter({ ...f, trust })} />
          </div>
          {list ? <Loaded list={list} f={f} setFilter={setFilter} page={page} now={now} /> : <Loading />}
        </>
      )}

      <DetailSheet id={ready ? search.id : undefined} index={search.index} list={list} page={page} onClose={closeDetail} />
      <InstallDialog
        target={target}
        list={list}
        onClose={() => setTarget(undefined)}
        onInstalled={(id) => {
          setTarget(undefined);
          setUp(id);
        }}
      />
      <AddComponentDialog component={adding} onClose={() => setAdding(undefined)} onPick={setAdding} />
      <Announcer items={items} />
    </div>
  );
}

/** One place that says how installations go, however many cards there are. Only those that run or end while the page is open. */
function Announcer({ items }: { items: IndexItem[] }) {
  const [since] = useState(() => Date.now());
  return (
    <div aria-live="polite" className="sr-only">
      {items.map((i) => i.operation && (!i.operation.finishedAt || Date.parse(i.operation.finishedAt) > since) && <p key={`${i.id} ${i.index}`}>{phaseText(i.operation, i.name)}.</p>)}
    </div>
  );
}

function Loading() {
  return (
    <div aria-busy>
      <output className="sr-only">Loading components</output>
      <Skeleton className="my-1.5 h-3 w-56" />
      <Skeleton className="mt-6 mb-3 h-3 w-24" />
      <div className={GRID}>
        {Array.from({ length: 8 }, (_, i) => (
          <Skeleton key={i} className={cn("rounded-lg", CARD)} />
        ))}
      </div>
    </div>
  );
}

function Loaded({ list, f, setFilter, page, now }: { list: IndexList; f: Filter; setFilter(f: Filter): void; page: PageActions; now: number }) {
  const shown = filterItems(list.items, f);
  const card = (i: IndexItem) => <Card key={`${i.id} ${i.index}`} item={i} page={page} />;
  const withdrawn = list.items.filter((i) => i.installed?.revoked && i.installed.index === i.index);
  return (
    <>
      <SourceRows list={list} />
      {withdrawn.length > 0 && (
        <div className="mt-1.5 flex flex-col gap-1.5">
          {withdrawn.map((i) => (
            <RevokedBanner key={i.id} item={i} onWay={page.install} />
          ))}
        </div>
      )}
      {shown.length === 0 ? (
        list.items.length === 0 ? (
          <Empty list={list} />
        ) : (
          <Nothing items={list.items} f={f} checked={checkedText(list.sources, now)} setFilter={setFilter} />
        )
      ) : isFiltered(f) ? (
        <section aria-label="Results">
          <h2 className="mt-4 mb-2 h-4 text-xs font-medium text-fg-subtle tabular" aria-live="polite">
            {plural(shown.length, "component")}
          </h2>
          <ul className={GRID}>{shown.map(card)}</ul>
        </section>
      ) : (
        groupByKind(shown).map((g) => (
          <section key={g.kind} aria-label={g.label}>
            <h2 className="mt-4 mb-2 h-4 text-xs font-medium text-fg-subtle">
              {g.label} <span className="text-fg-faint tabular">{g.items.length}</span>
            </h2>
            <ul className={GRID}>{g.items.map(card)}</ul>
          </section>
        ))
      )}
    </>
  );
}

const INDEXES = { to: "/settings", hash: "component.index.urls" } as const;

/** No component at all, as on every new server while Kild's own index does not exist: what gives one. */
function Empty({ list }: { list: IndexList }) {
  const navigate = useNavigate();
  return (
    <EmptyState
      icon={PackageSearch}
      {...emptyText(list)}
      action={
        <span className="flex flex-col items-center gap-3">
          <span className="flex flex-wrap justify-center gap-1.5">
            <Button size="sm" variant="primary" icon={Plus} onClick={() => void navigate(INDEXES)}>
              Add an index
            </Button>
            <Button size="sm" icon={FileUp} onClick={() => void navigate({ to: "/components", hash: "packages" })}>
              Install from file…
            </Button>
          </span>
          <DocsLink href="../site/src/content/docs/guides/component-index.mdx" className="text-xs">
            How indexes work, and how to run your own
          </DocsLink>
        </span>
      }
    />
  );
}

function Nothing({ items, f, checked, setFilter }: { items: IndexItem[]; f: Filter; checked: string; setFilter(f: Filter): void }) {
  const n = nothing(items, f, checked);
  return (
    <EmptyState
      icon={f.view === "updates" && !f.q && !f.kind && !f.trust ? CircleCheck : SearchX}
      title={n.title}
      body={n.body}
      action={
        <span className="flex flex-wrap justify-center gap-1.5">
          {n.meant && (
            <Button size="sm" variant="primary" onClick={() => setFilter({ ...f, q: n.meant! })}>
              Did you mean {n.meant}?
            </Button>
          )}
          {n.loosen && (
            <Button size="sm" onClick={() => setFilter(n.loosen!.to)}>
              {n.loosen.label}
            </Button>
          )}
          {f.q && (
            <Button size="sm" variant="ghost" onClick={() => setFilter({ ...f, q: "" })}>
              Clear search
            </Button>
          )}
        </span>
      }
    />
  );
}

/** One filter as a menu with how many each choice leaves. Its width is fixed, so a longer choice moves nothing. */
function FilterMenu({ name, all, value, choices, onChange }: { name: string; all: string; value?: string; choices: Choice[]; onChange(v?: string): void }) {
  const entries: MenuEntry[] = [
    { kind: "item", label: all, checked: !value, onSelect: () => onChange(undefined) },
    { kind: "separator" },
    ...choices.map(
      (c): MenuEntry => ({ kind: "item", label: `${c.label} (${c.count})`, checked: value === c.value, disabled: c.count === 0 && value !== c.value && "None with the other filters", onSelect: () => onChange(value === c.value ? undefined : c.value) }),
    ),
  ];
  const on = value && (choices.find((c) => c.value === value)?.label ?? value);
  return (
    <DropdownMenu
      align="end"
      entries={entries}
      trigger={
        <Button size="md" variant="ghost" aria-label={`${name}: ${on || all}`} className={cn("w-32 justify-between [&>span:first-child]:min-w-0 [&>span:first-child]:flex-1", on && "bg-accent/12 text-accent hover:not-disabled:bg-accent/20 hover:not-disabled:text-accent")}>
          <span className="min-w-0 flex-1 truncate text-left">{on || name}</span>
          <ChevronDown aria-hidden />
        </Button>
      }
    />
  );
}

const Card = memo(function Card({ item: i, page }: { item: IndexItem; page: PageActions }) {
  const menu = useContextMenu(() => itemMenu(i, page));
  const status = statusOf(i);
  // Stretched-button card: the whole card opens the details, its own button sits above (no button in a button).
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions, jsx-a11y/click-events-have-key-events -- the stretched button is the keyboard path; the menu's entries are also behind "more" in the details
    <li
      onContextMenu={menu}
      onClick={clickCard}
      className={cn(
        "relative rounded-lg bg-surface p-2.5 shadow-[0_0_0_1px_var(--color-line)] transition-[background-color,box-shadow,scale] duration-[calc(150ms*var(--k-dur,1))] ease-out hover:bg-surface-2 hover:shadow-[0_0_0_1px_var(--color-line-strong)] active:scale-[0.99] has-[[data-install]:active]:scale-100",
        CARD,
      )}
    >
      <button type="button" aria-label={`Open ${i.name}`} onClick={() => page.open(i)} className="k-ring absolute inset-0 cursor-default rounded-lg outline-none" />
      <div className="pointer-events-none flex h-full gap-3">
        <span className={cn("shrink-0", i.latest?.blocked && !i.builtin && !i.installed && "opacity-60")}>
          <ItemIcon item={i} />
        </span>
        <div className="flex min-w-0 flex-1 flex-col">
          <div className="flex h-5 items-center gap-1.5">
            <span className="min-w-0 truncate text-[14px] font-medium text-fg">{i.name}</span>
            <ItemTier item={i} />
          </div>
          <span className="h-4 truncate text-2xs text-fg-subtle">by {i.publisher}</span>
          <p className="line-clamp-2 h-8 text-xs leading-4 break-words text-fg-muted">{i.summary}</p>
          <div className="flex h-7 items-end justify-between gap-2">
            <Truncated className={cn("pointer-events-auto relative min-w-0 pb-0.5 text-2xs", toneText[status.tone])}>{status.text}</Truncated>
            <InstallButton item={i} page={page} />
          </div>
        </div>
      </div>
    </li>
  );
});

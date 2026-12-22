"use no memo";
/* oxlint-disable jsx-a11y/prefer-tag-over-role -- a virtualised grid: <table> rows can't be absolutely positioned */
// Keys: one namespace at a time, filtered by a key prefix (a range scan on the
// server, Cloudflare KV's and Deno KV's model), as a virtualised table: key,
// value preview, size, version and an expiry that counts down on one shared
// ticker. Scrolling near the end loads the next page by cursor. A row opens
// the editor; its context menu, its "…" button and its keyboard shortcuts
// carry Copy key, Copy value, Edit, Set expiry and Delete; checkboxes select
// several for a bulk delete (RedisInsight's bulk actions say the count first).
// Every row above the table has a fixed height, so filtering, selecting or a
// live change never moves the list.
import { useVirtualizer } from "@tanstack/react-virtual";
import { Download, Ellipsis, Eraser, KeyRound, Plus, RefreshCw, Upload, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useMemo, useRef, useState, type KeyboardEvent } from "react";
import { Problem, Toolbar } from "@/data/parts";
import { Checkbox } from "@/envs/parts";
import { bytes } from "@/lib/format";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { useSetting } from "@/settings/store";
import { matchesChord } from "@/shell/hotkeys";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { SearchInput } from "@/ui/input";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerScan } from "@/ui/spinners";
import { Tip } from "@/ui/tooltip";
import { keyMenu, shortcutOf } from "./keymenu";
import { compact, flatten, nsLabel, previewOf, shownKey, snippet, visibleSelection } from "./logic";
import { copyKey, copyKeys, copyValue, deleteKeys, exportKeys } from "./ops";
import { Expiry, Tick } from "./parts";
import { useKeys, useKV } from "./queries";
import { openKVDialog, openKVEditor, useKVEditor } from "./store";
import type { KVKey, KVView } from "./types";

/** The table's columns; the header and every row share them, so nothing misaligns. */
const COLS = "grid grid-cols-[16px_minmax(0,5fr)_minmax(0,6fr)_6ch_6ch_8ch_22px] items-center gap-x-2.5 px-1.5";
const nsValue = (ns: string) => `ns:${ns}`;

function useDebounced<T>(v: T, ms: number): T {
  const [d, setD] = useState(v);
  useEffect(() => {
    const t = setTimeout(() => setD(v), ms);
    return () => clearTimeout(t);
  }, [v, ms]);
  return d;
}

export function KeysTab({ envId, kvId, ns, onNsChange }: { envId: string; kvId: string; ns: string; onNsChange(ns: string): void }) {
  const v = useKV(kvId).data!;
  const [typed, setTyped] = useState("");
  const prefix = useDebounced(typed, useSetting("ui.kv.filter_debounce"));
  const q = useKeys(kvId, ns, prefix);
  const list = useMemo(() => flatten(q.data?.pages), [q.data]);
  const [selected, setSelected] = useState<ReadonlySet<string>>(new Set());
  const chosen = visibleSelection(selected, list);
  const editing = useKVEditor(kvId);
  const rowH = useSetting("ui.kv.row_height");
  const overscan = useSetting("ui.kv.overscan");

  // The store version the list was read at: a later live version means someone wrote since, so Refresh lights up.
  const [seen, setSeen] = useState({ at: 0, version: 0 });
  if (q.dataUpdatedAt && q.dataUpdatedAt !== seen.at) setSeen({ at: q.dataUpdatedAt, version: v.stats.version });
  const changed = seen.at > 0 && v.stats.version > seen.version;

  const scroller = useRef<HTMLDivElement>(null);
  // oxlint-disable-next-line react/incompatible-library -- the component opts out of the compiler ("use no memo" above)
  const virt = useVirtualizer({ count: list.length, getScrollElement: () => scroller.current, estimateSize: () => rowH, overscan });
  const items = virt.getVirtualItems();

  // The next page once the last rows come near (infinite scroll by cursor).
  const lastIndex = items.at(-1)?.index ?? -1;
  const { hasNextPage, isFetchingNextPage, fetchNextPage } = q;
  useEffect(() => {
    if (hasNextPage && !isFetchingNextPage && lastIndex >= list.length - 1 - overscan) void fetchNextPage();
  }, [lastIndex, list.length, overscan, hasNextPage, isFetchingNextPage, fetchNextPage]);

  const pickNs = (n: string) => {
    onNsChange(n);
    setSelected(new Set());
  };
  const toggle = (key: string, on: boolean) =>
    setSelected((cur) => {
      const n = new Set(cur);
      if (on) n.add(key);
      else n.delete(key);
      return n;
    });
  const clear = () => setSelected(new Set());
  const all = list.length > 0 && chosen.length === list.length;

  // The picker lists every namespace the view knows, and the current one even after it was emptied.
  const spaces = v.namespaces.some((n) => n.name === ns) ? v.namespaces : [...v.namespaces, { name: ns, keys: 0 }];
  const nsKeys = spaces.find((n) => n.name === ns)?.keys ?? 0;

  /** Arrow keys move between rows; the row's shortcuts run its menu's actions. */
  const onRowKey = (e: KeyboardEvent<HTMLDivElement>, i: number, k: KVKey) => {
    const go = (to: number) => {
      if (to < 0 || to >= list.length) return;
      e.preventDefault();
      virt.scrollToIndex(to);
      requestAnimationFrame(() => scroller.current?.querySelector<HTMLElement>(`[data-index="${to}"]`)?.focus());
    };
    if (e.key === "ArrowDown") return go(i + 1);
    if (e.key === "ArrowUp") return go(i - 1);
    if (e.key === " ") return (e.preventDefault(), toggle(k.key, !selected.has(k.key)));
    const n = e.nativeEvent;
    const hit = (s?: string[]) => !!s && matchesChord(n, s);
    const bulk = selected.has(k.key) && chosen.length > 1 ? chosen : [k.key];
    if (hit(shortcutOf.edit())) openKVEditor({ kvId, ns, key: k.key });
    else if (hit(shortcutOf.delete()) || (e.key === "Backspace" && (e.metaKey || e.ctrlKey))) void deleteKeys(envId, kvId, ns, bulk, bulk.length === 1 ? k.version : undefined).then((ok) => ok && clear());
    else if (hit(shortcutOf.copyValue())) void copyValue(kvId, ns, k.key);
    else if (hit(shortcutOf.copyKey())) copyKey(k.key);
    else if (hit(shortcutOf.expire())) openKVDialog({ kind: "expire", kvId, ns, key: k.key, expiresAt: k.expiresAt });
    else return;
    e.preventDefault();
    e.stopPropagation();
  };

  const filtering = !!typed.trim();

  return (
    <div className="flex min-h-0 flex-1 flex-col gap-1.5">
      <Toolbar>
        <Select
          aria-label="Namespace"
          className="h-7 w-32 min-w-0 shrink-0"
          value={nsValue(ns)}
          onChange={(s) => pickNs(s.slice(3))}
          items={spaces.map((n) => ({ value: nsValue(n.name), label: nsLabel(n.name), hint: compact(n.keys) }))}
        />
        <SearchInput value={typed} onChange={setTyped} placeholder="Key prefix (user/ or a word)" aria-label="Key prefix" spellCheck={false} className="min-w-0 flex-1 [&_input]:h-7 [&_input]:font-mono" />
        <Tip content={changed ? "Someone wrote since this list loaded: reload it" : "Reload the list"}>
          <span className="relative">
            <IconButton label="Reload keys" icon={RefreshCw} size="icon-sm" variant="ghost" onClick={() => q.refetch()} />
            <AnimatePresence>
              {changed && <motion.span key="dot" className="pointer-events-none absolute top-0.5 right-0.5 size-1.5 rounded-full bg-accent" initial={{ scale: 0.5, opacity: 0 }} animate={{ scale: 1, opacity: 1 }} exit={{ scale: 0.5, opacity: 0, transition: { duration: 0.1 } }} />}
            </AnimatePresence>
          </span>
        </Tip>
        <IconButton label="Import keys…" icon={Upload} size="icon-sm" variant="ghost" onClick={() => openKVDialog({ kind: "import", kvId, ns })} />
        <IconButton label={`Export ${nsLabel(ns)} (NDJSON)`} icon={Download} size="icon-sm" variant="ghost" onClick={() => exportKeys(envId, kvId, ns)} />
        <Button size="xs" variant="secondary" icon={Plus} onClick={() => openKVDialog({ kind: "new", kvId, ns })}>
          New key
        </Button>
      </Toolbar>

      {/* Always one row high: the hint, or the bulk actions once something is selected. */}
      <div className="flex h-7 shrink-0 items-center gap-2 px-1.5 text-2xs">
        {/* oxlint-disable-next-line jsx-a11y/label-has-associated-control -- Checkbox renders the input inside */}
        <label className="flex items-center" title={all ? "Select none" : "Select every loaded key"}>
          <Checkbox checked={all} disabled={!list.length} label="Select all loaded keys" onChange={(on) => setSelected(on ? new Set(list.map((k) => k.key)) : new Set())} />
        </label>
        <BulkBar count={chosen.length} ordered={v.capabilities.orderedList} store={v.store} onDelete={() => deleteKeys(envId, kvId, ns, chosen).then((ok) => ok && clear())} onCopy={() => copyKeys(chosen)} onClear={clear} />
      </div>

      <div className={cn(COLS, "h-6 shrink-0 font-mono text-[10px] tracking-wide text-fg-subtle uppercase")} style={{ scrollbarGutter: "stable" }} aria-hidden>
        <span />
        <span>Key</span>
        <span>Value</span>
        <span className="text-right">Size</span>
        <span className="text-right">Ver</span>
        <span className="text-right">Expires</span>
        <span />
      </div>

      <div
        ref={scroller}
        role="grid"
        aria-label={`Keys in ${nsLabel(ns)}`}
        aria-rowcount={list.length}
        className="min-h-0 flex-1 overflow-y-auto rounded-md bg-bg/60 shadow-[inset_0_0_0_1px_var(--color-line)] [scrollbar-width:thin]"
        style={{ scrollbarGutter: "stable" }}
      >
        {q.isPending ? (
          <div aria-busy aria-label="Loading keys">
            {Array.from({ length: 8 }, (_, i) => (
              <div key={i} className={COLS} style={{ height: rowH }}>
                <span />
                <Skeleton className="h-3" />
                <Skeleton className="h-3" />
                <Skeleton className="h-3" />
                <Skeleton className="h-3" />
                <Skeleton className="h-3" />
              </div>
            ))}
          </div>
        ) : q.isError ? (
          <Problem error={q.error} onRetry={() => q.refetch()} className="m-1.5" />
        ) : !list.length ? (
          filtering ? (
            <EmptyState icon={KeyRound} title={`No keys start with “${typed.trim()}”`} body={`In ${nsLabel(ns)}. Prefixes match from the first character and are case sensitive.`} action={<Button size="sm" variant="secondary" icon={X} onClick={() => setTyped("")}>Clear filter</Button>} />
          ) : ns && !nsKeys ? (
            <EmptyState
              icon={Eraser}
              title={`${ns} is empty`}
              body="Its keys were deleted or expired. A namespace exists while it holds keys: write one to bring it back."
              action={
                <div className="flex gap-2">
                  <Button size="sm" variant="secondary" onClick={() => pickNs("")}>
                    Show default namespace
                  </Button>
                  <Button size="sm" variant="ghost" icon={Plus} onClick={() => openKVDialog({ kind: "new", kvId, ns })}>
                    New key here
                  </Button>
                </div>
              }
            />
          ) : (
            <Teach v={v} kvId={kvId} ns={ns} />
          )
        ) : (
          <div className="relative" style={{ height: virt.getTotalSize() }}>
            {items.map((it) => {
              const k = list[it.index]!;
              return (
                <Row
                  key={k.key}
                  index={it.index}
                  top={it.start}
                  height={rowH}
                  k={k}
                  envId={envId}
                  kvId={kvId}
                  open={editing?.key === k.key && editing.ns === ns}
                  checked={selected.has(k.key)}
                  bulk={selected.has(k.key) && chosen.length > 1 ? chosen : null}
                  onCheck={(on) => toggle(k.key, on)}
                  onKey={(e) => onRowKey(e, it.index, k)}
                  onDeleted={clear}
                />
              );
            })}
          </div>
        )}
      </div>

      <div className="flex h-7 shrink-0 items-center gap-2 font-mono text-2xs text-fg-subtle tabular">
        <span className="w-4 shrink-0">{q.isFetching && !q.isPending && <SpinnerScan size={12} />}</span>
        <span className="flex-1 truncate">
          {q.data ? (
            <>
              <Tick value={list.length.toLocaleString()} className="min-w-[5ch] justify-items-end" /> {hasNextPage ? "loaded" : list.length === 1 ? "key" : "keys"}
              {!filtering && ` of ${nsKeys.toLocaleString()} in ${nsLabel(ns)}`}
            </>
          ) : null}
        </span>
        {hasNextPage && (
          <Button size="xs" variant="ghost" onClick={() => fetchNextPage()}>
            Load more
          </Button>
        )}
      </div>
    </div>
  );
}

function BulkBar({ count, ordered, store, onDelete, onCopy, onClear }: { count: number; ordered: boolean; store: string; onDelete(): Promise<unknown>; onCopy(): void; onClear(): void }) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  return (
    <div className="relative h-full min-w-0 flex-1">
      <AnimatePresence initial={false} mode="popLayout">
        {count ? (
          <motion.div
            key="bulk"
            className="absolute inset-0 flex items-center gap-1"
            initial={{ opacity: 0, y: reduce ? 0 : 4 }}
            animate={{ opacity: 1, y: 0 }}
            exit={{ opacity: 0, y: reduce ? 0 : -4, transition: { duration: 0.1 } }}
            transition={spring}
          >
            <span className="mr-1 font-medium text-fg tabular">{count} selected</span>
            <Button size="xs" variant="secondary" onClick={onDelete}>
              Delete {count}…
            </Button>
            <Button size="xs" variant="ghost" onClick={onCopy}>
              Copy keys
            </Button>
            <span className="flex-1" />
            <Button size="xs" variant="ghost" onClick={onClear}>
              Clear
            </Button>
          </motion.div>
        ) : (
          <motion.span
            key="hint"
            className={cn("absolute inset-0 flex items-center truncate", ordered ? "text-fg-subtle" : "text-warning")}
            initial={{ opacity: 0 }}
            animate={{ opacity: 1 }}
            exit={{ opacity: 0, transition: { duration: 0.1 } }}
            transition={spring}
            title={ordered ? undefined : `The ${store} store lists keys in no order and may show one twice; the list hides repeats.`}
          >
            {ordered ? "Sorted by key · click a row to edit · right-click for its actions" : `Order not guaranteed (${store}) · repeats hidden`}
          </motion.span>
        )}
      </AnimatePresence>
    </div>
  );
}

function Row({
  index,
  top,
  height,
  k,
  envId,
  kvId,
  open,
  checked,
  bulk,
  onCheck,
  onKey,
  onDeleted,
}: {
  index: number;
  top: number;
  height: number;
  k: KVKey;
  envId: string;
  kvId: string;
  open: boolean;
  checked: boolean;
  bulk: string[] | null;
  onCheck(on: boolean): void;
  onKey(e: KeyboardEvent<HTMLDivElement>): void;
  onDeleted(): void;
}) {
  const chars = useSetting("ui.kv.preview_chars");
  const menu = () => keyMenu(envId, kvId, k, bulk, onDeleted);
  const edit = () => openKVEditor({ kvId, ns: k.ns, key: k.key });
  const name = shownKey(k.key);
  return (
    <div
      role="row"
      aria-rowindex={index + 1}
      aria-selected={checked}
      data-index={index}
      tabIndex={0}
      onClick={edit}
      onKeyDown={onKey}
      onContextMenu={(e) => openContextMenu(e, menu)}
      className={cn(
        COLS,
        "group absolute top-0 left-0 w-full cursor-default text-left outline-none transition-[background-color] duration-[calc(120ms*var(--k-dur,1))] ease-out focus-visible:bg-accent/[0.08] focus-visible:shadow-[inset_2px_0_0_var(--color-accent)]",
        open ? "bg-accent/12" : checked ? "bg-accent/[0.07] hover:bg-accent/[0.1]" : "hover:bg-tint/[0.035]",
      )}
      style={{ height, transform: `translateY(${top}px)` }}
    >
      <span role="gridcell" className="flex items-center">
        {/* oxlint-disable-next-line jsx-a11y/label-has-associated-control, jsx-a11y/click-events-have-key-events, jsx-a11y/no-noninteractive-element-interactions -- Checkbox renders the input inside; its click must not open the editor */}
        <label className="flex items-center" onClick={(e) => e.stopPropagation()}>
          <Checkbox checked={checked} label={`Select ${name}`} onChange={onCheck} />
        </label>
      </span>
      <span role="gridcell" className="truncate font-mono text-[11px] text-fg" title={name}>
        {name}
      </span>
      <span role="gridcell" className={cn("truncate text-xs", k.preview === undefined || !k.size ? "text-fg-subtle italic" : "text-fg-muted")} title={k.contentType || "no content type"}>
        {previewOf(k, chars)}
      </span>
      <span role="gridcell" className="text-right font-mono text-2xs text-fg-subtle tabular">
        {bytes(k.size)}
      </span>
      <span role="gridcell" className="truncate text-right font-mono text-2xs text-fg-subtle tabular" title={`Version ${k.version}: the store version of its last write`}>
        {compact(k.version)}
      </span>
      <span role="gridcell" className="text-right font-mono text-2xs tabular">
        <Expiry at={k.expiresAt} />
      </span>
      <span role="gridcell" className="flex justify-end">
        <IconButton
          label={`Actions for ${name}`}
          icon={Ellipsis}
          size="icon-sm"
          variant="ghost"
          className="size-5 opacity-0 transition-[opacity] duration-[calc(120ms*var(--k-dur,1))] group-focus-within:opacity-100 group-hover:opacity-100"
          onClick={(e) => {
            e.stopPropagation();
            openContextMenu(e, menu);
          }}
        />
      </span>
    </div>
  );
}

/** No keys yet: how to write the first one, from the dashboard, curl or a service. */
function Teach({ v, kvId, ns }: { v: KVView; kvId: string; ns: string }) {
  const curl = snippet("curl", v.name);
  const ts = snippet("ts", v.name).split("\n").slice(3, 5).join("\n");
  return (
    <div className="flex flex-col items-center gap-4 px-4 py-8 text-center">
      <EmptyState
        icon={KeyRound}
        title={ns ? `No keys in ${ns} yet` : "No keys yet"}
        body="Write one here, or from a connected service: Connect to key-value on its card stages the URL and token."
        action={
          <Button size="sm" variant="primary" icon={Plus} onClick={() => openKVDialog({ kind: "new", kvId, ns })}>
            New key
          </Button>
        }
      />
      {[
        { label: "curl", code: curl },
        { label: "TypeScript", code: ts },
      ].map((s) => (
        <div key={s.label} className="flex w-full flex-col gap-1 text-left">
          <span className="text-2xs text-fg-subtle">{s.label}</span>
          <div className="relative">
            <pre className="overflow-x-auto rounded-md bg-canvas p-2.5 pr-9 font-mono text-2xs leading-5 whitespace-pre text-fg-muted shadow-[inset_0_0_0_1px_var(--color-line)] [scrollbar-width:thin]">{s.code}</pre>
            <CopyButton text={s.code} what={`${s.label} example`} className="absolute top-1.5 right-1.5" />
          </div>
        </div>
      ))}
    </div>
  );
}


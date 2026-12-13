"use no memo";
/* oxlint-disable jsx-a11y/prefer-tag-over-role -- a virtualised listbox and chip group; <select>/<option> can't hold rows like these */
// Redis: the key list (SCAN with a pattern, type chips, TTL, size) beside the
// selected key's value (a string as text or JSON, other types as a grid).
import { useQueryClient } from "@tanstack/react-query";
import { useVirtualizer } from "@tanstack/react-virtual";
import { Copy, KeyRound, Play, RefreshCw, Terminal } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { cn } from "@/lib/cn";
import { copy } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { SearchInput } from "@/ui/input";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { Grid } from "./Grid";
import { JsonTree } from "./JsonTree";
import { readCommand, redisKeys, redisSize, redisValueView, rowCount, scanPattern, ttlLabel, type RedisKey } from "./logic";
import { Problem, Toolbar, TypeChip } from "./parts";
import { dk, useBrowse, type useObjects } from "./queries";
import { openQuery } from "./store";

const TYPES = ["string", "hash", "list", "set", "zset", "stream"] as const;

function useDebounced<T>(v: T, ms: number): T {
  const [d, setD] = useState(v);
  useEffect(() => {
    const t = setTimeout(() => setD(v), ms);
    return () => clearTimeout(t);
  }, [v, ms]);
  return d;
}

export function RedisBrowser({ resourceId, objects }: { resourceId: string; objects: ReturnType<typeof useObjects> }) {
  const qc = useQueryClient();
  const delay = useSetting("ui.data.key_search_debounce");
  const rowH = useSetting("ui.data.row_height");
  const spaces = objects.data ?? [];
  const [space, setSpace] = useState("db0");
  const [q, setQ] = useState("");
  const pattern = scanPattern(useDebounced(q, delay));
  const [types, setTypes] = useState<string[]>([]);
  const [key, setKey] = useState<RedisKey | null>(null);
  const req = { name: space, pattern };
  const list = useBrowse(resourceId, req);
  const all = (list.data?.pages ?? []).flatMap((p) => redisKeys(p));
  const keys = types.length ? all.filter((k) => types.includes(k.type)) : all;
  const scroller = useRef<HTMLDivElement>(null);
  // oxlint-disable-next-line react/incompatible-library -- the component opts out of the compiler ("use no memo" above)
  const v = useVirtualizer({ count: keys.length, getScrollElement: () => scroller.current, estimateSize: () => rowH, overscan: 12 });

  const menu = (k: RedisKey) => [
    { kind: "item" as const, label: "Open", icon: KeyRound, onSelect: () => setKey(k) },
    { kind: "item" as const, label: "Copy key", icon: Copy, onSelect: () => void copy(k.key, "key") },
    { kind: "item" as const, label: "Inspect in console", icon: Terminal, onSelect: () => openQuery(resourceId, readCommand(k)) },
  ];

  return (
    <div className="flex h-full min-h-0 gap-2">
      <div className="flex min-w-0 flex-1 flex-col">
        <Toolbar>
          <SearchInput value={q} onChange={setQ} placeholder="Keys (user:* or a word)" aria-label="Key pattern" className="min-w-0 flex-1 [&_input]:h-7" />
          {spaces.length > 1 && (
            <Select
              aria-label="Database"
              className="h-7 w-24 min-w-0"
              value={space}
              onChange={(s) => {
                setSpace(s);
                setKey(null);
              }}
              items={spaces.map((o) => ({ value: o.name, label: `${o.name} · ${rowCount(o.rows)}` }))}
            />
          )}
          <IconButton label="Rescan" icon={RefreshCw} size="icon-sm" onClick={() => qc.resetQueries({ queryKey: dk.browse(resourceId, req) })} />
        </Toolbar>
        <div className="mt-1 flex h-6 shrink-0 items-center gap-1 overflow-x-auto" role="group" aria-label="Filter by type">
          {TYPES.map((t) => {
            const on = types.includes(t);
            return (
              <button
                key={t}
                type="button"
                aria-pressed={on}
                onClick={() => setTypes(on ? types.filter((x) => x !== t) : [...types, t])}
                className={cn(
                  "rounded-full transition-[opacity,scale,box-shadow] duration-[calc(140ms*var(--k-dur,1))] ease-out active:scale-90",
                  types.length && !on ? "opacity-40 hover:opacity-80" : "opacity-100",
                  on && "shadow-[0_0_0_1px_currentColor]",
                )}
              >
                <TypeChip type={t} />
              </button>
            );
          })}
        </div>
        <div ref={scroller} className="mt-1 min-h-0 flex-1 overflow-y-auto rounded-md bg-bg/60 shadow-[inset_0_0_0_1px_var(--color-line)]" role="listbox" aria-label="Keys">
          {list.isPending ? (
            Array.from({ length: 8 }, (_, i) => (
              <div key={i} className="flex items-center gap-2 px-2" style={{ height: rowH }}>
                <Skeleton className="h-3 flex-1" />
                <Skeleton className="h-3 w-10" />
              </div>
            ))
          ) : list.isError ? (
            <Problem error={list.error} onRetry={() => list.refetch()} className="m-1.5" />
          ) : keys.length ? (
            <div className="relative" style={{ height: v.getTotalSize() }}>
              {v.getVirtualItems().map((it) => {
                const k = keys[it.index]!;
                const active = key?.key === k.key;
                return (
                  <button
                    key={k.key}
                    type="button"
                    role="option"
                    aria-selected={active}
                    onClick={() => setKey(k)}
                    onContextMenu={(e) => openContextMenu(e, menu(k))}
                    title={`${k.key}\n${k.type} · ${redisSize(k.type, k.size)} · TTL ${ttlLabel(k.ttl)}`}
                    className={cn("absolute top-0 left-0 flex w-full items-center gap-1.5 px-2 text-left", active ? "bg-accent/12 text-fg" : "text-fg-muted hover:bg-white/[0.035] hover:text-fg")}
                    style={{ height: rowH, transform: `translateY(${it.start}px)` }}
                  >
                    <span className="min-w-0 flex-1 truncate font-mono text-[11px]">{k.key}</span>
                    <TypeChip type={k.type} />
                    <span className={cn("w-7 shrink-0 text-right font-mono text-[10px] tabular", k.ttl === null ? "text-danger" : "text-fg-subtle")}>{ttlLabel(k.ttl)}</span>
                  </button>
                );
              })}
            </div>
          ) : (
            <p className="px-3 py-6 text-xs text-fg-subtle">{pattern === "*" && !types.length ? "This database has no keys." : "No keys match."}</p>
          )}
        </div>
        <div className="flex h-8 shrink-0 items-center gap-2 font-mono text-2xs text-fg-subtle tabular">
          <span className="flex-1 truncate">{list.data ? `${keys.length.toLocaleString()}${types.length ? ` of ${all.length.toLocaleString()}` : ""} keys${list.hasNextPage ? "+" : ""}` : ""}</span>
          {list.hasNextPage && (
            <Button size="xs" variant="ghost" onClick={() => list.fetchNextPage()}>
              Scan more
            </Button>
          )}
        </div>
      </div>
      <div className="flex min-w-0 flex-1 flex-col">
        {key ? <KeyValue key={`${space}/${key.key}`} resourceId={resourceId} space={space} k={key} /> : <EmptyState icon={KeyRound} title="Pick a key" body="Its value shows here: strings as text or JSON, hashes, lists, sets, sorted sets and streams as rows." />}
      </div>
    </div>
  );
}

function KeyValue({ resourceId, space, k }: { resourceId: string; space: string; k: RedisKey }) {
  const q = useBrowse(resourceId, { name: space, key: k.key });
  const pages = q.data?.pages ?? [];
  const first = pages[0];
  const rows = pages.flatMap((p) => p.rows);
  const view = first && pages.length === 1 ? redisValueView(first) : { kind: "grid" as const };
  const truncated = pages.some((p) => p.truncated);
  return (
    <>
      <Toolbar>
        <span className="min-w-0 flex-1 truncate font-mono text-xs text-fg" title={k.key}>
          {k.key}
        </span>
        <TypeChip type={k.type} />
        <span className="font-mono text-2xs text-fg-subtle tabular">{redisSize(k.type, k.size)}</span>
        <IconButton label="Copy key" icon={Copy} size="icon-sm" onClick={() => copy(k.key, "key")} />
        <IconButton label="Query in console" icon={Play} size="icon-sm" onClick={() => openQuery(resourceId, readCommand(k))} />
      </Toolbar>
      <div className="mt-1 flex min-h-0 flex-1 flex-col">
        {q.isError ? (
          <Problem error={q.error} onRetry={() => q.refetch()} />
        ) : view.kind === "text" ? (
          <div className="min-h-0 flex-1 overflow-auto rounded-md bg-bg/60 p-2.5 shadow-[inset_0_0_0_1px_var(--color-line)]">
            {view.json !== undefined ? <JsonTree value={view.json} /> : <pre className="font-mono text-[11px] leading-[18px] break-all whitespace-pre-wrap text-fg">{view.text}</pre>}
            {truncated && <p className="mt-2 text-2xs text-fg-subtle">Cut at db.explorer.max_cell_bytes; raise it in Settings to see the whole value.</p>}
          </div>
        ) : (
          <Grid
            label={`Value of ${k.key}`}
            columns={first?.columns ?? []}
            rows={rows}
            loading={q.isPending}
            className="flex-1"
            footer={
              (q.hasNextPage || truncated) && (
                <div className="sticky left-0 flex h-10 items-center justify-center gap-3 font-sans text-xs text-fg-subtle">
                  {q.hasNextPage && (
                    <Button size="xs" onClick={() => q.fetchNextPage()}>
                      Load more
                    </Button>
                  )}
                  {truncated && <span>Some values were cut at the server's limits.</span>}
                </div>
              )
            }
          />
        )}
      </div>
    </>
  );
}

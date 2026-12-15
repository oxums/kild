/* oxlint-disable jsx-a11y/prefer-tag-over-role -- a listbox of rich rows; <select>/<option> can't hold icons and counts */
// Browse: the object list on the left (filter, kind icons, estimated rows) and
// the selected table's or collection's rows on the right, paged with Load
// more. Redis gets its own browser (RedisBrowser.tsx).
import { useQueryClient } from "@tanstack/react-query";
import { Braces, Copy, Database, Play, RefreshCw, Table2, TextSearch } from "lucide-react";
import { useDeferredValue, useState, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { copy } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { SearchInput } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { Grid } from "./Grid";
import { JsonTree } from "./JsonTree";
import { documentEngine, objectId, objectNoun, rowCount, rowsToObjects, starterQuery } from "./logic";
import { KindIcon, Problem, Toolbar } from "./parts";
import { dk, useBrowse, useObjects } from "./queries";
import { RedisBrowser } from "./RedisBrowser";
import { openQuery } from "./store";
import type { DbObject, Engine, Result } from "./types";

export function Explorer({ resourceId, engine }: { resourceId: string; engine: Engine }) {
  const objects = useObjects(resourceId, true);
  if (engine === "redis") return <RedisBrowser resourceId={resourceId} objects={objects} />;
  return <TableBrowser resourceId={resourceId} engine={engine} objects={objects} />;
}

function TableBrowser({ resourceId, engine, objects }: { resourceId: string; engine: Engine; objects: ReturnType<typeof useObjects> }) {
  const width = useSetting("ui.data.objects_width");
  const [picked, setPicked] = useState<DbObject | null>(null);
  const list = objects.data ?? [];
  // The first table is open from the start: one click less.
  const current = picked && list.some((o) => objectId(o) === objectId(picked)) ? picked : (list[0] ?? null);

  return (
    <div className="flex h-full min-h-0 gap-2">
      <ObjectList resourceId={resourceId} engine={engine} objects={objects} current={current} onPick={setPicked} style={{ width }} />
      <div className="flex min-w-0 flex-1 flex-col">
        {objects.isError ? null : current ? (
          <Rows key={objectId(current)} resourceId={resourceId} engine={engine} object={current} />
        ) : objects.isPending ? (
          <Grid label="Loading" columns={[]} rows={[]} loading className="mt-10 flex-1" />
        ) : (
          <EmptyState icon={Table2} title={`No ${objectNoun(engine).many.toLowerCase()} yet`} body="Create one from the Query section or let your app's migrations run, then refresh." />
        )}
      </div>
    </div>
  );
}

function ObjectList({
  resourceId,
  engine,
  objects,
  current,
  onPick,
  style,
}: {
  resourceId: string;
  engine: Engine;
  objects: ReturnType<typeof useObjects>;
  current: DbObject | null;
  onPick(o: DbObject): void;
  style: { width: number };
}) {
  const [q, setQ] = useState("");
  const dq = useDeferredValue(q.trim().toLowerCase());
  const list = (objects.data ?? []).filter((o) => !dq || objectId(o).toLowerCase().includes(dq));
  const schemas = new Set((objects.data ?? []).map((o) => o.schema ?? ""));
  const showSchema = schemas.size > 1;

  const menu = (o: DbObject): MenuEntry[] => [
    { kind: "item", label: "Browse", icon: Table2, onSelect: () => onPick(o) },
    { kind: "item", label: "Query in console", icon: Play, onSelect: () => openQuery(resourceId, starterQuery(engine, o)) },
    { kind: "separator" },
    { kind: "item", label: "Copy name", icon: Copy, onSelect: () => void copy(o.name, "name") },
    ...(o.schema ? [{ kind: "item", label: "Copy qualified name", icon: Copy, onSelect: () => void copy(objectId(o), "name") } as MenuEntry] : []),
  ];

  return (
    <div className="flex shrink-0 flex-col" style={style}>
      <Toolbar>
        <SearchInput value={q} onChange={setQ} placeholder={objectNoun(engine).many} aria-label="Filter objects" className="min-w-0 flex-1 [&_input]:h-7" />
        <IconButton label="Refresh" icon={RefreshCw} size="icon-sm" onClick={() => objects.refetch()} />
      </Toolbar>
      <div className="mt-1.5 min-h-0 flex-1 overflow-y-auto" role="listbox" aria-label="Tables and collections">
        {objects.isPending ? (
          Array.from({ length: 6 }, (_, i) => (
            <div key={i} className="flex h-7 items-center gap-2 px-2">
              <Skeleton className="size-3.5" />
              <Skeleton className="h-3 flex-1" />
            </div>
          ))
        ) : objects.isError ? (
          <Problem error={objects.error} onRetry={() => objects.refetch()} />
        ) : list.length ? (
          list.map((o) => {
            const active = current && objectId(current) === objectId(o);
            return (
              <button
                key={objectId(o)}
                type="button"
                role="option"
                aria-selected={!!active}
                onClick={() => onPick(o)}
                onDoubleClick={() => openQuery(resourceId, starterQuery(engine, o))}
                onContextMenu={(e) => openContextMenu(e, menu(o))}
                title={`${objectId(o)} · ${o.kind}${o.rows >= 0 ? ` · about ${o.rows.toLocaleString()} rows` : ""}\nDouble-click to query it`}
                className={cn(
                  "flex h-7 w-full items-center gap-2 rounded-xs px-2 text-left text-[13px] transition-[background-color,color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out active:scale-[0.98]",
                  active ? "bg-surface-3 text-fg" : "text-fg-muted hover:bg-tint/[0.04] hover:text-fg",
                )}
              >
                <KindIcon kind={o.kind} className={active ? "text-accent" : "text-fg-subtle"} />
                <span className="min-w-0 flex-1 truncate">
                  {showSchema && o.schema && <span className="text-fg-subtle">{o.schema}.</span>}
                  {o.name}
                </span>
                <span className="shrink-0 font-mono text-2xs text-fg-subtle tabular">{rowCount(o.rows)}</span>
              </button>
            );
          })
        ) : (
          <p className="px-2 py-3 text-xs text-fg-subtle">{dq ? `Nothing matches “${q}”.` : "Nothing here yet."}</p>
        )}
      </div>
    </div>
  );
}

function Rows({ resourceId, engine, object }: { resourceId: string; engine: Engine; object: DbObject }) {
  const qc = useQueryClient();
  const req = { schema: object.schema, name: object.name };
  const q = useBrowse(resourceId, req);
  const [view, setView] = useState<"json" | "grid">(documentEngine(engine) ? "json" : "grid");
  const pages = q.data?.pages ?? [];
  const first = pages[0];
  const columns = first?.columns ?? [];
  const rows = pages.flatMap((p) => p.rows);
  const truncated = pages.some((p) => p.truncated);
  const elapsed = pages.at(-1)?.elapsedMs;

  const footer = (q.hasNextPage || truncated) && (
    <div className="sticky left-0 flex h-10 items-center justify-center gap-3 px-3 font-sans text-xs text-fg-subtle">
      {q.hasNextPage && (
        <Button size="xs" variant="secondary" onClick={() => q.fetchNextPage()}>
          Load more
        </Button>
      )}
      {truncated && <span title="Raise db.explorer.max_rows or db.explorer.max_cell_bytes in Settings to see more">Some rows or long values were cut at the server's limits.</span>}
    </div>
  );

  return (
    <>
      <Toolbar className="pl-0.5">
        <KindIcon kind={object.kind} className="text-fg-subtle" />
        <span className="min-w-0 truncate font-mono text-xs text-fg">{objectId(object)}</span>
        <span className="min-w-0 flex-1 truncate font-mono text-2xs text-fg-subtle tabular">
          {first ? `${rows.length.toLocaleString()}${q.hasNextPage ? "+" : ""} · ${elapsed}ms` : ""}
        </span>
        {documentEngine(engine) && (
          <Segmented
            size="sm"
            aria-label="Document view"
            value={view}
            onChange={setView}
            showLabel="active"
            items={[
              { value: "json", label: "JSON", icon: Braces },
              { value: "grid", label: "Table", icon: Table2 },
            ]}
          />
        )}
        <IconButton label="Query in console" icon={TextSearch} size="icon-sm" onClick={() => openQuery(resourceId, starterQuery(engine, object))} />
        <IconButton label="Reload" icon={RefreshCw} size="icon-sm" onClick={() => qc.resetQueries({ queryKey: dk.browse(resourceId, req) })} />
      </Toolbar>
      <div className="mt-1.5 flex min-h-0 flex-1 flex-col">
        {q.isError ? (
          <Problem error={q.error} onRetry={() => q.refetch()} />
        ) : view === "json" && documentEngine(engine) ? (
          <Documents result={first} rows={rows} loading={q.isPending} footer={footer} />
        ) : (
          <Grid
            label={`Rows of ${objectId(object)}`}
            columns={columns}
            rows={rows}
            loading={q.isPending}
            footer={footer}
            empty={<p className="sticky left-0 px-3 py-6 font-sans text-xs text-fg-subtle">No rows.</p>}
            className="flex-1"
          />
        )}
      </div>
    </>
  );
}

/** Mongo documents as collapsible JSON cards. content-visibility keeps long pages cheap to render. */
function Documents({ result, rows, loading, footer }: { result?: Result; rows: unknown[][]; loading: boolean; footer: ReactNode }) {
  if (loading)
    return (
      <div className="flex flex-col gap-1.5">
        {Array.from({ length: 5 }, (_, i) => (
          <Skeleton key={i} className="h-[30px] rounded-sm" />
        ))}
      </div>
    );
  const docs = result ? rowsToObjects(result.columns, rows) : [];
  if (!docs.length) return <EmptyState icon={Database} title="No documents" body="Nothing in here yet." />;
  return (
    <div className="min-h-0 flex-1 overflow-y-auto rounded-md bg-bg/60 p-1.5 shadow-[inset_0_0_0_1px_var(--color-line)]">
      {docs.map((d, i) => {
        const id = (d as Record<string, unknown> | null)?.["_id"];
        return (
          <div key={typeof id === "string" ? id : i} className="mb-1 rounded-sm bg-surface/60 px-1.5 py-1 [contain-intrinsic-size:auto_28px] [content-visibility:auto] last:mb-0">
            <JsonTree value={d} />
          </div>
        );
      })}
      {footer}
    </div>
  );
}

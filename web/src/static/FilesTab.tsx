// A static site's Files tab (Netlify's deploy file browser): every file of a
// kept deployment, virtualised so 20,000 rows scroll smoothly, with a filter
// (words, .ext, is:hashed, is:gzip, is:br), the content type, size, and badges
// for hashed (cached as immutable) and compressed copies. Open, Copy URL,
// Copy path and Copy hash from a row's context menu or its ⋯ button.
import { useVirtualizer } from "@tanstack/react-virtual";
import { FileX, FolderTree, Lock, MoreHorizontal, RotateCw } from "lucide-react";
import { useDeferredValue, useMemo, useRef, useState, type CSSProperties } from "react";
import type { Resource } from "@/api/types";
import { cn } from "@/lib/cn";
import { ago, bytes } from "@/lib/format";
import { errorText } from "@/panel/ops";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import { SearchInput } from "@/ui/input";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import { useStaticFiles, useStaticSite, type StaticFile, type StaticSite } from "./api";
import { fileUrl, filesLabel, filterFiles, originLabel, typeLabel } from "./logic";
import { fileMenu, takeFilesPick } from "./ops";
import { useStaticSetting } from "./settings";

export function StaticFilesTab({ resource }: { resource: Resource }) {
  const site = useStaticSite(resource.id);
  const s = site.data;
  const [picked, setPicked] = useState(() => takeFilesPick(resource.id) ?? "");
  const kept = (s?.deployments ?? []).filter((d) => d.kept);
  const dep = picked && kept.some((d) => d.deploymentId === picked) ? picked : (s?.live?.deploymentId ?? "");
  const files = useStaticFiles(resource.id, dep, !!dep);
  const [q, setQ] = useState("");
  const deferred = useDeferredValue(q);
  const all = files.data?.files;
  const shown = useMemo(() => (all ? filterFiles(all, deferred) : []), [all, deferred]);
  const stale = q !== deferred || files.isPlaceholderData;

  if (site.isPending) return <Loading />;
  if (site.error) return <EmptyState icon={FileX} title="Couldn't load the site" body={errorText(site.error)} action={<Retry onClick={() => site.refetch()} />} />;
  if (!s) return null;
  if (!dep)
    return <EmptyState icon={FolderTree} title="Nothing live yet" body="A site's files show here once a deployment is live. Deploy it from the Deployments tab: drop the folder your build writes." />;

  return (
    <div className="flex h-full flex-col gap-2">
      <div className="flex items-center gap-2">
        <Select
          aria-label="Deployment"
          className="min-w-0 flex-1"
          value={dep}
          onChange={setPicked}
          items={kept.map((d) => ({
            value: d.deploymentId,
            label: d.title || d.deploymentId,
            description: [originLabel(d), filesLabel(d.files), bytes(d.bytes, 1), ago(d.createdAt)].filter(Boolean).join(" · "),
            badge: d.live ? "Live" : undefined,
            badgeTone: "accent" as const,
          }))}
        />
      </div>
      <SearchInput value={q} onChange={setQ} placeholder="Filter: words, .css, is:hashed, is:gzip" aria-label="Filter files" spellCheck={false} />
      <div className="flex h-4 items-center gap-2 text-2xs text-fg-subtle tabular">
        {all ? (
          <>
            <span>{shown.length === all.length ? filesLabel(all.length) : `${shown.length.toLocaleString("en-US")} of ${filesLabel(all.length)}`}</span>
            <span>·</span>
            <span>{bytes(files.data!.bytes, 1)}</span>
          </>
        ) : null}
      </div>
      {files.error ? (
        <EmptyState icon={FileX} title="Couldn't list the files" body={errorText(files.error)} action={<Retry onClick={() => files.refetch()} />} />
      ) : !all ? (
        <Loading rows />
      ) : (
        <List site={s} files={shown} live={dep === s.live?.deploymentId} preview={kept.find((d) => d.deploymentId === dep)?.previewUrl} dim={stale} empty={all.length > 0} />
      )}
    </div>
  );
}

const Retry = ({ onClick }: { onClick(): void }) => (
  <Button size="sm" icon={RotateCw} onClick={onClick}>
    Try again
  </Button>
);

function Loading({ rows }: { rows?: boolean }) {
  return (
    <div className="flex flex-col gap-1.5">
      {!rows && <Skeleton className="h-8" />}
      {!rows && <Skeleton className="h-8" />}
      {[0, 1, 2, 3, 4, 5].map((i) => (
        <Skeleton key={i} className="h-6" />
      ))}
    </div>
  );
}

function List({ site, files, live, preview, dim, empty }: { site: StaticSite; files: StaticFile[]; live: boolean; preview?: string; dim: boolean; empty: boolean }) {
  "use no memo"; // @tanstack/react-virtual returns a mutable instance the React Compiler must not memoise
  const rowH = useStaticSetting("ui.static.files.row_height");
  const scroller = useRef<HTMLDivElement>(null);
  // oxlint-disable-next-line react/incompatible-library -- the component opts out of the compiler ("use no memo" above)
  const v = useVirtualizer({ count: files.length, getScrollElement: () => scroller.current, estimateSize: () => rowH, getItemKey: (i) => files[i]!.path, overscan: 12 });
  if (!files.length)
    return <p className="py-8 text-center text-xs text-fg-subtle">{empty ? "No file matches the filter." : "This deployment has no files."}</p>;
  return (
    <div
      ref={scroller}
      className={cn("min-h-0 flex-1 overflow-y-auto overscroll-contain rounded-md bg-canvas/40 shadow-[0_0_0_1px_var(--color-line)] transition-opacity duration-150", dim && "opacity-70")}
    >
      <div className="relative w-full" style={{ height: v.getTotalSize() }}>
        {v.getVirtualItems().map((it) => {
          const f = files[it.index]!;
          return (
            <Row key={it.key} site={site} f={f} live={live} preview={preview} style={{ height: it.size, transform: `translateY(${it.start}px)` }} />
          );
        })}
      </div>
    </div>
  );
}

function Row({ site, f, live, preview, style }: { site: StaticSite; f: StaticFile; live: boolean; preview?: string; style: CSSProperties }) {
  const url = live ? fileUrl(site.url, f.path) : fileUrl(preview, f.path);
  const slash = f.path.lastIndexOf("/");
  return (
    <div
      // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a <button> can't hold the row's own "More" button; Enter opens the file like one
      role="button"
      aria-label={`${f.path}, ${typeLabel(f.type, f.path)}, ${bytes(f.size)}`}
      tabIndex={0}
      style={style}
      onContextMenu={(e) => openContextMenu(e, () => fileMenu(site, f, live, preview))}
      onKeyDown={(e) => e.key === "Enter" && e.target === e.currentTarget && url && window.open(url, "_blank", "noopener,noreferrer")}
      className="group absolute top-0 left-0 flex w-full items-center gap-2 px-2.5 text-xs outline-none hover:bg-tint/[0.04] focus-visible:bg-tint/[0.06] focus-visible:ring-1 focus-visible:ring-accent/60 focus-visible:ring-inset"
    >
      <span className="min-w-0 flex-1 truncate font-mono text-[11.5px]" title={f.path}>
        <span className="text-fg-subtle">{f.path.slice(0, slash + 1)}</span>
        <span className="text-fg">{f.path.slice(slash + 1)}</span>
      </span>
      <span className="flex w-[4.5rem] shrink-0 items-center justify-end gap-1">
        {f.immutable && (
          <Tip content="Hashed name: browsers cache it as immutable (static.cache.assets)">
            <span className="grid size-4 place-items-center rounded-[4px] bg-live/12 text-live">
              <Lock size={9} aria-label="Hashed, immutable" />
            </span>
          </Tip>
        )}
        {f.gzip && <Badge tip="Served gzip-compressed to browsers that accept it">gz</Badge>}
        {f.brotli && <Badge tip="The site ships a Brotli copy (.br)">br</Badge>}
      </span>
      <span className="w-12 shrink-0 truncate text-right text-2xs text-fg-subtle" title={f.type}>
        {typeLabel(f.type, f.path)}
      </span>
      <span className="w-16 shrink-0 text-right font-mono text-[11px] text-fg-muted tabular">{bytes(f.size, 1)}</span>
      <DropdownMenu align="end" entries={fileMenu(site, f, live, preview)} trigger={<IconButton label="More" icon={MoreHorizontal} size="icon-sm" className="size-5 opacity-0 group-hover:opacity-100 group-focus-within:opacity-100 focus-visible:opacity-100" />} />
    </div>
  );
}

function Badge({ tip, children }: { tip: string; children: string }) {
  return (
    <Tip content={tip}>
      <span className="inline-flex h-4 items-center rounded-[4px] bg-tint/[0.07] px-1 font-mono text-[9.5px] leading-none text-fg-muted">{children}</span>
    </Tip>
  );
}

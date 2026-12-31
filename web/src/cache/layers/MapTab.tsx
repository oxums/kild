// The map: what takes the space. Tiles by size (a squarified treemap), grouped
// by project, coloured by kind, striped when long unused. Labels only where
// they fit, small layers added up, arrows move between tiles, and a list for
// everything the picture cannot show.
import { Layers, ListTree, Pin } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useRef, useState, type KeyboardEvent } from "react";
import { cn } from "@/lib/cn";
import { ago, bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { useIsAdmin } from "@/nodes/queries";
import { useSetting } from "@/settings/store";
import { useContextMenu } from "@/ui/context-menu";
import { Dialog, Sheet } from "@/ui/dialog";
import { EmptyState } from "@/ui/empty-state";
import { SearchInput } from "@/ui/input";
import { Button, IconButton } from "@/ui/button";
import { Skeleton } from "@/ui/skeleton";
import { Tip, Truncated } from "@/ui/tooltip";
import { H, hoursText, imageGroup, IMAGES, KIND_LABEL, layerKey, layoutMap, nextTile, tight, type Arrow, type Tile, type TileGroup } from "./logic";
import { groupMenu, layerMenu, mapMenu, type Go } from "./menus";
import { card, Dot, Failed, ImagePanel, kindVar, LayerPanel, Legend, UsageBar, useBox, useKeepTimes } from "./parts";
import { imageUse } from "../logic";
import { useNodeImages } from "../queries";
import { useLayerList, useLayerMap, useRules } from "./queries";
import type { Layer, Shown, ShownGroup, ShownKind } from "./types";

export function MapTab({ project, go, narrow, picked, onPick }: { project: string; go: Go; narrow: boolean; picked: Shown | null; onPick(l: Shown | null): void }) {
  const q = useLayerMap(project);
  const m = q.data;
  const [kind, setKind] = useState<ShownKind | null>(null);
  const stale = useSetting("ui.cache.stale_after");
  const menu = useContextMenu(() => mapMenu(project, go));
  // The images of the server's own machine, like the layers. They are no project's, and only admins may list them.
  const mayList = !!useIsAdmin() && !project;
  const pulled = useNodeImages("", mayList);
  const images = mayList && pulled.data?.images.length ? pulled.data : undefined;
  const limit = useRules("").data?.imagesMaxBytes ?? 0;
  const layers: Shown[] = m?.groups.flatMap((g) => g.top) ?? [];
  // Drawn once both are there: tiles that move aside for the images are a jump.
  const groups: ShownGroup[] | undefined = m && !(mayList && pulled.isPending) ? (images ? [...m.groups, imageGroup(images)] : m.groups) : undefined;
  const all = groups?.flatMap((g) => g.top) ?? [];
  const empty = !!m && !!groups && !m.layers && !images;
  // What is chosen is taken from the newest answer; when it is gone, the largest is shown instead.
  const known = picked && (all.find((l) => layerKey(l) === layerKey(picked)) ?? (!picked.image && m?.layers && m.layers > layers.length ? picked : null));
  const shown = known ?? (narrow ? null : (all[0] && (layers.length ? layers : all).reduce((a, b) => (b.bytes > a.bytes ? b : a))) || null);
  const panel = (l: Shown) => (l.image ? <ImagePanel key={layerKey(l)} im={l.image} total={images?.totalBytes ?? 0} limit={limit} onAll={() => go.tab("images")} /> : <LayerPanel key={layerKey(l)} l={l} total={m?.bytes ?? 0} project={project} readOnly={go.readOnly} onOpen={onPick} />);
  if (q.isError && !m) return <Failed error={q.error} retry={() => q.refetch()} />;
  return (
    <div className="flex min-h-0 flex-1 flex-col gap-2.5">
      <UsageBar m={m} kind={kind} />
      <div className={cn("flex min-h-0 gap-2.5", narrow ? "h-[max(520px,68vh)] shrink-0" : "min-h-[440px] flex-1")}>
        {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a button */}
        <div className="flex min-w-0 flex-1" onContextMenu={menu}>
          {empty ? (
            <div className={cn(card, "grid flex-1 place-items-center")}>
              <EmptyState icon={Layers} title={m.problem ? "No layers to show" : "Nothing kept yet"} body={m.problem || (project ? "No build of this project has left layers. The next one does." : "The first build of a service leaves its layers here, and the next one is faster for it.")} />
            </div>
          ) : (
            <Tiles map={groups} picked={shown} kind={kind} project={project} go={go} onPick={onPick} narrow={narrow} />
          )}
        </div>
        {!narrow && !empty && (
          <aside aria-label="What is chosen" className={cn(card, "w-[272px] shrink-0 overflow-hidden")}>
            {shown && groups ? panel(shown) : <PanelSkeleton />}
          </aside>
        )}
      </div>
      <Legend m={m} images={mayList && !pulled.isError ? (pulled.data ?? "wait") : undefined} kind={kind} onKind={setKind}>
        <Tip content="Change it with ui.cache.stale_after">
          <span className="px-2 text-fg-subtle">Striped: unused for {hoursText(stale / H)}</span>
        </Tip>
        <IconButton label="List all layers" size="icon-sm" icon={ListTree} onClick={() => go.list()} />
      </Legend>
      {narrow && (
        <Sheet open={!!known} onOpenChange={(o) => !o && onPick(null)} side="bottom" title={known?.label ?? ""} className="h-[78vh]">
          <div className="-mx-5 -mt-3 -mb-4 h-full">{known && panel(known)}</div>
        </Sheet>
      )}
    </div>
  );
}

const PanelSkeleton = () => (
  <div className="flex flex-col gap-3 p-4">
    <Skeleton className="h-5 w-28" />
    <Skeleton className="h-10 rounded-md" />
    <Skeleton className="h-8 w-24" />
    {[0, 1, 2, 3, 4].map((i) => (
      <Skeleton key={i} className="h-4" />
    ))}
  </div>
);

function Tiles({ map, picked, kind, project, go, onPick, narrow }: { map: ShownGroup[] | undefined; picked: Shown | null; kind: ShownKind | null; project: string; go: Go; onPick(l: Shown): void; narrow: boolean }) {
  const { ref, w, h, still } = useBox();
  const min = useSetting("ui.cache.tile_min");
  const groups = map ? layoutMap(map, w, h, min) : [];
  const flat = groups.flatMap((g) => g.tiles.map((t) => ({ ...t, x: t.x + g.x, y: t.y + g.y })));
  const [focus, setFocus] = useState("");
  const pickedKey = picked ? layerKey(picked) : "";
  const stop = [focus, pickedKey].find((k) => flat.some((t) => t.key === k)) ?? flat[0]?.key;
  const onKeyDown = (e: KeyboardEvent<HTMLDivElement>) => {
    if (!e.key.startsWith("Arrow") || !stop || e.altKey || e.ctrlKey || e.metaKey) return;
    const next = nextTile(flat, stop, e.key as Arrow);
    e.preventDefault();
    if (!next) return;
    setFocus(next);
    ref.current?.querySelector<HTMLElement>(`[data-key="${CSS.escape(next)}"]`)?.focus();
    const l = flat.find((t) => t.key === next)?.layer;
    if (l && !narrow) onPick(l);
  };
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions, jsx-a11y/prefer-tag-over-role -- arrows move between the tiles, which are buttons
    <div ref={ref} role="group" aria-label="Layers by size. Arrow keys move between them." className="relative min-w-0 flex-1" data-still={still || undefined} onKeyDown={onKeyDown}>
      {!map && <MapSkeleton />}
      {groups.map((g) => (
        <Group key={g.group.id} g={g} project={project} go={go} stop={stop} picked={pickedKey} kind={kind} onPick={(t) => (setFocus(t.key), t.layer ? onPick(t.layer) : g.group.id === IMAGES ? go.tab("images") : go.list(project || (g.group.id === "shared" ? undefined : g.group.id)))} />
      ))}
    </div>
  );
}

const MapSkeleton = () => (
  <div className="absolute inset-0 grid grid-cols-[4fr_3fr] grid-rows-[3fr_2fr] gap-1.5 p-[3px]">
    {[0, 1, 2, 3].map((i) => (
      <Skeleton key={i} className="rounded-lg" />
    ))}
  </div>
);

function Group({ g, project, go, stop, picked, kind, onPick }: { g: TileGroup; project: string; go: Go; stop?: string; picked: string; kind: ShownKind | null; onPick(t: Tile): void }) {
  const menu = useContextMenu(() => groupMenu(g.group, project, go));
  const zooms = g.group.id !== "shared" && g.group.id !== "other";
  const open = () => (g.group.id === IMAGES ? go.tab("images") : project ? go.service(project, g.group.id) : go.project(g.group.id));
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the same entries are in the menu of the page and behind the name
    <section className={cn(card, "k-tile absolute")} style={{ left: g.x, top: g.y, width: g.w, height: g.h }} aria-label={`${g.group.name}, ${bytes(g.group.bytes)}`} onContextMenu={menu}>
      <header className="flex h-[30px] items-center gap-2 px-2.5">
        {zooms ? (
          <button type="button" onClick={open} title={g.group.id === IMAGES ? "List them" : project ? `Steps of ${g.group.name}` : `Only ${g.group.name}`} className="min-w-0 truncate rounded-xs font-display text-[13px] text-fg outline-none hover:underline hover:underline-offset-3 k-ring">
            {g.group.name}
          </button>
        ) : (
          <Tip content={g.group.id === "shared" ? "Several services use these, or Kild does not know which one made them" : "Projects you can't see. Only their size is shown."}>
            <span className="min-w-0 truncate font-display text-[13px] text-fg-muted">{g.group.name}</span>
          </Tip>
        )}
        <span className="flex-1" />
        {g.w > 110 && <span className="font-mono text-2xs text-fg-subtle tabular">{bytes(g.group.bytes)}</span>}
      </header>
      <AnimatePresence initial={false}>
        {g.tiles.map((t) => (
          <TileButton key={t.key} t={t} group={g.group.id} go={go} tabStop={t.key === stop} on={t.key === picked} dim={!!kind && t.layer?.kind !== kind} onPick={() => onPick(t)} />
        ))}
      </AnimatePresence>
    </section>
  );
}

function TileButton({ t, group, go, tabStop, on, dim, onPick }: { t: Tile; group: string; go: Go; tabStop: boolean; on: boolean; dim: boolean; onPick(): void }) {
  const spring = useSpring("snappy");
  const times = useKeepTimes();
  const staleAfter = useSetting("ui.cache.stale_after");
  const [now] = useState(() => Date.now());
  const l = t.layer;
  const menu = useContextMenu(() => (l ? layerMenu(l, go, times, true) : [{ kind: "item", label: group === IMAGES ? "List them" : "List its layers", icon: ListTree, disabled: group === "other" ? "You can't see these projects" : false, onSelect: onPick }]));
  const stale = l && !l.never && !(l.image && imageUse(l.image)[0] !== "Unused") && now - Date.parse(l.usedAt) >= staleAfter;
  const label = l ? l.label : group === IMAGES ? `${t.layers} more` : `${t.layers} ${t.layers === 1 ? "layer" : "small layers"}`;
  const text = t.w > 44 && t.h > 24;
  return (
    <motion.button
      type="button"
      data-key={t.key}
      tabIndex={tabStop ? 0 : -1}
      aria-pressed={l ? on : undefined}
      aria-disabled={group === "other" || undefined}
      aria-label={l ? `${label}, ${KIND_LABEL[l.kind]}, ${bytes(l.bytes)}, ${l.image ? imageUse(l.image).join("") : l.busy ? "in use now" : `used ${ago(l.usedAt)}`}${l.never ? ", kept for good" : ""}` : `${label}, ${bytes(t.bytes)}`}
      title={text ? undefined : `${label}, ${bytes(t.bytes)}`}
      onClick={group === "other" ? undefined : onPick}
      onContextMenu={menu}
      data-stale={stale || undefined}
      className={cn("k-tile k-kind absolute flex flex-col items-start overflow-hidden rounded-sm px-2 py-1.5 text-left outline-none k-ring", on && "z-10", !l && "bg-tint/[0.05]! shadow-none!", group === "other" && "cursor-default")}
      style={{ ...kindVar(l?.kind), left: t.x, top: t.y, width: t.w, height: t.h }}
      initial={{ opacity: 0, scale: 0.94 }}
      animate={{ opacity: dim ? 0.22 : 1, scale: 1 }}
      exit={{ opacity: 0, scale: 0.86 }}
      transition={spring}
    >
      {text && (
        <>
          <span className={cn("max-w-full text-xs leading-4 font-medium wrap-anywhere", t.h > 56 ? "line-clamp-2" : "line-clamp-1", l ? "text-fg" : "text-fg-muted")}>{tight(label)}</span>
          {t.h > 40 && <span className={cn("font-mono text-2xs tabular", l ? "text-fg/80" : "text-fg-muted")}>{bytes(t.bytes)}</span>}
        </>
      )}
      {l?.never && t.w > 30 && t.h > 30 && <Pin aria-hidden size={11} className="absolute right-1.5 bottom-1.5 text-fg/80" />}
      {l?.busy && <span aria-hidden className={cn("absolute right-2 bottom-2 size-1.5 rounded-full bg-building", l.never && "right-5")} />}
    </motion.button>
  );
}

/** Every layer the person can see, in pages from the server. */
export function ListDialog({ project, onClose, go, onPick }: { project: string | null; onClose(): void; go: Go; onPick(l: Layer): void }) {
  const [text, setText] = useState("");
  const q = useLayerList({ projectId: project || undefined, q: text.trim() || undefined }, project !== null);
  const items = q.data?.pages.flatMap((p) => p.items) ?? [];
  const first = q.data?.pages[0];
  const search = useRef<HTMLInputElement>(null);
  return (
    <Dialog
      initialFocus={search}
      open={project !== null}
      onOpenChange={(o) => !o && onClose()}
      size="lg"
      title="Layers"
      description={first ? `${first.total} ${first.total === 1 ? "layer" : "layers"}, ${bytes(first.bytes)}${first.hidden ? `. ${first.hidden} more belong to projects you can't see` : ""}` : " "}
    >
      <SearchInput ref={search} value={text} onChange={setText} placeholder="Search in the commands" aria-label="Search in the commands" />
      <div className="mt-2 h-[min(56vh,520px)] overflow-y-auto">
        {q.isPending && [0, 1, 2, 3, 4, 5].map((i) => <Skeleton key={i} className="my-1.5 h-8 rounded-sm" />)}
        {q.isError && <Failed error={q.error} retry={() => q.refetch()} />}
        {first && !items.length && <EmptyState icon={Layers} title="No layer fits" body={text ? "Search for a part of the command, such as npm." : undefined} />}
        {items.map((l) => (
          <Row key={layerKey(l)} l={l} go={go} onPick={() => onPick(l)} />
        ))}
        <div className="flex h-10 items-center justify-center">{q.hasNextPage && <Button size="sm" variant="ghost" onClick={() => q.fetchNextPage()}>Show more</Button>}</div>
      </div>
    </Dialog>
  );
}

function Row({ l, go, onPick }: { l: Layer; go: Go; onPick(): void }) {
  const times = useKeepTimes();
  const menu = useContextMenu(() => layerMenu(l, go, times));
  return (
    <button type="button" onClick={onPick} onContextMenu={menu} className="flex h-10 w-full items-center gap-2.5 rounded-sm px-2 text-left text-[13px] text-fg transition-colors outline-none [contain-intrinsic-size:auto_40px] [content-visibility:auto] hover:bg-tint/[0.05] k-ring">
      <Dot kind={l.kind} />
      <span className="min-w-0 flex-1">
        <Truncated as="div">{l.label}</Truncated>
        <span className="block truncate text-2xs text-fg-subtle">{[...new Set(l.users.map((u) => `${u.project} / ${u.service}`))].join(", ") || "Not known"}</span>
      </span>
      {l.never && <Pin aria-label="Kept for good" size={12} className="text-accent" />}
      <span className="w-16 text-right text-2xs text-fg-subtle">{ago(l.usedAt)}</span>
      <span className="w-14 text-right font-mono text-2xs text-fg-muted tabular">{bytes(l.bytes)}</span>
    </button>
  );
}

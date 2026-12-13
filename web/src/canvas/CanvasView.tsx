// The environment canvas: services as cards on a dotted grid, wires as bouncy
// ropes, a floating bar, context menus everywhere (docs/18-ui-design.md).
//
// Built on our own engine (engine/*, no React Flow): one transformed world
// layer, a store with per-node channels, culling, Figma-style input. Data
// flow (docs/12-ui-ux.md "Realtime model"): positions and ids go from the
// query cache into the engine store only when resources are added, removed
// or moved. Live status, names, icons and staged flags are read by each card
// from its own slice of the query cache; metrics and wire traffic are drawn
// imperatively from live/stores.ts.
// oxlint-disable-next-line import/no-unassigned-import -- canvas styles
import "./canvas.css";
// oxlint-disable-next-line import/no-unassigned-import -- registers the canvas actions
import "./actions";
import { useQuery } from "@tanstack/react-query";
import { GitBranch, Plus, RefreshCw } from "lucide-react";
import { animate, AnimatePresence, motion } from "motion/react";
import { useEffect, useLayoutEffect, useRef, useState, type KeyboardEvent } from "react";
import { envQuery } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { springOf, useReduce, useSpring } from "@/lib/motion";
import { pushUndo } from "@/lib/undo";
import { getSetting, useSetting } from "@/settings/store";
import { ReviewSheet } from "@/screens/ReviewSheet";
import { Button } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { Skeleton } from "@/ui/skeleton";
import { databases } from "./add/catalog";
import { AddServiceDialog } from "./AddServiceDialog";
import { CanvasBar } from "./CanvasBar";
import { CanvasEnv } from "./ctx";
import { animateTo, cameraTarget } from "./engine/camera";
import { centreOf, centreOn, fitRect, nearestInDirection, union, visibleRect, contains, zoomAt, type Pt, type Vp } from "./engine/math";
import { Minimap } from "./engine/Minimap";
import { NodeLayer } from "./engine/NodeLayer";
import { CanvasStore } from "./engine/store";
import { Surface } from "./engine/Surface";
import type { Draft } from "./add/plan";
import { canvasHandle, type AddMode } from "./handle";
import { layered } from "./layout";
import { multiMenu, nodeMenu, paneMenu, volumeMenu } from "./menus";
import { NodeIcon } from "./NodeIcon";
import * as ops from "./ops";
import { ServiceNode } from "./ServiceNode";
import { redrawSparklines } from "./Sparklines";
import { WireBubble } from "./WireBubble";
import { WireLayer, type WireSpec } from "./WireLayer";
import { nudgeBubble, relayAll, setReducedMotion } from "./wires";

export interface CanvasViewProps {
  envId: string;
  selection: string[];
  onSelectionChange(ids: string[]): void;
  viewport?: { x: number; y: number; zoom: number };
  onViewportChange(vp: { x: number; y: number; zoom: number }): void;
  onOpenResource(id: string, tab?: string): void;
}

type Positions = Record<string, Pt>;

/** Changes only when a resource is added, removed or moved: the store's dependency. */
const structureOf = (v: EnvironmentView) => v.resources.map((r) => `${r.id}@${r.position.x},${r.position.y}`).join("|");

/** Wires between two cards on the canvas (D42: derived from variable references and traffic). */
function wiresOf(v: EnvironmentView): WireSpec[] {
  const ids = new Set(v.resources.map((r) => r.id));
  return v.wires
    .filter((w) => ids.has(w.a) && ids.has(w.b))
    .map((w) => {
      // The service that holds the reference is the source (the bubble's arrows and the menu follow it).
      const [source, target] = w.refs?.length && w.refs.every((r) => r.from === w.b) ? [w.b, w.a] : [w.a, w.b];
      return { key: `${w.a}|${w.b}`, source, target, wire: w };
    });
}

function pulse(id: string, reduce: boolean) {
  if (reduce) return;
  const el = document.querySelector(`[data-node-id="${CSS.escape(id)}"] .k-node`);
  el?.animate([{ scale: "1" }, { scale: "1.04" }, { scale: "1" }], { duration: 420 / getSetting("ui.motion.speed"), easing: "cubic-bezier(0.34, 1.56, 0.64, 1)" });
}

const isFreeVolume = (envId: string, id: string) => ops.resourceOf(envId, id)?.kind === "volume";

const nodeEl = (id: string) => document.querySelector<HTMLElement>(`[data-node-id="${CSS.escape(id)}"]`);

/** The live zoom level in the floating bar; click for 100 %. Written imperatively, fixed width. */
function ZoomReadout({ store }: { store: CanvasStore }) {
  const ref = useRef<HTMLButtonElement>(null);
  useLayoutEffect(() => {
    const apply = () => {
      if (ref.current) ref.current.textContent = `${Math.round(store.vp.zoom * 100)}%`;
    };
    apply();
    return store.on("vp", apply);
  }, [store]);
  return (
    <button
      ref={ref}
      type="button"
      title="Zoom to 100%"
      aria-label="Zoom level. Click to zoom to 100%."
      className="h-7 w-12 shrink-0 rounded-full text-center text-xs text-fg-muted tabular transition-[background-color,scale] duration-[calc(140ms*var(--k-dur,1))] hover:bg-white/8 hover:text-fg active:scale-95"
      onClick={() => canvasHandle.get()?.resetZoom()}
    />
  );
}

function Flow({ envId, selection, onSelectionChange, viewport, onViewportChange, onOpenResource, empty }: CanvasViewProps & { empty: boolean }) {
  const [store] = useState(() => {
    const s = new CanvasStore();
    if (viewport) s.setVp(viewport);
    return s;
  });
  const reduce = useReduce();
  const spring = useSpring("bouncy");
  const structure = useQuery({ ...envQuery(envId), select: structureOf }).data ?? "";
  const wires = useQuery({ ...envQuery(envId), select: wiresOf }).data ?? [];
  const minimap = useSetting("ui.canvas.minimap");
  const nodeW = useSetting("ui.canvas.node.width");
  const nodeH = useSetting("ui.canvas.node.height");

  const [addMode, setAddMode] = useState<AddMode | null>(null);
  const [addPrefill, setAddPrefill] = useState<Partial<Draft> | undefined>(undefined);
  const [review, setReview] = useState(false);

  // Latest props for imperative callbacks.
  const latest = useRef({ selection, onSelectionChange, onOpenResource, onViewportChange, reduce });
  useLayoutEffect(() => {
    latest.current = { selection, onSelectionChange, onOpenResource, onViewportChange, reduce };
  });
  /** Cards being moved by an animation (auto-layout, undo): the cache must not snap them back mid-flight. */
  const animating = useRef(new Set<string>());

  useLayoutEffect(() => {
    store.setNodeSize(nodeW, nodeH);
  }, [store, nodeW, nodeH]);

  // ---- cache → store
  useLayoutEffect(() => {
    const v = ops.view(envId);
    if (!v) return;
    for (const r of v.resources) if (!store.dragging.has(r.id) && !animating.current.has(r.id)) store.setPos(r.id, r.position);
    // Reading order (rows, then columns) so Tab walks the cards the way the eye does.
    const ids = [...v.resources].sort((a, b) => a.position.y - b.position.y || a.position.x - b.position.x).map((r) => r.id);
    store.setIds(ids);
  }, [store, envId, structure]);

  const selKey = selection.join(",");
  useLayoutEffect(() => {
    store.setSelected(selKey ? selKey.split(",") : []);
  }, [store, selKey]);

  useEffect(() => {
    setReducedMotion(reduce);
    relayAll();
  }, [reduce]);

  // Drop deleted resources from the selection so the panel doesn't point at nothing.
  useEffect(() => {
    if (!ops.view(envId)) return; // still loading
    const ids = new Set(structure.split("|").map((s) => s.split("@")[0]));
    const { selection: sel, onSelectionChange: emit } = latest.current;
    if (sel.some((id) => !ids.has(id))) emit(sel.filter((id) => ids.has(id)));
  }, [envId, structure]);

  // ---- viewport side effects: URL (debounced), bubble, sharp sparklines after a zoom
  useEffect(() => {
    let url: ReturnType<typeof setTimeout> | undefined;
    let sharp: ReturnType<typeof setTimeout> | undefined;
    let lastZoom = store.vp.zoom;
    const off = store.on("vp", () => {
      nudgeBubble();
      clearTimeout(url);
      url = setTimeout(() => latest.current.onViewportChange(store.vp), getSetting("ui.canvas.viewport_delay"));
      if (store.vp.zoom !== lastZoom) {
        lastZoom = store.vp.zoom;
        clearTimeout(sharp);
        sharp = setTimeout(redrawSparklines, 180);
      }
    });
    return () => {
      off();
      clearTimeout(url);
      clearTimeout(sharp);
    };
  }, [store]);

  // ---- camera
  const zoomLimits = () => [getSetting("ui.canvas.zoom_min"), getSetting("ui.canvas.zoom_max")] as const;
  const fitTarget = (ids?: string[]): Vp | undefined => {
    const r = union((ids ?? store.ids).map((id) => store.rect(id)).filter((x) => !!x));
    if (!r || !store.size.w) return undefined;
    const [min] = zoomLimits();
    return fitRect(r, store.size, getSetting("ui.canvas.fit_padding"), min, ids ? getSetting("ui.canvas.fit_selection_max_zoom") : getSetting("ui.canvas.fit_max_zoom"));
  };
  const fit = (ids?: string[], instant = false) => {
    const t = fitTarget(ids);
    if (t) void animateTo(store, t, instant || latest.current.reduce);
  };
  const zoomBy = (f: number) => {
    const t = cameraTarget(store);
    const [min, max] = zoomLimits();
    void animateTo(store, zoomAt(t, { x: store.size.w / 2, y: store.size.h / 2 }, t.zoom * f, min, max), latest.current.reduce);
  };
  /** Pan just enough to show a card, keeping the zoom. */
  const reveal = (id: string) => {
    const r = store.rect(id);
    if (!r || !store.size.w) return;
    const v = visibleRect(store.vp, store.size);
    const m = 48 / store.vp.zoom;
    if (contains({ x: v.x + m, y: v.y + m, w: v.w - 2 * m, h: v.h - 2 * m }, r)) return;
    void animateTo(store, centreOn({ x: r.x + r.w / 2, y: r.y + r.h / 2 }, store.vp.zoom, store.size), latest.current.reduce);
  };

  // First open without a saved view: fit once the canvas has a size.
  useLayoutEffect(() => {
    if (viewport) return;
    let done = false;
    const tryFit = () => {
      if (done || !store.size.w) return;
      done = true;
      if (store.ids.length) fit(undefined, true);
      else store.setVp(centreOn({ x: 0, y: 0 }, 1, store.size));
    };
    tryFit();
    return store.on("size", tryFit);
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- once per mount
  }, [store]);

  // ---- moving cards (spring to targets; used by auto-layout and undo/redo of moves)
  const springPositions = (target: Positions) => {
    const ids = Object.keys(target).filter((id) => store.pos.has(id));
    const from = new Map(ids.map((id) => [id, { ...store.pos.get(id)! }]));
    const save = () => {
      ids.forEach((id) => animating.current.delete(id));
      ops.savePositions(envId, target);
    };
    if (latest.current.reduce) {
      for (const id of ids) store.setPos(id, target[id]!);
      save();
      return Promise.resolve();
    }
    ids.forEach((id) => animating.current.add(id));
    return animate(0, 1, {
      ...springOf("gentle"),
      onUpdate: (t) => {
        for (const id of ids) {
          const a = from.get(id)!;
          const b = target[id]!;
          store.setPos(id, { x: a.x + (b.x - a.x) * t, y: a.y + (b.y - a.y) * t });
        }
      },
    }).then(save);
  };

  const rememberMove = (label: string, before: Positions, after: Positions) =>
    pushUndo({ label, undo: () => springPositions(before), redo: () => springPositions(after) });

  const movedLabel = (ids: string[]) => (ids.length === 1 ? `Moved ${ops.resourceOf(envId, ids[0]!)?.name ?? "service"}` : `Moved ${ids.length} services`);

  const select = (ids: string[]) => {
    store.setSelected(ids);
    latest.current.onSelectionChange(ids);
  };

  /** Focus and select the nearest card in a direction (Alt+arrows by default). */
  const focusDir = (dir: "left" | "right" | "up" | "down") => {
    const fromId = store.focused ?? latest.current.selection[0];
    const all = [...store.rects()];
    let to: string | undefined;
    if (fromId && store.rect(fromId)) to = nearestInDirection(store.rect(fromId)!, all.filter((r) => r.id !== fromId), dir);
    else {
      // Nothing focused: start from the card nearest the middle of the view.
      const c = centreOf(store.vp, store.size);
      to = all.sort((a, b) => Math.hypot(a.rect.x - c.x, a.rect.y - c.y) - Math.hypot(b.rect.x - c.x, b.rect.y - c.y))[0]?.id;
    }
    if (!to) return;
    store.setFocused(to);
    select([to]);
    reveal(to);
    requestAnimationFrame(() => nodeEl(to)?.focus({ preventScroll: true }));
  };

  useEffect(() => {
    canvasHandle.set({
      envId,
      zoomIn: () => zoomBy(getSetting("ui.canvas.zoom_step")),
      zoomOut: () => zoomBy(1 / getSetting("ui.canvas.zoom_step")),
      fit: (ids) => fit(ids),
      resetZoom: () => {
        const t = cameraTarget(store);
        void animateTo(store, zoomAt(t, { x: store.size.w / 2, y: store.size.h / 2 }, 1, 0, Infinity), latest.current.reduce);
      },
      selectAll: () => select([...store.ids]),
      select,
      nudge: (dx, dy) => {
        const before: Positions = {};
        const after: Positions = {};
        for (const id of store.selected) {
          const p = store.pos.get(id);
          if (!p) continue;
          before[id] = p;
          after[id] = { x: p.x + dx, y: p.y + dy };
          store.setPos(id, after[id]);
        }
        const ids = Object.keys(after);
        if (!ids.length) return;
        ops.savePositions(envId, after);
        rememberMove(movedLabel(ids), before, after);
      },
      autoLayout: () => {
        const v = ops.view(envId);
        if (!v?.resources.length) return;
        const target = layered(
          v.resources.map((r) => ({ id: r.id, refs: r.references, x: r.position.x, y: r.position.y, h: store.rect(r.id)?.h ?? getSetting("ui.canvas.node.height") })),
          getSetting("ui.canvas.node.width"),
          getSetting("ui.canvas.layout.gap_x"),
          getSetting("ui.canvas.layout.gap_y"),
        );
        const before: Positions = Object.fromEntries(Object.keys(target).map((id) => [id, { ...store.pos.get(id)! }]));
        // Every card springs to its place; wires follow through the physics loop; then the view fits.
        void springPositions(target).then(() => fit());
        rememberMove("Tidied the layout", before, target);
      },
      focusDir,
      openResource: (id, tab) => latest.current.onOpenResource(id, tab),
      center: () => {
        return store.takePlaceAt() ?? centreOf(store.vp, store.size);
      },
      openAdd: (mode = "any", prefill) => {
        setAddPrefill(prefill);
        setAddMode(mode);
      },
      openReview: () => setReview(true),
    });
    return () => canvasHandle.set(null);
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- callbacks read refs and the store
  }, [envId, store]);

  // Positions are saved when the user leaves the canvas, not lost in the debounce.
  useEffect(() => () => ops.flushPositions(), []);

  // Dev, or ?perf=1 in a production build: window.__kildCanvas and __kildPerf (engine/perf.ts).
  useEffect(() => {
    if (!import.meta.env.DEV && !new URLSearchParams(location.search).has("perf")) return;
    (window as unknown as { __kildCanvas?: unknown }).__kildCanvas = { store, envId };
    void import("./engine/perf");
  }, [store, envId]);

  const onKey = (e: KeyboardEvent, id: string) => {
    if (e.key === "Enter") {
      e.preventDefault();
      select([id]);
      onOpenResource(id);
    }
  };

  return (
    <div className="k-canvas relative h-full w-full">
      <Surface
        store={store}
        reduce={reduce}
        onSelect={(ids) => latest.current.onSelectionChange(ids)}
        onOpen={(id) => onOpenResource(id)}
        onNodeMenu={(e, id) => {
          const sel = latest.current.selection;
          const multi = sel.length > 1 && sel.includes(id);
          if (!multi && !(sel.length === 1 && sel[0] === id)) select([id]);
          openContextMenu(e, multi ? multiMenu(sel) : isFreeVolume(envId, id) ? volumeMenu(id) : nodeMenu(envId, id));
        }}
        onPaneMenu={(e, at) => {
          // "Add service…" from this menu lands where you right-clicked.
          // center() returns a centre point; callers subtract half a card.
          store.setPlaceAt({ x: Math.round(at.x), y: Math.round(at.y) });
          openContextMenu(e, paneMenu());
        }}
        onMoved={(after, before) => {
          ops.savePositions(envId, after);
          rememberMove(movedLabel(Object.keys(after)), before, after);
        }}
        canDrop={(dragged, over) => isFreeVolume(envId, dragged) && !ops.cannotAttach(envId, over)}
        onDrop={(dragged, over) => void ops.attachVolume(envId, over, dragged).then(() => pulse(over, latest.current.reduce))}
        underlay={<WireLayer store={store} wires={wires} />}
        overlay={<WireBubble store={store} nameOf={(id) => ops.resourceOf(envId, id)?.name ?? id} />}
        hud={<AnimatePresence>{minimap && <Minimap key="mm" store={store} />}</AnimatePresence>}
      >
        <NodeLayer store={store} onKey={onKey} render={(id) => <ServiceNode id={id} store={store} />} />
      </Surface>
      {empty && <EmptyCanvas spring={spring} onAdd={(m) => setAddMode(m)} envId={envId} />}
      <CanvasBar envId={envId} onAdd={() => setAddMode("any")} onReview={() => setReview(true)} zoom={<ZoomReadout store={store} />} />
      <AddServiceDialog envId={envId} open={addMode !== null} mode={addMode ?? "any"} prefill={addPrefill} onOpenChange={(o) => !o && setAddMode(null)} />
      <ReviewSheet envId={envId} open={review} onOpenChange={setReview} />
    </div>
  );
}

function EmptyCanvas({ envId, onAdd, spring }: { envId: string; onAdd(mode: AddMode): void; spring: ReturnType<typeof useSpring> }) {
  const starters = [
    { label: "Redis", pick: databases.find((d) => d.label === "Redis")! },
    { label: "PostgreSQL", pick: databases.find((d) => d.label === "PostgreSQL")! },
  ];
  const quick = (p: (typeof starters)[number]["pick"]) => {
    const c = canvasHandle.get()?.center() ?? { x: 0, y: 0 };
    const at = { x: Math.round(c.x - getSetting("ui.canvas.node.width") / 2), y: Math.round(c.y - getSetting("ui.canvas.node.height") / 2) };
    return ops.create({ environmentId: envId, name: p.name, kind: p.kind, icon: p.icon, source: p.image ? { image: p.image } : undefined, position: at }).then(
      (id) => id && canvasHandle.get()?.select([id]),
      () => {},
    );
  };
  return (
    <div className="pointer-events-none absolute inset-0 z-[5] grid place-items-center pb-16">
      <motion.div
        className="pointer-events-auto flex w-[min(420px,90%)] flex-col items-center rounded-xl bg-overlay p-6 text-center shadow-float backdrop-blur-xl"
        initial={{ opacity: 0, y: 12, scale: 0.97 }}
        animate={{ opacity: 1, y: 0, scale: 1 }}
        transition={spring}
      >
        <div className="font-display text-lg text-fg">An empty canvas</div>
        <p className="mt-1 text-[13px] text-pretty text-fg-muted">Deploy a repository or an image, or start with a database. Nothing goes live until you deploy.</p>
        <Button variant="primary" icon={Plus} className="mt-4" onClick={() => onAdd("any")}>
          Add your first service
        </Button>
        <div className="mt-5 grid w-full grid-cols-3 gap-2">
          {starters.map((s) => (
            <Button key={s.label} variant="secondary" size="lg" className="h-auto flex-col gap-1.5 py-3" onClick={() => quick(s.pick)}>
              <NodeIcon icon={s.pick.icon} name={s.label} size={24} />
              <span className="text-xs">{s.label}</span>
            </Button>
          ))}
          <Button variant="secondary" size="lg" className="h-auto flex-col gap-1.5 py-3" onClick={() => onAdd("repo")}>
            <span className="grid size-6 place-items-center rounded-[7px] bg-surface-2 text-fg-muted">
              <GitBranch size={15} />
            </span>
            <span className="text-xs">Web app from repo</span>
          </Button>
        </div>
      </motion.div>
    </div>
  );
}

/** The canvas while the environment loads: the real panel and two ghost cards at their real size. */
function CanvasSkeleton() {
  const w = useSetting("ui.canvas.node.width");
  const h = useSetting("ui.canvas.node.height");
  const gap = useSetting("ui.canvas.grid_gap");
  const dot = useSetting("ui.canvas.grid_dot");
  const ghost = (
    <div className="rounded-lg bg-surface p-3.5 shadow-node" style={{ width: w, height: h }}>
      <div className="flex h-6 items-center gap-2">
        <Skeleton className="size-5 rounded-[6px]" />
        <Skeleton className="h-3.5 w-24" />
      </div>
      <Skeleton className="mt-2.5 h-3 w-32" />
    </div>
  );
  return (
    <div
      className="k-canvas grid h-full w-full place-items-center"
      aria-busy
      aria-label="Loading the canvas"
      style={{
        backgroundImage: `radial-gradient(circle, var(--color-grid-dot) ${dot / 2}px, transparent ${dot / 2 + 0.5}px)`,
        backgroundSize: `${gap}px ${gap}px`,
      }}
    >
      <div className="flex items-center gap-24">
        {ghost}
        {ghost}
      </div>
    </div>
  );
}

export function CanvasView(props: CanvasViewProps) {
  const q = useQuery({ ...envQuery(props.envId), select: (v: EnvironmentView) => v.resources.length });
  if (q.isPending) return <CanvasSkeleton />;
  if (q.isError)
    return (
      <div className="k-canvas grid h-full w-full place-items-center">
        <EmptyState
          icon={RefreshCw}
          title="Couldn't load this environment"
          body={q.error instanceof Error ? q.error.message : "The server didn't answer."}
          action={
            <Button variant="secondary" icon={RefreshCw} onClick={() => q.refetch()}>
              Try again
            </Button>
          }
        />
      </div>
    );
  return (
    <CanvasEnv value={props.envId}>
      <Flow key={props.envId} {...props} empty={q.data === 0} />
    </CanvasEnv>
  );
}

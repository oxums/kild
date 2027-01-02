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
// oxlint-disable-next-line import/no-unassigned-import -- note styles (P2b)
import "./notes.css";
import { useQuery } from "@tanstack/react-query";
import { Plus, RefreshCw } from "lucide-react";
import { animate, AnimatePresence, motion } from "motion/react";
import { useEffect, useLayoutEffect, useMemo, useRef, useState, type KeyboardEvent } from "react";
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
import { quickAdd, useStarters } from "@/templates/picker";
import { AddServiceDialog } from "./AddServiceDialog";
import { CanvasBar } from "./CanvasBar";
import { CanvasEnv } from "./ctx";
import { animateTo, cameraTarget } from "./engine/camera";
import { centreOf, centreOn, fitRect, nearestInDirection, union, visibleRect, contains, zoomAt, type Pt, type Rect, type Vp } from "./engine/math";
import { Minimap } from "./engine/Minimap";
import { NodeLayer } from "./engine/NodeLayer";
import { CanvasStore } from "./engine/store";
import { Surface } from "./engine/Surface";
import type { Draft } from "./add/plan";
import { canvasHandle, type AddMode } from "./handle";
import { layered, unstack } from "./layout";
import { multiMenu, nodeMenu, paneMenu, volumeMenu } from "./menus";
import { NodeIcon } from "./NodeIcon";
import { NoteCard } from "./NoteCard";
import { ExportDialog } from "./ExportDialog";
import { GroupLayer, type GroupMove } from "./GroupLayer";
import { boxesStep, hiddenIn, putInClosed, seenGroups } from "./folding";
import { fly } from "./flight";
import { flushGroupMoves, groupOf, groupsOf, groupsQuery, moveGroups, selectedGroup, useGroupsLive } from "./groups";
import type { Group } from "./groups-api";
import { centre, groupAt, insideClosed } from "./groups-geom";
import { volumeIn } from "./attach";
import { fileIn } from "@/panel/files/ops";
import { flushNoteMoves, isNoteId, moveNotes, notesOf, notesQuery, setSelectedNotes, startNoteEdit, useNotesLive } from "./notes";
import { noteMenu } from "./notes-actions";
import type { Note } from "./notes-api";
import * as ops from "./ops";
import { ServiceNode } from "./ServiceNode";
import { redrawSparklines } from "./Sparklines";
import { WireBubble } from "./WireBubble";
import { WireLayer, type WireSpec } from "./WireLayer";
import { foldWires, groupPartsShown, joinWires, onCanvas, setStandsFor, useGroupParts } from "@/data/ha/parts";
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
const structureOf = (v: EnvironmentView) => v.resources.map((r) => `${r.id}@${r.position.x},${r.position.y}${r.ha ? r.ha.part : ""}`).join("|");

/** Changes only when a note is added, removed or moved. */
const noteStructureOf = (l: Note[]) => l.map((n) => `${n.id}@${n.x},${n.y}`).join("|");

/** Changes only when what is hidden in closed groups does. */
const closedKeyOf = (l: Group[]) => l.filter((g) => g.folded).map((g) => `${g.id}:${g.members?.join() ?? ""}`).join("|");

/** Wires between two cards on the canvas (D42: derived from variable references and traffic). Those of hidden parts of a group end at its database, those of what is in a closed group at its folder. */
function wiresOf(v: EnvironmentView, parts: boolean, closed: ReadonlyMap<string, string>): WireSpec[] {
  const ids = new Set([...v.resources.map((r) => r.id), ...closed.values()]);
  return joinWires(parts ? v.wires : foldWires(v.wires, v.resources), closed)
    .filter((w) => ids.has(w.a) && ids.has(w.b))
    .map((w) => {
      // The service that holds the reference is the source (the bubble's arrows and the menu follow it).
      const [source, target] = w.refs?.length && w.refs.every((r) => r.from === w.b) ? [w.b, w.a] : [w.a, w.b];
      return { key: `${w.a}|${w.b}`, source, target, wire: w };
    });
}

/** What is hidden → the closed group that is seen. `key` says when that changed. */
const closedIn = (envId: string, key: string) => (key ? insideClosed(groupsOf(envId)) : new Map<string, string>());

function pulse(id: string, reduce: boolean) {
  if (reduce) return;
  const el = document.querySelector(`[data-node-id="${CSS.escape(id)}"] .k-node`);
  el?.animate([{ scale: "1" }, { scale: "1.04" }, { scale: "1" }], { duration: 420 / getSetting("ui.motion.speed"), easing: "cubic-bezier(0.34, 1.56, 0.64, 1)" });
}

/** Which cards go into which folder now, and which come out of one. */
function flightsOf(envId: string, before: Set<string>, after: Set<string>, was: ReadonlyMap<string, string>, is: ReadonlyMap<string, string>) {
  const out = new Map<string, { ids: string[]; folder: Rect; way: "in" | "out" }>();
  for (const [way, at, from, to] of [["in", is, before, after] as const, ["out", was, after, before] as const])
    for (const [id, g] of at) {
      if (!from.has(id) || to.has(id)) continue;
      const folder = way === "in" ? seenGroups(envId).find((x) => x.id === g) : groupOf(envId, g);
      if (!folder) continue;
      const f = out.get(way + g) ?? { ids: [], folder, way };
      f.ids.push(id);
      out.set(way + g, f);
    }
  return [...out.values()];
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
      className="h-7 w-12 shrink-0 rounded-full text-center text-xs text-fg-muted tabular transition-[background-color,scale] duration-[calc(140ms*var(--k-dur,1))] hover:bg-tint/8 hover:text-fg active:scale-95"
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
  const noteStructure = useQuery({ ...notesQuery(envId), select: noteStructureOf });
  const noteKey = noteStructure.data ?? "";
  useNotesLive(envId);
  useGroupsLive(envId);
  const parts = useGroupParts();
  const closedGroups = useQuery({ ...groupsQuery(envId), select: closedKeyOf });
  const closedKey = closedGroups.data ?? "";
  const groupsKnown = closedGroups.data !== undefined;
  // Until the groups are known, what is in closed ones would show and then vanish. Without them (an error) everything shows.
  const ready = !closedGroups.isPending || closedGroups.failureCount > 0;
  const closed = useMemo(() => closedIn(envId, closedKey), [envId, closedKey]);
  const wires = useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => wiresOf(v, parts, closed) }).data ?? [];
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

  useLayoutEffect(() => {
    store.setNodeSize(nodeW, nodeH);
  }, [store, nodeW, nodeH]);

  // ---- cache → store
  const wasClosed = useRef(closed);
  useLayoutEffect(() => {
    const v = ops.view(envId);
    if (!v || !ready) return;
    const notes = notesOf(envId);
    setStandsFor(v.resources, parts, closed);
    const items = [...onCanvas(v.resources, parts).map((r) => ({ id: r.id, p: r.position })), ...notes.map((n) => ({ id: n.id, p: { x: n.x, y: n.y } }))].filter((it) => !closed.has(it.id));
    const was = wasClosed.current;
    wasClosed.current = closed;
    const flights = was === closed || latest.current.reduce ? [] : flightsOf(envId, new Set(store.ids), new Set(items.map((it) => it.id)), was, closed);
    for (const f of flights) if (f.way === "in") fly(f.ids, f.folder, "in");
    for (const it of items) if (!store.dragging.has(it.id) && !store.heading.has(it.id)) store.setPos(it.id, it.p);
    // A focused card that goes into a closed group hands the keyboard to it.
    const focused = closed.get(document.activeElement?.closest<HTMLElement>("[data-node-id]")?.dataset.nodeId ?? "");
    // Reading order (rows, then columns) so Tab walks the cards (and notes) the way the eye does.
    const ids = items.sort((a, b) => a.p.y - b.p.y || a.p.x - b.p.x).map((it) => it.id);
    store.setIds(ids);
    // The cards that come back are there once this commit is through, and not painted yet.
    queueMicrotask(() => {
      if (focused && document.activeElement === document.body) document.querySelector<HTMLElement>(`[data-group-id="${CSS.escape(focused)}"]`)?.focus({ preventScroll: true });
      for (const f of flights) if (f.way === "out") fly(f.ids, f.folder, "out");
    });
  }, [store, envId, structure, noteKey, parts, closed, ready]);

  const selKey = selection.join(",");
  useLayoutEffect(() => {
    store.setSelected(selKey ? selKey.split(",") : []);
    setSelectedNotes(selKey ? selKey.split(",").filter(isNoteId) : []);
    // Selecting cards hands the palette's subject back from a clicked group to them.
    if (selKey) selectedGroup.set(null);
  }, [store, selKey]);
  useEffect(
    () => () => {
      setSelectedNotes([]);
      selectedGroup.set(null);
    },
    [],
  );

  useEffect(() => {
    setReducedMotion(reduce);
    relayAll();
  }, [reduce]);

  // Drop deleted resources from the selection so the panel doesn't point at nothing.
  useEffect(() => {
    const v = ops.view(envId);
    if (!v || noteStructure.isPending) return; // still loading
    const ids = new Set([...v.resources.map((r) => r.id), ...notesOf(envId).map((n) => n.id)]);
    // A volume or a file attached to a service is no card of its own, and can be selected all the same.
    const there = (id: string) => ids.has(id) || !!volumeIn(v, id) || !!fileIn(v, id);
    const { selection: sel, onSelectionChange: emit } = latest.current;
    if (!sel.every(there)) emit(sel.filter(there));
  }, [envId, structure, noteKey, noteStructure.isPending]);

  /** Saves moved cards: services as node positions, notes through the notes API. */
  const savePlaces = (after: Positions) => {
    const res: Positions = {};
    const notes: Record<string, { x: number; y: number }> = {};
    for (const [id, p] of Object.entries(after)) (isNoteId(id) ? notes : res)[id] = p;
    if (Object.keys(res).length) ops.savePositions(envId, res);
    if (Object.keys(notes).length) moveNotes(envId, notes);
  };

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
    // All: the groups with their tabs too.
    const r = union([...(ids ?? store.ids).map((id) => store.rect(closed.get(id) ?? id)).filter((x) => !!x), ...(ids ? [] : [...store.boxes.values()].map((b) => b().rect))]);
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
  /** What is in a closed group is where that is. */
  const reveal = (id: string) => revealRect(store.rect(closed.get(id) ?? id));
  const revealRect = (r: Rect | undefined) => {
    if (!r || !store.size.w) return;
    const v = visibleRect(store.vp, store.size);
    const m = 48 / store.vp.zoom;
    if (contains({ x: v.x + m, y: v.y + m, w: v.w - 2 * m, h: v.h - 2 * m }, r)) return;
    void animateTo(store, centreOn({ x: r.x + r.w / 2, y: r.y + r.h / 2 }, store.vp.zoom, store.size), latest.current.reduce);
  };

  // First open without a saved view: fit once the canvas has a size.
  useLayoutEffect(() => {
    if (viewport || !ready) return;
    let done = false;
    const tryFit = () => {
      if (done || !store.size.w) return;
      done = true;
      if (store.ids.length || store.boxes.size) fit(undefined, true);
      else store.setVp(centreOn({ x: 0, y: 0 }, 1, store.size));
    };
    tryFit();
    return store.on("size", tryFit);
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- once per mount, as soon as the cards are known
  }, [store, ready]);

  // ---- moving cards (spring to targets; used by auto-layout and undo/redo of moves)
  const springPositions = (target: Positions) => {
    const ids = Object.keys(target).filter((id) => store.pos.has(id));
    const from = new Map(ids.map((id) => [id, { ...store.pos.get(id)! }]));
    const goals = new Map(ids.map((id) => [id, { ...target[id]! }]));
    /** Until someone takes the card, or a newer flight does. */
    const flying = (id: string) => store.heading.get(id) === goals.get(id);
    const land = () => {
      for (const id of ids) if (flying(id)) store.heading.delete(id);
    };
    for (const [id, p] of goals) store.heading.set(id, p);
    savePlaces(target); // now, not on landing: a card taken on the way is saved where it is dropped
    if (latest.current.reduce) {
      for (const id of ids) store.setPos(id, target[id]!);
      land();
      store.emit("rest");
      return Promise.resolve();
    }
    store.emit("rest");
    return animate(0, 1, {
      ...springOf("gentle"),
      onUpdate: (t) => {
        for (const id of ids) {
          if (!flying(id)) continue;
          const a = from.get(id)!;
          const b = target[id]!;
          store.setPos(id, { x: a.x + (b.x - a.x) * t, y: a.y + (b.y - a.y) * t });
        }
      },
    }).then(land);
  };

  // Services stacked on the same spot (a paste, an import, two adds at once): the later ones
  // spring aside and are saved there. Cards in a drag or already moving are left alone.
  useEffect(() => {
    const v = ops.view(envId);
    if (!v || !groupsKnown) return; // what is hidden may lie under a card that is seen
    const free = onCanvas(v.resources, parts).filter((r) => !closed.has(r.id) && !store.dragging.has(r.id) && !store.heading.has(r.id));
    const moves = unstack(
      free.map((r) => ({ id: r.id, ...r.position })),
      getSetting("ui.canvas.node.width") + getSetting("ui.canvas.layout.gap_x"),
      getSetting("ui.canvas.unstack_within"),
    );
    if (Object.keys(moves).length) void springPositions(moves);
    // Not when a group opens: who opens it moves what is in the way, and that move is still on its way to the others.
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- runs when the cards change; springPositions is rebuilt every render
  }, [store, envId, structure, parts, groupsKnown]);

  /** Moved cards as one undo step, together with the group boxes: those are saved as they are drawn around the cards now. */
  const rememberMove = (label: string, before: Positions, after: Positions, boxes = boxesStep(envId)) => {
    const go = (rects: GroupMove["groups"]["after"], cards: Positions) => {
      moveGroups(envId, rects);
      return springPositions(cards);
    };
    moveGroups(envId, boxes.after);
    store.emit("rest");
    pushUndo({ label, undo: () => go(boxes.before, before), redo: () => go(boxes.after, after) });
  };

  /** A group box was dragged with its cards (and the boxes inside it): saved, and undone, as one step. */
  const groupMoved = (m: GroupMove) => {
    savePlaces(m.cards.after);
    rememberMove("Moved a group", m.cards.before, m.cards.after, m.groups);
  };

  const movedLabel = (ids: string[]) => {
    const notes = ids.filter(isNoteId).length;
    if (notes === ids.length) return notes === 1 ? "Moved a note" : `Moved ${notes} notes`;
    return ids.length === 1 ? `Moved ${ops.resourceOf(envId, ids[0]!)?.name ?? "service"}` : notes ? `Moved ${ids.length} items` : `Moved ${ids.length} services`;
  };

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
      // Attached volumes are tabs, not nodes (D46), but selectable like the marquee picks them.
      selectAll: () => select([...store.ids, ...onCanvas(ops.view(envId)?.resources ?? [], groupPartsShown()).filter((r) => store.pos.has(r.id)).flatMap((r) => r.volumes.map((v) => v.id))]),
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
        savePlaces(after);
        rememberMove(movedLabel(ids), before, after);
      },
      autoLayout: () => {
        const v = ops.view(envId);
        if (!v?.resources.length) return;
        // A closed group stands in the layout like a card, with the references of what is in it.
        const hidden = insideClosed(groupsOf(envId));
        const at = (ids: string[]) => ids.map((id) => hidden.get(id) ?? id);
        const all = onCanvas(v.resources, groupPartsShown());
        const folders = seenGroups(envId).filter((g) => g.folded);
        const placed = layered(
          [
            ...all.filter((r) => !hidden.has(r.id)).map((r) => ({ id: r.id, refs: at(r.references), x: r.position.x, y: r.position.y, h: store.rect(r.id)?.h ?? getSetting("ui.canvas.node.height") })),
            ...folders.map((g) => ({ id: g.id, refs: at(all.filter((r) => hidden.get(r.id) === g.id).flatMap((r) => r.references)).filter((id) => id !== g.id), x: g.x, y: g.y, h: g.h })),
          ],
          getSetting("ui.canvas.node.width"),
          getSetting("ui.canvas.layout.gap_x"),
          getSetting("ui.canvas.layout.gap_y"),
        );
        const target: Positions = Object.fromEntries(Object.entries(placed).filter(([id]) => !folders.some((g) => g.id === id)));
        const before: Positions = Object.fromEntries(Object.keys(target).map((id) => [id, { ...store.pos.get(id)! }]));
        const boxes: GroupMove["groups"]["after"] = {};
        for (const g of folders) {
          const [dx, dy] = [Math.round(placed[g.id]!.x - g.x), Math.round(placed[g.id]!.y - g.y)];
          boxes[g.id] = { x: g.x + dx, y: g.y + dy };
          const inside = hiddenIn(envId, [g.id]);
          for (const [id, p] of inside.cards) [before[id], target[id]] = [p, { x: p.x + dx, y: p.y + dy }];
          for (const [id, r] of inside.groups) boxes[id] = { ...r, x: r.x + dx, y: r.y + dy };
        }
        // Every card springs to its place; wires follow through the physics loop; then the view fits.
        void springPositions(target).then(() => fit());
        rememberMove("Tidied the layout", before, target, folders.length ? boxesStep(envId, boxes) : undefined);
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
      moveCards: (to) => void springPositions(to),
      size: (id) => store.dims.get(id) ?? (isNoteId(id) ? notesOf(envId).find((n) => n.id === id) : undefined) ?? store.defaultSize,
      cards: () => store.resting(),
    });
    return () => canvasHandle.set(null);
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- callbacks read refs and the store
  }, [envId, store]);

  // Positions are saved when the user leaves the canvas, not lost in the debounce.
  useEffect(
    () => () => {
      ops.flushPositions();
      flushNoteMoves();
      flushGroupMoves();
    },
    [],
  );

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
      if (isNoteId(id)) startNoteEdit(id);
      else onOpenResource(id);
    }
  };

  return (
    <div className="k-canvas relative h-full w-full">
      <Surface
        store={store}
        reduce={reduce}
        onSelect={(ids) => {
          selectedGroup.set(null);
          latest.current.onSelectionChange(ids);
        }}
        onOpen={(id) => (isNoteId(id) ? startNoteEdit(id) : onOpenResource(id))}
        onNodeMenu={(e, id) => {
          const sel = latest.current.selection;
          const multi = sel.length > 1 && sel.includes(id);
          if (!multi && !(sel.length === 1 && sel[0] === id)) select([id]);
          // A note: the note menu for the selected notes. Services: as before, with notes left out.
          if (isNoteId(id)) return openContextMenu(e, () => noteMenu(multi ? sel.filter(isNoteId) : [id]));
          const res = sel.filter((x) => !isNoteId(x));
          openContextMenu(e, () => (multi && res.length > 1 ? multiMenu(res) : isFreeVolume(envId, id) ? volumeMenu(id) : nodeMenu(envId, id)));
        }}
        onPaneMenu={(e, at) => {
          // "Add service…" from this menu lands where you right-clicked.
          // center() returns a centre point; callers subtract half a card.
          store.setPlaceAt({ x: Math.round(at.x), y: Math.round(at.y) });
          openContextMenu(e, paneMenu());
        }}
        onMoved={(after, before) => {
          const over = groupAt(centre(union(Object.keys(after).map((id) => store.rect(id)!))!), seenGroups(envId));
          if (over?.folded) {
            select([]);
            selectedGroup.set(over.id);
            return putInClosed(envId, over.id, before);
          }
          savePlaces(after);
          rememberMove(movedLabel(Object.keys(after)), before, after);
        }}
        canDrop={(dragged, over) => isFreeVolume(envId, dragged) && !ops.cannotAttach(envId, over)}
        onDrop={(dragged, over) => void ops.attachVolume(envId, over, dragged).then(() => pulse(over, latest.current.reduce))}
        underlay={
          <>
            <GroupLayer envId={envId} store={store} onMoved={groupMoved} onPick={() => select([])} onReveal={revealRect} />
            <WireLayer store={store} wires={wires} closed={closed} />
          </>
        }
        overlay={<WireBubble store={store} nameOf={(id) => ops.resourceOf(envId, id)?.name ?? groupOf(envId, id)?.title ?? id} />}
        hud={<AnimatePresence>{minimap && <Minimap key="mm" store={store} />}</AnimatePresence>}
      >
        <NodeLayer store={store} onKey={onKey} render={(id) => (isNoteId(id) ? <NoteCard envId={envId} id={id} store={store} /> : <ServiceNode id={id} store={store} />)} />
      </Surface>
      {empty && <EmptyCanvas spring={spring} onAdd={(m) => setAddMode(m)} envId={envId} />}
      <CanvasBar envId={envId} onAdd={() => setAddMode("any")} onReview={() => setReview(true)} zoom={<ZoomReadout store={store} />} />
      <AddServiceDialog envId={envId} open={addMode !== null} mode={addMode ?? "any"} prefill={addPrefill} onOpenChange={(o) => !o && setAddMode(null)} />
      <ReviewSheet envId={envId} open={review} onOpenChange={setReview} />
      <ExportDialog envId={envId} store={store} />
    </div>
  );
}

function EmptyCanvas({ envId, onAdd, spring }: { envId: string; onAdd(mode: AddMode): void; spring: ReturnType<typeof useSpring> }) {
  // One click stages the database template (generated password, volume, backups), like the Add picker.
  const starters = useStarters();
  const quick = (s: (typeof starters)[number]) =>
    quickAdd(envId, s.id, s.title).then(
      (ids) => ids.length && canvasHandle.get()?.select(ids),
      () => {},
    );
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
        <div className="mt-5 grid w-full gap-2" style={{ gridTemplateColumns: `repeat(${starters.length + 1}, minmax(0, 1fr))` }}>
          {starters.map((s) => (
            <Button key={s.id} variant="secondary" size="lg" className="h-auto flex-col gap-1.5 py-3" onClick={() => quick(s)}>
              <NodeIcon icon={s.icon} name={s.title} size={24} />
              <span className="text-xs">{s.title}</span>
            </Button>
          ))}
          <Button variant="secondary" size="lg" className="h-auto flex-col gap-1.5 py-3" onClick={() => onAdd("repo")}>
            <NodeIcon icon={{ kind: "svgl", value: "github_dark" }} name="GitHub" size={24} />
            <span className="text-xs">Repo</span>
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
    <div className="rounded-lg bg-surface p-3.5 shadow-[0_0_0_1px_var(--color-line),var(--shadow-node)]" style={{ width: w, height: h }}>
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

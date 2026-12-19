// Group boxes behind the cards (D152): a rounded box in a soft wash of its
// colour with a stronger outline and a header (icon, title, card count), like
// Railway's service groups and Figma sections. Drag the header (or the body,
// ui.canvas.group.drag_body) to move the box with every card whose centre is
// inside it and every box wholly inside it; drag an edge or corner to resize
// it (cards never move); double-click the title to rename; click the icon to
// pick another. While a card is dragged, the box it would land in lights up.
// Rendered in the engine's underlay, before the wires, so wires draw above.
import { animate, AnimatePresence, motion, useMotionValue, type MotionValue } from "motion/react";
import { useEffect, useLayoutEffect, useRef, useState, type PointerEvent as ReactPointerEvent } from "react";
import { springOf, useReduce, useSpring } from "@/lib/motion";
import { pushUndo } from "@/lib/undo";
import { IconPicker } from "@/panel/IconPicker";
import { ResourceIcon } from "@/panel/ResourceIcon";
import { getSetting, useSetting } from "@/settings/store";
import { openContextMenu } from "@/ui/context-menu";
import { union, type Pt, type Rect } from "./engine/math";
import { useStoreValue, type CanvasStore } from "./engine/store";
import type { Group, GroupRect } from "./groups-api";
import { carried, centre, edgeCursor, edgesAt, groupAt, resize } from "./groups-geom";
import { parsePresets } from "./brand";
import { colorOf, dropGroup, groupsOf, iconGroup, moveGroups, renamingGroup, selectedGroup, updateGroup, useGroups } from "./groups";
import { groupMenu } from "./groups-actions";

/** What a finished group drag moved, for saving and one undo step. */
export interface GroupMove {
  cards: { before: Record<string, Pt>; after: Record<string, Pt> };
  groups: { before: Record<string, GroupRect>; after: Record<string, GroupRect> };
}

interface LayerProps {
  envId: string;
  store: CanvasStore;
  /** A box (with its cards) was dragged somewhere else. */
  onMoved(m: GroupMove): void;
  /** A box was clicked: the cards' selection clears. */
  onPick(): void;
}

type Live = { x: MotionValue<number>; y: MotionValue<number>; w: MotionValue<number>; h: MotionValue<number> };
/** Each mounted box's motion values, so a dragged box carries the boxes inside it frame by frame. */
const live = new Map<string, Live>();

const rectOf = (l: Live): Rect => ({ x: l.x.get(), y: l.y.get(), w: l.w.get(), h: l.h.get() });

function GroupBox({ g, envId, store, onMoved, onPick }: LayerProps & { g: Group }) {
  const reduce = useReduce();
  const spring = useSpring("bouncy");
  const header = useSetting("ui.canvas.group.header_height");
  const fill = useSetting("ui.canvas.group.fill_opacity");
  const border = useSetting("ui.canvas.group.border_opacity");
  const selected = selectedGroup.use() === g.id;
  const target = dropGroup.use() === g.id;
  const renaming = renamingGroup.use() === g.id;
  const picking = iconGroup.use() === g.id;
  const busy = useRef(false);
  const mv: Live = { x: useMotionValue(g.x), y: useMotionValue(g.y), w: useMotionValue(g.w), h: useMotionValue(g.h) };
  const [cursor, setCursor] = useState<string | undefined>();

  // Registered for carrying; "pos" tells the header counts that the boxes changed.
  useLayoutEffect(() => {
    live.set(g.id, mv);
    store.emit("pos");
    return () => {
      live.delete(g.id);
      store.emit("pos");
    };
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- motion values are stable per box
  }, [g.id, store]);

  // The cache moved the box (undo, another viewer, a save): spring there unless a gesture holds it.
  useLayoutEffect(() => {
    if (busy.current) return;
    const to = { x: g.x, y: g.y, w: g.w, h: g.h };
    const runs = (Object.keys(to) as (keyof Live)[]).map((k) => (reduce ? (mv[k].set(to[k]), undefined) : animate(mv[k], to[k], springOf("gentle"))));
    void Promise.all(runs).then(() => store.emit("pos"));
    return () => runs.forEach((a) => a?.stop());
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- motion values are stable per box
  }, [g.x, g.y, g.w, g.h, reduce]);

  /** Cards whose centre is inside the box, counted live (from the boxes' live places) for the header. */
  const count = useStoreValue(store, "pos", () => {
    const boxes = [...live].map(([id, l]) => ({ id, ...rectOf(l) }));
    let n = 0;
    for (const c of store.rects()) if (groupAt(centre(c.rect), boxes)?.id === g.id) n++;
    return n;
  });

  const colors = useSetting("ui.canvas.group.colors");
  const color = colorOf(g, parsePresets(colors));
  const grab = () => (getSetting("ui.canvas.group.handle_size") / 2) / store.vp.zoom;

  const onPointerMove = (e: ReactPointerEvent) => {
    if (busy.current) return;
    const edges = edgesAt(store.toWorld(e.clientX, e.clientY), rectOf(mv), grab());
    setCursor(edges ? edgeCursor(edges) : undefined);
  };

  const onPointerDown = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (e.button !== 0) return;
    const t = e.target as Element;
    if (t.closest("input,button,[data-nodrag]")) return;
    const at = store.toWorld(e.clientX, e.clientY);
    const start = rectOf(mv);
    const edges = edgesAt(at, start, grab());
    const onHeader = !!t.closest(".k-group-head");
    // Shift/⌘ and plain body drags (when turned off) fall through to the canvas: selection box, pan.
    if (!edges && !onHeader && (e.shiftKey || e.metaKey || e.ctrlKey || !getSetting("ui.canvas.group.drag_body"))) return;
    e.stopPropagation();
    e.preventDefault();
    const node = e.currentTarget;
    node.setPointerCapture(e.pointerId);
    busy.current = true;
    const snap = getSetting("ui.canvas.snap") ? getSetting("ui.canvas.grid_gap") : 0;
    const threshold = getSetting("ui.canvas.drag.threshold") / store.vp.zoom;
    let moved = false;
    let rect = start;
    let plan: { cards: Map<string, Pt>; groups: Map<string, Rect> } | null = null;

    const move = (ev: PointerEvent) => {
      const w = store.toWorld(ev.clientX, ev.clientY);
      let dx = w.x - at.x;
      let dy = w.y - at.y;
      if (!moved && Math.hypot(dx, dy) < threshold) return;
      moved = true;
      if (edges) {
        rect = resize(start, edges, dx, dy, { w: getSetting("ui.canvas.group.min_width"), h: getSetting("ui.canvas.group.min_height") }, ev.altKey ? 0 : snap);
        mv.x.set(rect.x);
        mv.y.set(rect.y);
        mv.w.set(rect.w);
        mv.h.set(rect.h);
        store.emit("pos");
        return;
      }
      if (!plan) {
        const others = groupsOf(envId).filter((o) => o.id !== g.id);
        const c = carried({ id: g.id, ...start }, store.rects(), others.map((o) => ({ id: o.id, ...(live.get(o.id) ? rectOf(live.get(o.id)!) : o) })));
        plan = { cards: new Map(c.cards.map((id) => [id, { ...store.pos.get(id)! }])), groups: new Map(c.groups.map((id) => [id, live.get(id) ? rectOf(live.get(id)!) : groupsOf(envId).find((o) => o.id === id)!])) };
      }
      if (snap && !ev.altKey) {
        dx = Math.round((start.x + dx) / snap) * snap - start.x;
        dy = Math.round((start.y + dy) / snap) * snap - start.y;
      }
      rect = { ...start, x: start.x + dx, y: start.y + dy };
      mv.x.set(rect.x);
      mv.y.set(rect.y);
      for (const [id, p] of plan.cards) store.setPos(id, { x: p.x + dx, y: p.y + dy });
      for (const [id, r] of plan.groups) {
        const l = live.get(id);
        l?.x.set(r.x + dx);
        l?.y.set(r.y + dy);
      }
    };

    const up = (ev: PointerEvent) => {
      node.removeEventListener("pointermove", move);
      node.removeEventListener("pointerup", up);
      node.removeEventListener("pointercancel", up);
      busy.current = false;
      if (!moved) {
        // A click: this box becomes the palette's subject; the cards' selection clears.
        selectedGroup.set(g.id);
        onPick();
        return;
      }
      if (ev.type === "pointercancel") {
        // Interrupted (the system took the pointer): everything goes back.
        for (const k of ["x", "y", "w", "h"] as const) mv[k].set(start[k]);
        for (const [id, p] of plan?.cards ?? []) store.setPos(id, p);
        for (const [id, o] of plan?.groups ?? []) {
          live.get(id)?.x.set(o.x);
          live.get(id)?.y.set(o.y);
        }
        return;
      }
      const r = (v: number) => Math.round(v);
      const at2 = { x: r(rect.x), y: r(rect.y), w: r(rect.w), h: r(rect.h) };
      if (edges) {
        const before = { [g.id]: { ...start } };
        const after = { [g.id]: at2 };
        moveGroups(envId, after);
        pushUndo({ label: "Resized a group", undo: () => moveGroups(envId, before), redo: () => moveGroups(envId, after) });
        return;
      }
      const dx = at2.x - start.x;
      const dy = at2.y - start.y;
      const m: GroupMove = { cards: { before: {}, after: {} }, groups: { before: { [g.id]: { x: start.x, y: start.y } }, after: { [g.id]: { x: at2.x, y: at2.y } } } };
      for (const [id, p] of plan?.cards ?? []) {
        m.cards.before[id] = p;
        m.cards.after[id] = { x: r(p.x + dx), y: r(p.y + dy) };
        store.setPos(id, m.cards.after[id]);
      }
      for (const [id, o] of plan?.groups ?? []) {
        m.groups.before[id] = { x: o.x, y: o.y };
        m.groups.after[id] = { x: r(o.x + dx), y: r(o.y + dy) };
      }
      onMoved(m);
    };
    node.addEventListener("pointermove", move);
    node.addEventListener("pointerup", up);
    node.addEventListener("pointercancel", up);
  };

  const icon = g.icon?.kind ? g.icon : undefined;
  return (
    <motion.section
      className="k-group"
      data-group-id={g.id}
      data-selected={selected || undefined}
      data-target={target || undefined}
      style={{
        x: mv.x,
        y: mv.y,
        width: mv.w,
        height: mv.h,
        cursor,
        ["--k-group" as string]: color,
        ["--k-group-fill" as string]: `${Math.round(fill * 100)}%`,
        ["--k-group-line" as string]: `${Math.round(border * 100)}%`,
      }}
      initial={reduce ? false : { opacity: 0, scale: 0.97 }}
      animate={{ opacity: 1, scale: 1 }}
      exit={reduce ? { opacity: 0 } : { opacity: 0, scale: 0.97 }}
      transition={spring}
      onPointerDown={onPointerDown}
      onPointerMove={onPointerMove}
      onPointerLeave={() => !busy.current && setCursor(undefined)}
      onDoubleClick={(e) => {
        e.stopPropagation();
        if ((e.target as Element).closest(".k-group-head")) renamingGroup.set(g.id);
      }}
      onContextMenu={(e) => {
        e.stopPropagation();
        selectedGroup.set(g.id);
        onPick();
        openContextMenu(e, groupMenu(envId, g.id));
      }}
      aria-label={`Group ${g.title}, ${count} ${count === 1 ? "card" : "cards"}`}
    >
      <div className="k-group-head" style={{ height: header }}>
        <IconPicker
          value={icon}
          open={picking}
          onOpenChange={(o) => iconGroup.set(o ? g.id : null)}
          color={g.color || undefined}
          onColor={(c) => updateGroup(envId, g.id, { color: c ?? "" }, "Recoloured a group")}
          onChange={(i) => updateGroup(envId, g.id, { icon: i ?? {} }, i ? "Changed a group's icon" : "Removed a group's icon")}
        >
          <button type="button" className="k-group-icon" aria-label={icon ? "Change the group's icon" : "Add an icon"} title={icon ? "Change icon" : "Add icon"}>
            {icon ? <ResourceIcon icon={icon} size={18} /> : <span className="k-group-dot" aria-hidden />}
          </button>
        </IconPicker>
        {renaming ? (
          <TitleInput
            initial={g.title}
            onDone={(v) => {
              renamingGroup.set(null);
              const t = v.trim();
              if (t && t !== g.title) updateGroup(envId, g.id, { title: t }, "Renamed a group");
            }}
          />
        ) : (
          <span className="k-group-title" title="Double-click to rename">
            {g.title}
          </span>
        )}
        <AnimatePresence initial={false}>
          {count > 0 && (
            <motion.span key="n" className="k-group-count tabular" initial={{ opacity: 0, scale: 0.6 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.6 }} transition={spring}>
              <NumberRoll n={count} />
            </motion.span>
          )}
        </AnimatePresence>
      </div>
      {(["nw", "ne", "sw", "se"] as const).map((c) => (
        <span key={c} className="k-group-corner" data-c={c} aria-hidden />
      ))}
    </motion.section>
  );
}

/** The card count, rolling to its new value. */
function NumberRoll({ n }: { n: number }) {
  const spring = useSpring("snappy");
  return (
    <AnimatePresence mode="popLayout" initial={false}>
      <motion.span key={n} initial={{ y: "-60%", opacity: 0 }} animate={{ y: 0, opacity: 1 }} exit={{ y: "60%", opacity: 0 }} transition={spring} style={{ display: "inline-block" }}>
        {n}
      </motion.span>
    </AnimatePresence>
  );
}

function TitleInput({ initial, onDone }: { initial: string; onDone(v: string): void }) {
  const ref = useRef<HTMLInputElement>(null);
  const done = useRef(false);
  useEffect(() => {
    ref.current?.focus({ preventScroll: true });
    ref.current?.select();
  }, []);
  const finish = (v: string) => {
    if (done.current) return;
    done.current = true;
    onDone(v);
  };
  return (
    <input
      ref={ref}
      className="k-group-title-input"
      defaultValue={initial}
      maxLength={80}
      aria-label="Group title"
      onBlur={(e) => finish(e.currentTarget.value)}
      onKeyDown={(e) => {
        e.stopPropagation(); // canvas and global shortcuts leave typing alone
        if (e.key === "Enter") finish(e.currentTarget.value);
        if (e.key === "Escape") finish(initial);
      }}
      onPointerDown={(e) => e.stopPropagation()}
      onContextMenu={(e) => e.stopPropagation()}
    />
  );
}

/** Every group of the environment, larger boxes first so a box inside another draws (and hits) on top. */
export function GroupLayer(props: LayerProps) {
  const { envId, store } = props;
  const groups = useGroups(envId).data ?? [];
  const sorted = [...groups].sort((a, b) => b.w * b.h - a.w * a.h);
  const layer = useRef<HTMLDivElement>(null);
  const handle = useSetting("ui.canvas.group.handle_size");

  // Handles and the grab band keep their size on screen: expose 1/zoom to CSS.
  useLayoutEffect(() => {
    const apply = () => layer.current?.style.setProperty("--k-iz", String(1 / store.vp.zoom));
    apply();
    return store.on("vp", apply);
  }, [store]);

  // While cards are dragged, light the box their middle would land in; the frame after the drag ends, none.
  useEffect(() => {
    let raf = 0;
    const off = store.on("pos", () => {
      if (!store.dragging.size) return dropGroup.set(null);
      const box = union([...store.dragging].map((id) => store.rect(id)).filter((r): r is Rect => !!r));
      dropGroup.set(box ? (groupAt(centre(box), groupsOf(envId))?.id ?? null) : null);
      cancelAnimationFrame(raf);
      raf = requestAnimationFrame(function check() {
        if (store.dragging.size) raf = requestAnimationFrame(check);
        else dropGroup.set(null);
      });
    });
    return () => {
      off();
      cancelAnimationFrame(raf);
      dropGroup.set(null);
    };
  }, [store, envId]);

  return (
    <div ref={layer} className="k-groups" style={{ ["--k-group-handle" as string]: `${handle}px` }}>
      <AnimatePresence>
        {sorted.map((g) => (
          <GroupBox key={g.id} g={g} {...props} />
        ))}
      </AnimatePresence>
    </div>
  );
}

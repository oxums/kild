// Group boxes behind the cards (D152): a calm panel in a trace of its colour,
// closed evenly around its cards (evenBoxes), with its title in the corner,
// like Railway's service groups and Figma sections. Drag the header (or the body,
// ui.canvas.group.drag_body) to move the box with every card whose centre is
// inside it and every box wholly inside it; drag an edge or corner to resize
// it (cards never move), double-click one to fit it to the cards; double-click
// the title to rename; click the icon to pick another. While a card is dragged, the box it would land in lights up.
// Rendered in the engine's underlay, before the wires, so wires draw above.
import { animate, AnimatePresence, motion, useMotionValue, type MotionValue } from "motion/react";
import { useEffect, useLayoutEffect, useRef, useState, type PointerEvent as ReactPointerEvent, type RefObject } from "react";
import { runAction } from "@/actions/registry";
import { springOf, useReduce, useSpring } from "@/lib/motion";
import { pushUndo } from "@/lib/undo";
import { IconPicker } from "@/panel/IconPicker";
import { ResourceIcon } from "@/panel/ResourceIcon";
import { getSetting, useSetting } from "@/settings/store";
import { openContextMenu } from "@/ui/context-menu";
import { union, type Pt, type Rect } from "./engine/math";
import type { CanvasStore } from "./engine/store";
import type { Group, GroupRect } from "./groups-api";
import { carried, centre, edgeCursor, edgesAt, evenBoxes, groupAt, resize, type Contents } from "./groups-geom";
import { parsePresets } from "./brand";
import { boxesOf, boxesStep, colorOf, dropGroup, groupsOf, iconGroup, moveGroups, renamingGroup, selectedGroup, updateGroup, useGroups } from "./groups";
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

/** Cards that have not moved for this long (ms) are at rest: a few frames, too short to see. */
const REST = 60;

/** Height of the title row (.k-group-head in canvas.css). */
const HEAD = 24;

const rectOf = (l: Live): Rect => ({ x: l.x.get(), y: l.y.get(), w: l.w.get(), h: l.h.get() });

/** A box is held by the pointer: until it is let go, no frame closes in on anything. */
let held = false;

function GroupBox({ g, envId, store, onMoved, onPick, opening }: LayerProps & { g: Group & { contents: Contents }; opening: RefObject<boolean> }) {
  const reduce = useReduce();
  const spring = useSpring("bouncy");
  const header = useSetting("ui.canvas.group.header_height");
  const pad = useSetting("ui.canvas.group.padding");
  const top = pad + header; // the room above the cards
  const fill = useSetting("ui.canvas.group.fill_opacity");
  const border = useSetting("ui.canvas.group.border_opacity");
  const selected = selectedGroup.use() === g.id;
  const target = dropGroup.use() === g.id;
  const renaming = renamingGroup.use() === g.id;
  const picking = iconGroup.use() === g.id;
  const busy = useRef(false);
  const mv: Live = { x: useMotionValue(g.x), y: useMotionValue(g.y), w: useMotionValue(g.w), h: useMotionValue(g.h) };
  const [cursor, setCursor] = useState<string | undefined>();
  const [ended, setEnded] = useState(0); // a gesture may end in the box it began with: the frame still has to go back there
  const abort = useRef<(() => void) | null>(null);

  // Registered for carrying.
  useLayoutEffect(() => {
    live.set(g.id, mv);
    return () => {
      live.delete(g.id);
      abort.current?.(); // deleted by someone else in the middle of a drag
    };
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- motion values are stable per box
  }, [g.id]);

  // The cache moved the box (undo, another viewer, a save): spring there unless a gesture holds it.
  useLayoutEffect(() => {
    if (busy.current) return;
    const to = { x: g.x, y: g.y, w: g.w, h: g.h };
    const runs = (Object.keys(to) as (keyof Live)[]).map((k) => (reduce || opening.current ? (mv[k].set(to[k]), undefined) : animate(mv[k], to[k], springOf("gentle"))));
    return () => runs.forEach((a) => a?.stop());
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- motion values are stable per box
  }, [g.x, g.y, g.w, g.h, reduce, ended]);

  const count = g.contents.count;
  const empty = !g.contents.rects.length;

  const colors = useSetting("ui.canvas.group.colors");
  const color = colorOf(g, parsePresets(colors));
  const grab = () => (getSetting("ui.canvas.group.handle_size") / 2) / store.vp.zoom;

  /** The room above the cards moves the group too, not only the words in it. */
  const inTitleRow = (p: Pt) => p.y - mv.y.get() < top;

  const onPointerMove = (e: ReactPointerEvent) => {
    if (busy.current) return;
    const p = store.toWorld(e.clientX, e.clientY);
    const edges = edgesAt(p, rectOf(mv), grab());
    setCursor(edges ? edgeCursor(edges) : inTitleRow(p) ? "grab" : undefined);
  };

  const onPointerDown = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (e.button !== 0) return;
    const t = e.target as Element;
    if (t.closest("input,button,[data-nodrag]")) return;
    const at = store.toWorld(e.clientX, e.clientY);
    let start = rectOf(mv);
    const edges = edgesAt(at, start, grab());
    const onHeader = !!t.closest(".k-group-head") || inTitleRow(at);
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
    let drawn: ReturnType<typeof boxesOf> = [];
    /** From here on the pointer has the frame: no spring still pulls at it, and it starts where it was going. */
    const take = (id: string, was: Rect): Rect => {
      const l = live.get(id);
      if (l) for (const v of Object.values(l)) v.stop();
      return drawn.find((d) => d.id === id) ?? was;
    };

    const move = (ev: PointerEvent) => {
      if (ev.pointerType === "mouse" && !ev.buttons) return up(); // let go where nobody heard it
      const w = store.toWorld(ev.clientX, ev.clientY);
      let dx = w.x - at.x;
      let dy = w.y - at.y;
      if (!moved && Math.hypot(dx, dy) < threshold) return;
      if (!moved) {
        moved = held = true;
        drawn = boxesOf(envId);
        const { x, y, w: width, h } = take(g.id, start);
        start = { x, y, w: width, h };
      }
      if (edges) {
        rect = resize(start, edges, dx, dy, { w: getSetting("ui.canvas.group.min_width"), h: getSetting("ui.canvas.group.min_height") }, ev.altKey ? 0 : snap);
        mv.x.set(rect.x);
        mv.y.set(rect.y);
        mv.w.set(rect.w);
        mv.h.set(rect.h);
        return;
      }
      if (!plan) {
        const boxes = groupsOf(envId);
        const c = carried(boxes.find((o) => o.id === g.id) ?? { ...start, id: g.id }, store.resting(), boxes);
        const places = new Map(store.resting().map((n) => [n.id, { x: n.rect.x, y: n.rect.y }]));
        for (const id of c.cards) store.heading.delete(id);
        plan = { cards: new Map(c.cards.map((id) => [id, places.get(id)!])), groups: new Map(c.groups.map((id) => [id, take(id, boxes.find((o) => o.id === id)!)])) };
      }
      // By whole steps of the grid, so cards that are on it stay on it.
      if (snap && !ev.altKey) [dx, dy] = [Math.round(dx / snap) * snap, Math.round(dy / snap) * snap];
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

    const stop = () => {
      node.removeEventListener("pointermove", move);
      node.removeEventListener("pointerup", up);
      node.removeEventListener("pointercancel", back);
      busy.current = held = false;
      abort.current = null;
      setEnded((n) => n + 1);
    };
    /** Interrupted (the system took the pointer, the group is gone): everything goes back. */
    const back = () => {
      stop();
      if (!moved) return;
      for (const k of ["x", "y", "w", "h"] as const) mv[k].set(start[k]);
      for (const [id, p] of plan?.cards ?? []) store.setPos(id, p);
      for (const [id, o] of plan?.groups ?? []) {
        live.get(id)?.x.set(o.x);
        live.get(id)?.y.set(o.y);
      }
    };
    const up = () => {
      stop();
      if (!moved) {
        // A click: this box becomes the palette's subject; the cards' selection clears.
        selectedGroup.set(g.id);
        onPick();
        return;
      }
      const r = (v: number) => Math.round(v);
      const at2 = { x: r(rect.x), y: r(rect.y), w: r(rect.w), h: r(rect.h) };
      if (edges) {
        const { before, after } = boxesStep(envId, { [g.id]: at2 }, drawn);
        moveGroups(envId, after);
        pushUndo({ label: "Resized a group", undo: () => moveGroups(envId, before), redo: () => moveGroups(envId, after) });
        return;
      }
      const dx = at2.x - start.x;
      const dy = at2.y - start.y;
      const cards: GroupMove["cards"] = { before: {}, after: {} };
      for (const [id, p] of plan?.cards ?? []) {
        cards.before[id] = p;
        cards.after[id] = { x: r(p.x + dx), y: r(p.y + dy) };
        store.setPos(id, cards.after[id]);
      }
      const to: Record<string, GroupRect> = { [g.id]: at2 };
      for (const [id, o] of plan?.groups ?? []) to[id] = { x: r(o.x + dx), y: r(o.y + dy), w: o.w, h: o.h };
      onMoved({ cards, groups: boxesStep(envId, to, drawn) });
    };
    node.addEventListener("pointermove", move);
    node.addEventListener("pointerup", up);
    node.addEventListener("pointercancel", back);
    abort.current = back;
  };

  const icon = g.icon?.kind ? g.icon : undefined;
  return (
    <motion.section
      className="k-group"
      data-group-id={g.id}
      data-selected={selected || undefined}
      data-target={target || undefined}
      data-empty={empty || undefined}
      style={{
        x: mv.x,
        y: mv.y,
        width: mv.w,
        height: mv.h,
        cursor,
        ["--k-group-left" as string]: `${pad}px`,
        ["--k-group-top" as string]: `${top}px`,
        ["--k-group-room" as string]: top / HEAD,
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
        // The first press captured the pointer, so the event names the box: ask what is under it.
        const under = document.elementFromPoint(e.clientX, e.clientY);
        if (under?.closest(".k-group-icon, .k-group-title-input")) return;
        if (under?.closest(".k-group-head")) renamingGroup.set(g.id);
        else if (edgesAt(store.toWorld(e.clientX, e.clientY), rectOf(mv), grab())) void runAction("group.fit", { subject: { group: g.id } });
      }}
      onContextMenu={(e) => {
        e.stopPropagation();
        selectedGroup.set(g.id);
        onPick();
        openContextMenu(e, groupMenu(envId, g.id));
      }}
      aria-label={`Group ${g.title}, ${count} ${count === 1 ? "card" : "cards"}`}
    >
      <div className="k-group-head" data-icon={!!icon || undefined} data-renaming={renaming || undefined}>
        <IconPicker
          value={icon}
          open={picking}
          onOpenChange={(o) => iconGroup.set(o ? g.id : null)}
          color={g.color || undefined}
          onColor={(c) => updateGroup(envId, g.id, { color: c ?? "" }, "Recoloured a group")}
          onChange={(i) => updateGroup(envId, g.id, { icon: i ?? {} }, i ? "Changed a group's icon" : "Removed a group's icon")}
        >
          <button type="button" className="k-group-icon" aria-label={icon ? "Change the group's icon" : "Add an icon"} title={icon ? "Change icon" : "Add icon"}>
            {icon ? <ResourceIcon icon={icon} size={16} /> : <span className="k-group-mark" aria-hidden />}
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
      </div>
      {empty && (
        <span className="k-group-hint" aria-hidden>
          Drag services here
        </span>
      )}
      {(["nw", "ne", "sw", "se"] as const).map((c) => (
        <span key={c} className="k-group-corner" data-c={c} aria-hidden />
      ))}
    </motion.section>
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

/**
 * The cards' places whenever they rest: a frame follows what was done, not every step of it.
 * `opening`: the canvas was only just opened and is still measuring, so frames stand at once.
 */
function useSettledCards(store: CanvasStore) {
  const [cards, setCards] = useState(() => store.resting());
  const opening = useRef(true);
  useLayoutEffect(() => {
    let t: ReturnType<typeof setTimeout> | undefined;
    let open: ReturnType<typeof setTimeout> | undefined;
    const settle = () => {
      if (store.dragging.size || held) return;
      const now = store.resting();
      setCards((was) => (JSON.stringify(was) === JSON.stringify(now) ? was : now));
    };
    let asked = false;
    const later = () => {
      if (opening.current && !asked) {
        // Sizes come in one by one in the same frame: once after the last, before it is painted.
        asked = true;
        queueMicrotask(() => {
          asked = false;
          settle();
        });
      }
      clearTimeout(t);
      t = setTimeout(() => {
        settle();
        open ??= setTimeout(() => (opening.current = false), REST);
      }, REST);
    };
    settle();
    later();
    const offs = [
      store.on("rest", settle), // moves that end now: together with the boxes
      store.on("ids", settle), // a card came or went
      store.on("pos", later),
    ];
    return () => {
      offs.forEach((off) => off());
      clearTimeout(t);
      clearTimeout(open);
    };
  }, [store]);
  return { cards, opening };
}

/** Every group of the environment, larger boxes first so a box inside another draws (and hits) on top. */
export function GroupLayer(props: LayerProps) {
  const { envId, store } = props;
  const groups = useGroups(envId).data;
  const pad = useSetting("ui.canvas.group.padding");
  const header = useSetting("ui.canvas.group.header_height");
  const hug = useSetting("ui.canvas.group.hug");
  const { cards, opening } = useSettledCards(store);
  const sorted = evenBoxes(groups ?? [], cards, pad, header, hug).sort((a, b) => b.w * b.h - a.w * a.h);
  const layer = useRef<HTMLDivElement>(null);
  const handle = useSetting("ui.canvas.group.handle_size");

  // Handles and the grab band keep their size on screen: expose 1/zoom to CSS.
  useLayoutEffect(() => {
    const apply = () => layer.current?.style.setProperty("--k-iz", String(1 / store.vp.zoom));
    apply();
    return store.on("vp", apply);
  }, [store]);

  // While cards are dragged, light the box their middle would land in (as stored: that decides who belongs); the frame after the drag ends, none.
  useEffect(() => {
    let raf = 0;
    const off = store.on("pos", () => {
      if (!store.dragging.size) return dropGroup.set(null);
      const box = union([...store.dragging].map((id) => store.rect(id)).filter((r): r is Rect => !!r));
      dropGroup.set(box ? (groupAt(centre(box), groupsOf(envId))?.id ?? null) : null);
      cancelAnimationFrame(raf);
      raf = requestAnimationFrame(function check() {
        if (store.dragging.size) raf = requestAnimationFrame(check);
        else {
          dropGroup.set(null);
          store.emit("pos"); // the frames, held during the drag, close in again
        }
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
          <GroupBox key={g.id} g={g} opening={opening} {...props} />
        ))}
      </AnimatePresence>
    </div>
  );
}

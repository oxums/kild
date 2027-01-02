// A group's look: a folder in its colour (D152). The tab carries the name and one dot per service in its
// state; closed, the folder holds a small tile per service. No lines: every state is a stronger fill.
// Its corners follow from the cards' own, read from CSS (.k-group), so they follow the roundness setting
// and can't drift from the cards (FOLDER in groups-geom.ts holds the measures).
import { useQuery } from "@tanstack/react-query";
import { ChevronDown, StickyNote } from "lucide-react";
import { useLayoutEffect, useRef, type ReactNode } from "react";
import { motion, type MotionValue } from "motion/react";
import { envQuery } from "@/api/queries";
import type { EnvironmentView, Icon } from "@/api/types";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { serviceStatus, type StateTone } from "@/ui/status";
import { oklab } from "./brand";
import type { CanvasStore } from "./engine/store";
import { corners, FOLDER, folderPath, type Corners } from "./groups-geom";
import { NodeIcon } from "./NodeIcon";

export interface Member {
  id: string;
  name: string;
  icon?: Icon;
  tone: StateTone;
}

/** The services among `ids` with their states, in that order. Notes are no members. */
export function useMembers(envId: string, ids: readonly string[]): Member[] {
  const select = (v: EnvironmentView) => {
    const by = new Map(v.resources.map((r) => [r.id, r]));
    return ids.flatMap((id): Member[] => {
      const r = by.get(id);
      return r ? [{ id, name: r.name, icon: r.icon, tone: serviceStatus(r.status).tone }] : [];
    });
  };
  return useQuery({ ...envQuery(envId), select }).data ?? [];
}

/** The states worth seeing first when there is no room for all. */
const urgency: StateTone[] = ["crashed", "restarting", "building", "waiting", "queued", "paused", "sleeping", "old", "live"];
const urgent = (m: Member[]) => m.toSorted((a, b) => urgency.indexOf(a.tone) - urgency.indexOf(b.tone));

export function Dots({ members, joining }: { members: Member[]; joining?: boolean }) {
  const max = useSetting("ui.canvas.group.max_dots");
  const shown = members.length > max ? urgent(members).slice(0, max) : members;
  return (
    <span className="k-group-dots" aria-hidden>
      {shown.map((m) => (
        <i key={m.id} data-tone={m.tone} />
      ))}
      {joining && <i data-joining />}
      {members.length > shown.length && <span className="k-group-more">+{members.length - shown.length}</span>}
    </span>
  );
}

/** What a closed folder shows: a tile per service, and one for its notes. They pop in one after the other, as the cards arrive. */
export function Tiles({ members, notes }: { members: Member[]; notes: number }) {
  const max = useSetting("ui.canvas.group.max_tiles");
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const shown = members.length > max ? urgent(members).slice(0, max - 1) : members;
  const more = members.length - shown.length;
  const tile = (key: string, title: string, i: number, children: ReactNode) => (
    <motion.span key={key} className="k-group-tile" title={title} initial={reduce ? false : { opacity: 0, scale: 0.5 }} animate={{ opacity: 1, scale: 1 }} transition={{ ...spring, delay: reduce ? 0 : i * 0.03 }}>
      {children}
    </motion.span>
  );
  return (
    <div className="k-group-tiles" aria-hidden>
      {shown.map((m, i) =>
        tile(
          m.id,
          m.name,
          i,
          <>
            <NodeIcon icon={m.icon} name={m.name} size={22} />
            <i data-tone={m.tone} />
          </>,
        ),
      )}
      {more > 0 && tile("more", `${more} more`, shown.length, <span className="k-group-more">+{more}</span>)}
      {notes > 0 && tile("notes", notes === 1 ? "1 note" : `${notes} notes`, shown.length + 1, <StickyNote size={20} strokeWidth={1.8} className="text-fg-muted" />)}
    </div>
  );
}

const rgbOf = (hex: string) => [1, 3, 5].map((i) => Number.parseInt(hex.slice(i, i + 2), 16)) as [number, number, number];
/** How far a colour laid over the canvas at this opacity is from the canvas, to the eye (OKLab). */
function lift(hex: string, canvas: string, alpha: number): number {
  const c = rgbOf(hex);
  const under = rgbOf(canvas);
  const a = oklab(...under);
  const b = oklab(...(c.map((v, i) => under[i]! + (v - under[i]!) * alpha) as [number, number, number]));
  return Math.hypot(a[0] - b[0], a[1] - b[1], a[2] - b[2]);
}

/**
 * The opacity at which a group's colour looks as strong as the palette's colours do on average at
 * `strength`: the same number would be far more of orange than of violet on a dark canvas.
 */
export function evenFill(hex: string, canvas: string, strength: number, palette: string[]): number {
  if (!palette.length || !strength) return strength;
  const want = palette.reduce((n, c) => n + lift(c, canvas, strength), 0) / palette.length;
  let lo = 0;
  let hi = 1;
  for (let i = 0; i < 12; i++) {
    const mid = (lo + hi) / 2;
    if (lift(hex, canvas, mid) < want) lo = mid;
    else hi = mid;
  }
  // A colour close to the canvas's own would have to cover it: twice the strength is the most.
  return Math.min(hi, strength * 2, 1);
}

interface FolderProps {
  store: CanvasStore;
  w: MotionValue<number>;
  h: MotionValue<number>;
  /** Room around the cards, and how high the tab stands on top of it. */
  pad: number;
  strip: number;
  /** Holds tiles, not cards: the body's corners follow these. */
  folded: boolean;
}

/** The shape behind everything, redrawn without React when the box, the name or the zoom changes. */
export function Folder({ store, w, h, pad, strip, folded }: FolderProps) {
  const path = useRef<SVGPathElement>(null);
  const roundness = useSetting("ui.layout.radius");
  const grow = useSetting("ui.canvas.group.title_grow");
  useLayoutEffect(() => {
    const el = path.current!;
    const box = el.closest<HTMLElement>(".k-group")!;
    const t = box.querySelector<HTMLElement>(".k-group-head")!; // a ref of it is not set yet: it comes after this
    let c: Corners = { tab: 0, bend: 0, body: 0 };
    let last = "";
    let scaled = 0;
    const draw = () => {
      const width = t.offsetWidth || 1; // its own size, before the scale below
      // Zoomed out the tab keeps its size on screen, as far as it is allowed to and has room on the folder.
      const scale = Math.max(1, Math.min(1 / store.vp.zoom, grow, (w.get() - c.body - c.bend) / width));
      if (scale !== scaled) t.style.scale = String((scaled = scale));
      const d = folderPath({ w: w.get(), h: h.get(), strip, tab: width * scale, up: strip * (scale - 1), c });
      if (d !== last) el.setAttribute("d", (last = d));
    };
    const measure = () => {
      const card = Number.parseFloat(getComputedStyle(box).borderTopLeftRadius) || 0;
      c = corners(card, folded ? card * FOLDER.tile : card, pad, strip);
      box.style.setProperty("--k-group-body", `${c.body}px`);
      box.style.setProperty("--k-group-rest", `${c.body + c.bend}px`);
      draw();
    };
    measure();
    const late = requestAnimationFrame(measure); // the roundness setting reaches the CSS after this effect
    const size = new ResizeObserver(draw);
    size.observe(t);
    let zoom = store.vp.zoom;
    const offs = [
      w.on("change", draw),
      h.on("change", draw),
      store.on("vp", () => {
        if (zoom === store.vp.zoom || (zoom >= 1 && store.vp.zoom >= 1)) return void (zoom = store.vp.zoom);
        zoom = store.vp.zoom;
        draw();
      }),
    ];
    return () => {
      cancelAnimationFrame(late);
      size.disconnect();
      offs.forEach((off) => off());
    };
  }, [store, w, h, pad, strip, folded, roundness, grow]);
  return (
    <svg className="k-folder" aria-hidden>
      <path ref={path} />
    </svg>
  );
}

/** Opens and closes the folder. */
export function FoldButton({ folded, title, onFold, children }: { folded: boolean; title: string; onFold(): void; children?: ReactNode }) {
  return (
    <button type="button" className="k-group-fold" data-folded={folded || undefined} aria-expanded={!folded} aria-label={`${folded ? "Open" : "Close"} group ${title}`} onClick={onFold}>
      {children ?? <ChevronDown size={14} strokeWidth={2.2} aria-hidden />}
    </button>
  );
}

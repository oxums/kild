// The network as a picture, for a handful of machines: a tile for each, a line
// between every two, and on each line a label with how they talk. Sideways the
// places are shares of the width and downwards they are pixels, so nothing is
// measured and nothing moves when the data arrives. Lines are drawing only: the
// labels are the buttons, in a list a screen reader can walk.
import { Cable, CircleHelp, Route, Server, TriangleAlert, X } from "lucide-react";
import { AnimatePresence, motion, type Transition } from "motion/react";
import { useState, type PointerEvent } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { useContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { SpinnerClassic } from "@/ui/spinners";
import { toneText } from "@/ui/status";
import { Tip, Truncated } from "@/ui/tooltip";
import type { MeshOverview, MeshPath, Node } from "./api";
import { describe, WAYS } from "./logic";
import { pathMenu } from "./menus";
import { between, latencyText, lines, MIN_W, pathLabel, picture, TILE, titleOf, type PathState, type Spot } from "./mesh-logic";
import * as ops from "./ops";
import { StateDot } from "./parts";

/** How a line looks, and a short piece of it. Each state has a shape of its own: colour never says it alone. */
const LINE: Record<PathState, { className: string; dash?: string; short?: string }> = {
  direct: { className: "text-fg-muted" },
  carried: { className: "text-fg-muted", dash: "12 6 0.1 6", short: "6 4.5 0.1 4.5" },
  relayed: { className: "text-fg-muted", dash: "7 6", short: "4 5" },
  down: { className: "text-crashed" },
  starting: { className: "text-building", dash: "0.1 6" },
  unknown: { className: "text-fg-subtle", dash: "0.1 6" },
};
/** The hole in a line that is down, to each side of its label, as a share of the line. */
const HOLE = 0.14;
const partsOf = (state: PathState, t: number): [number, number][] => (state === "down" ? [[0, t - HOLE], [t + HOLE, 1]] : [[0, 1]]);

/** A short piece of such a line, for rows and the sheet. */
export function LineMark({ state }: { state: PathState }) {
  const look = LINE[state];
  return (
    <svg aria-hidden width={24} height={8} viewBox="0 0 24 8" className={cn("shrink-0", look.className)}>
      {partsOf(state, 0.5).map(([s, e]) => (
        <line key={s} x1={1 + s * 22} x2={1 + e * 22} y1={4} y2={4} stroke="currentColor" strokeWidth={2} strokeLinecap="round" strokeDasharray={look.short ?? look.dash} />
      ))}
    </svg>
  );
}

const mouse = (f: () => void) => (e: PointerEvent) => void (e.pointerType === "mouse" && f());

export function MeshPicture({ nodes, o, now, entriesOf, onOpen }: { nodes: Node[]; o?: MeshOverview; now: number; entriesOf(n: Node): MenuEntry[]; onOpen(n: Node): void }) {
  const p = picture(nodes.length);
  const drawn = lines(nodes, o?.paths ?? []);
  /** The path under the pointer, or the machine whose lines stand out. */
  const [hot, setHot] = useState("");
  const aside = (x: MeshPath) => nodes.some((n) => n.id === hot) && x.a !== hot && x.b !== hot;
  const bouncy = useSpring("bouncy");
  const reduce = useReduce();
  const move: Transition = reduce ? { duration: 0 } : bouncy;
  return (
    <div className="overflow-x-auto overflow-y-hidden">
      {/* Tiles and labels are items as wide as this, moved sideways: what sticks out of them is empty and must not scroll. */}
      <div className="relative overflow-x-clip" style={{ height: p.h, minWidth: MIN_W }}>
        <svg aria-hidden className="absolute inset-0 size-full" viewBox={`0 0 1000 ${p.h}`} preserveAspectRatio="none">
          <AnimatePresence initial={false}>
            {drawn.map(({ p: x, a, b }) => (
              <Line key={x.id} p={x} o={o!} from={p.at[a]!} to={p.at[b]!} t={p.label(a, b)} move={move} hot={hot === x.id} aside={aside(x)} onHot={setHot} />
            ))}
          </AnimatePresence>
        </svg>
        <ul aria-label="Machines">
          <AnimatePresence initial={false}>
            {nodes.map((n, i) => (
              <Tile key={n.id} n={n} at={p.at[i]!} now={now} move={move} problem={o?.members.find((m) => m.id === n.id)?.problem} entries={entriesOf(n)} onOpen={() => onOpen(n)} onHot={setHot} />
            ))}
          </AnimatePresence>
        </ul>
        <ul aria-label="Paths" aria-busy={!o}>
          <AnimatePresence initial={false}>
            {drawn.map(({ p: x, a, b }) => (
              <Label key={x.id} p={x} o={o!} at={between(p.at[a]!, p.at[b]!, p.label(a, b))} move={move} hot={hot === x.id} aside={aside(x)} onHot={setHot} />
            ))}
          </AnimatePresence>
        </ul>
      </div>
    </div>
  );
}

interface OnPath {
  p: MeshPath;
  o: MeshOverview;
  move: Transition;
  hot: boolean;
  /** Another machine's lines stand out now. */
  aside: boolean;
  onHot(id: string): void;
}

function Line({ p, o, from, to, t, move, hot, aside, onHot }: OnPath & { from: Spot; to: Spot; t: number }) {
  const gentle = useSpring("gentle");
  const snappy = useSpring("snappy");
  const menu = useContextMenu(() => pathMenu(p, o));
  const look = LINE[p.state];
  const ends = (s: number, e: number) => {
    const [a, b] = [between(from, to, s), between(from, to, e)];
    return { x1: a.x * 1000, y1: a.y, x2: b.x * 1000, y2: b.y };
  };
  return (
    <motion.g initial={{ opacity: 0 }} animate={{ opacity: aside ? 0.25 : 1 }} exit={{ opacity: 0 }} transition={gentle}>
      <AnimatePresence initial={false}>
        <motion.g key={p.state} initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }} transition={snappy}>
          <g className={cn("transition-colors duration-[calc(160ms*var(--k-dur,1))]", look.className, hot && ops.works(p) && "text-fg")}>
            {partsOf(p.state, t).map(([s, e], i) => (
              <motion.line key={i} initial={false} animate={ends(s, e)} transition={move} vectorEffect="non-scaling-stroke" stroke="currentColor" strokeWidth={2} strokeLinecap="round" strokeDasharray={look.dash} />
            ))}
          </g>
        </motion.g>
      </AnimatePresence>
      {/* oxlint-disable-next-line jsx-a11y/click-events-have-key-events, jsx-a11y/no-static-element-interactions -- a wider target for the pointer only: the label on this line is the button */}
      <line
        {...ends(0, 1)}
        vectorEffect="non-scaling-stroke"
        stroke="transparent"
        strokeWidth={20}
        pointerEvents="stroke"
        className="cursor-pointer"
        onClick={() => ops.openPath(p.id)}
        onContextMenu={menu}
        onPointerEnter={mouse(() => onHot(p.id))}
        onPointerLeave={() => onHot("")}
      />
    </motion.g>
  );
}

/** Its place, by transform only: x is a share of the full-width item, y is pixels. */
const spot = (s: Spot) => ({ x: `${s.x * 100}%`, y: s.y });
const PLACE = "pointer-events-none absolute inset-x-0 top-0 h-0";

function Tile({ n, at, now, move, problem, entries, onOpen, onHot }: { n: Node; at: Spot; now: number; move: Transition; problem?: string; entries: MenuEntry[]; onOpen(): void; onHot(id: string): void }) {
  const spring = useSpring("bouncy");
  const menu = useContextMenu(() => entries);
  const s = describe(n, now);
  const name = titleOf(n.id, n.name);
  return (
    <motion.li initial={{ opacity: 0, ...spot(at) }} animate={{ opacity: 1, ...spot(at) }} exit={{ opacity: 0 }} transition={{ ...move, opacity: spring }} className={PLACE}>
      <button
        type="button"
        aria-label={`${name}: ${s.word}${problem ? ". It takes no part in this network" : ""}`}
        onClick={onOpen}
        onContextMenu={menu}
        onPointerEnter={mouse(() => onHot(n.id))}
        onPointerLeave={() => onHot("")}
        style={{ width: TILE.w, height: TILE.h }}
        className="pointer-events-auto absolute flex -translate-x-1/2 -translate-y-1/2 items-center gap-2 rounded-lg bg-surface-2 px-3 text-left shadow-[0_0_0_1px_var(--color-line)] outline-none transition-[background-color,box-shadow,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out hover:bg-surface-3 hover:shadow-[0_0_0_1px_var(--color-line-strong)] active:scale-[0.97] k-ring"
      >
        <Server size={14} aria-hidden className="shrink-0 text-fg-muted" />
        <span className="flex min-w-0 flex-1 flex-col">
          <Truncated className="text-[13px] leading-4 font-medium text-fg">{name}</Truncated>
          <span className={cn("tabular flex min-w-0 items-center gap-1 text-2xs leading-4", toneText[s.tone])}>
            <StateDot tone={s.tone} />
            <span className="truncate">{n.state === "unreachable" ? "Unreachable" : s.word}</span>
          </span>
        </span>
        {problem && <TriangleAlert size={13} aria-hidden className="shrink-0 text-warning" />}
      </button>
    </motion.li>
  );
}

function Label({ p, o, at, move, hot, aside, onHot }: OnPath & { at: Spot }) {
  const gentle = useSpring("gentle");
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const menu = useContextMenu(() => pathMenu(p, o));
  const small = { opacity: 0, scale: reduce ? 1 : 0.8 };
  return (
    <motion.li initial={{ opacity: 0, ...spot(at) }} animate={{ opacity: aside ? 0.25 : 1, ...spot(at) }} exit={{ opacity: 0 }} transition={{ ...move, opacity: gentle }} className={PLACE}>
      <Tip content={pathLabel(p)}>
        <button
          type="button"
          aria-label={pathLabel(p)}
          onClick={() => ops.openPath(p.id)}
          onContextMenu={menu}
          onPointerEnter={mouse(() => onHot(p.id))}
          onPointerLeave={() => onHot("")}
          className={cn(
            "pointer-events-auto absolute grid h-6 w-16 -translate-x-1/2 -translate-y-1/2 place-items-center rounded-full bg-surface text-2xs font-medium shadow-[0_0_0_1px_var(--color-line)] outline-none transition-[box-shadow,color,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out active:scale-[0.96] k-ring",
            p.state === "down" ? "text-crashed" : "text-fg-muted",
            hot && "shadow-[0_0_0_1px_var(--color-line-strong)]",
            hot && p.state !== "down" && "text-fg",
          )}
        >
          <AnimatePresence initial={false} mode="popLayout">
            <motion.span key={p.state} initial={small} animate={{ opacity: 1, scale: 1 }} exit={small} transition={spring} className="tabular flex items-center gap-1 whitespace-nowrap">
              <LabelText p={p} />
            </motion.span>
          </AnimatePresence>
        </button>
      </Tip>
    </motion.li>
  );
}

function LabelText({ p }: { p: MeshPath }) {
  const ms = latencyText(p.latencyMs);
  switch (p.state) {
    case "direct":
      return ms || "Direct";
    case "carried":
      return (
        <>
          <Cable size={11} aria-hidden />
          {ms || (p.via && WAYS[p.via].title)}
        </>
      );
    case "relayed":
      return (
        <>
          <Route size={11} aria-hidden />
          {ms || "Relay"}
        </>
      );
    case "down":
      return (
        <>
          <X size={11} strokeWidth={2.6} aria-hidden />
          Down
        </>
      );
    case "starting":
      return <SpinnerClassic size={12} />;
    case "unknown":
      return <CircleHelp size={13} aria-hidden />;
  }
}

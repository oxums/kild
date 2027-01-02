// Every wire in one SVG under the cards. Wires are derived (D42): from
// variable references and observed traffic, never drawn by hand. React renders
// each wire's elements once; the shared rope loop (wires.ts) writes paths and
// gradients per physics frame, and each wire re-pins its ends only when one of
// its two cards moves (store channels pos:<id>). A wire that appears after the
// first draw drops in and swings into place; one that goes away (its traffic
// expired, its reference was removed) is kept until it has faded out. Hover
// uses an invisible wide stroke whose width is kept constant on screen
// (ui.canvas.wire.hit_width), set once the zoom settles rather than per frame.
import { animate } from "motion/react";
import { useLayoutEffect, useRef, useState, type RefObject } from "react";
import type { WireRef } from "@/api/types";
import { springOf, useReduce } from "@/lib/motion";
import { getSetting, useSetting } from "@/settings/store";
import { openContextMenu } from "@/ui/context-menu";
import { useCanvasEnv, useResourceColor } from "./ctx";
import type { CanvasStore } from "./engine/store";
import { wireMenu } from "./menus";
import { ropePath } from "./rope";
import { addBody, anchors, createBody, hoverEnd, hoverMove, hoverStart, nudgeBody, removeBody, setEnds, type WireBody } from "./wires";
import { dropShown, nextShown, type Shown } from "./wireset";

export interface WireSpec {
  key: string;
  /** Holds the reference (or the first end, for a traffic-only wire). */
  source: string;
  target: string;
  wire: WireRef;
}

const tinted = (c: string, tint: number) => `color-mix(in oklab, ${c} ${Math.round(tint * 100)}%, var(--color-surface-3))`;

/** A rope body registered with the shared loop while mounted; renders into the given path/gradient. */
function useBody(paths: RefObject<(SVGPathElement | null)[]>, grad: RefObject<SVGLinearGradientElement | null>) {
  const ref = useRef<WireBody | null>(null);
  useLayoutEffect(() => {
    const body = createBody();
    body.render = () => {
      const r = body.rope;
      const d = ropePath(r.x, r.y, r.n);
      for (const p of paths.current) p?.setAttribute("d", d);
      const g = grad.current;
      if (g) {
        g.setAttribute("x1", String(body.ax));
        g.setAttribute("y1", String(body.ay));
        g.setAttribute("x2", String(body.bx));
        g.setAttribute("y2", String(body.by));
      }
    };
    ref.current = body;
    addBody(body);
    return () => {
      removeBody(body);
      ref.current = null;
    };
  }, [paths, grad]);
  return ref;
}

function Wire({ store, spec, fresh, leaving, hidden, onGone }: { store: CanvasStore; spec: WireSpec; fresh: boolean; leaving: boolean; hidden: boolean; onGone(key: string): void }) {
  const { source, target, wire } = spec;
  const envId = useCanvasEnv();
  const colA = useResourceColor(envId, source);
  const colB = useResourceColor(envId, target);
  const width = useSetting("ui.canvas.wire.width");
  const tint = useSetting("ui.canvas.wire.tint");
  const reduce = useReduce();
  const group = useRef<SVGGElement>(null);
  const paths = useRef<(SVGPathElement | null)[]>([]);
  const grad = useRef<SVGLinearGradientElement>(null);
  const body = useBody(paths, grad);
  const gid = `kw-${spec.key.replace("|", "-")}`;
  // The context menu reads the latest wire (its references change while the canvas is open).
  const latest = useRef(wire);
  const goneRef = useRef(onGone);
  useLayoutEffect(() => {
    latest.current = wire;
    goneRef.current = onGone;
  });

  useLayoutEffect(() => {
    const update = () => {
      const a = store.cardRect(source);
      const b = store.cardRect(target);
      if (!a || !b || !body.current) return;
      const e = anchors(a, b);
      // A new wire is laid straight with a downward kick and swings into place (the rope physics).
      setEnds(body.current, e.ax, e.ay, e.bx, e.by, fresh);
    };
    update();
    const offA = store.on(`pos:${source}`, update);
    const offB = store.on(`pos:${target}`, update);
    return () => {
      offA();
      offB();
    };
    // fresh only matters for the first placement
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies
  }, [store, source, target, body]);

  // Arriving: fade in alongside the drop.
  useLayoutEffect(() => {
    if (!fresh || !group.current) return;
    group.current.style.opacity = "0";
    void animate(group.current, { opacity: 1 }, springOf("gentle", reduce));
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- once, on mount
  }, []);

  // Leaving: the rope goes slack with a small drop while it fades, then unmounts.
  useLayoutEffect(() => {
    if (!leaving || !group.current) return;
    if (hidden) return goneRef.current(spec.key); // its card went into a group that closed: nothing is left to hang from
    if (body.current && !reduce) nudgeBody(body.current, getSetting("ui.canvas.wire.snap_kick") * 0.6);
    const fade = reduce ? 0.15 : getSetting("ui.canvas.wire.fade") / 1000 / getSetting("ui.motion.speed");
    const a = animate(group.current, { opacity: 0 }, { duration: fade, ease: "easeIn" });
    void a.then(() => goneRef.current(spec.key));
    return () => a.stop();
  }, [leaving, hidden, reduce, body, spec.key]);

  const world = (e: React.PointerEvent) => store.toWorld(e.clientX, e.clientY);
  const traffic = wire.sources.includes("traffic");
  const vars = wire.sources.includes("vars");

  return (
    <g ref={group} className="k-wire" data-traffic-only={(traffic && !vars) || undefined} style={leaving ? { pointerEvents: "none" } : undefined}>
      <defs>
        <linearGradient id={gid} ref={grad} gradientUnits="userSpaceOnUse">
          <stop offset="0" style={{ stopColor: tinted(colA, tint) }} />
          <stop offset="1" style={{ stopColor: tinted(colB, tint) }} />
        </linearGradient>
      </defs>
      <path ref={(el) => void (paths.current[0] = el)} className="k-wire-line" fill="none" stroke={`url(#${gid})`} strokeWidth={width} strokeLinecap="round" />
      <path
        ref={(el) => void (paths.current[1] = el)}
        className="k-wire-hit"
        fill="none"
        stroke="transparent"
        strokeLinecap="round"
        onPointerEnter={(e) => {
          if (e.buttons || !body.current || leaving) return;
          const p = world(e);
          hoverStart(body.current, source, target, p.x, p.y);
        }}
        onPointerMove={(e) => {
          const p = world(e);
          hoverMove(p.x, p.y);
        }}
        onPointerLeave={hoverEnd}
        onPointerDown={(e) => {
          hoverEnd();
          // Wires lie over the groups: the arrow on a tab under one still works.
          const fold = e.button === 0 && document.elementsFromPoint(e.clientX, e.clientY).find((x) => x.classList.contains("k-group-fold"));
          if (!fold) return;
          e.stopPropagation();
          (fold as HTMLElement).click();
        }}
        onContextMenu={(e) => {
          e.stopPropagation();
          openContextMenu(e, wireMenu(source, target, latest.current));
        }}
      />
    </g>
  );
}

/** `closed`: what is hidden in closed groups. */
export function WireLayer({ store, wires, closed }: { store: CanvasStore; wires: WireSpec[]; closed: ReadonlyMap<string, string> }) {
  const svg = useRef<SVGSVGElement>(null);
  const hit = useSetting("ui.canvas.wire.hit_width");
  // Wires that just left stay (fading) until their animation ends; new ones are marked fresh.
  const [shown, setShown] = useState<Shown<WireSpec>[]>(() => nextShown([], wires, true));
  const [seen, setSeen] = useState(wires);
  if (seen !== wires) {
    setSeen(wires);
    setShown((s) => nextShown(s, wires, false));
  }
  const gone = (key: string) => setShown((s) => dropShown(s, key));

  useLayoutEffect(() => {
    let t: ReturnType<typeof setTimeout> | undefined;
    const apply = () => svg.current?.style.setProperty("--k-hit", `${getSetting("ui.canvas.wire.hit_width") / store.vp.zoom}px`);
    apply();
    const off = store.on("vp", () => {
      clearTimeout(t);
      t = setTimeout(apply, 120);
    });
    return () => {
      off();
      clearTimeout(t);
    };
  }, [store, hit]);

  return (
    <svg ref={svg} className="k-wires" aria-hidden>
      {shown.map((s) => (
        <Wire key={s.item.key} store={store} spec={s.item} fresh={s.fresh} leaving={s.leaving} hidden={closed.has(s.item.source) || closed.has(s.item.target)} onGone={gone} />
      ))}
    </svg>
  );
}

// Live previews on the Settings screen: the three springs bouncing, and the
// metric and state colours as they appear in the app.
import { Play } from "lucide-react";
import { motion } from "motion/react";
import { useEffect, useRef, useState } from "react";
import { useSpring, type SpringName } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";

/** Three balls on the three springs; they play whenever a motion setting changes, or on Play. */
export function MotionPreview() {
  const [side, setSide] = useState(false);
  const lane = useRef<HTMLDivElement>(null);
  const [w, setW] = useState(0);
  const keys = [
    useSetting("ui.motion.speed"),
    useSetting("ui.motion.reduce"),
    useSetting("ui.motion.snappy.duration"),
    useSetting("ui.motion.snappy.bounce"),
    useSetting("ui.motion.bouncy.duration"),
    useSetting("ui.motion.bouncy.bounce"),
    useSetting("ui.motion.gentle.duration"),
    useSetting("ui.motion.gentle.bounce"),
  ].join();
  const first = useRef(true);
  useEffect(() => {
    if (first.current) {
      first.current = false;
      return;
    }
    const t = setTimeout(() => setSide((s) => !s), 120); // after the slider settles a moment
    return () => clearTimeout(t);
  }, [keys]);
  useEffect(() => {
    const el = lane.current;
    if (!el) return;
    const ro = new ResizeObserver(() => setW(el.clientWidth));
    ro.observe(el);
    return () => ro.disconnect();
  }, []);
  return (
    <div className="flex items-center gap-4 px-4 py-3">
      <div ref={lane} className="flex flex-1 flex-col gap-1.5">
        {(["snappy", "bouncy", "gentle"] as const).map((n) => (
          <SpringLaneSized key={n} name={n} side={side} width={w} />
        ))}
      </div>
      <Button size="sm" variant="outline" icon={Play} onClick={() => setSide((s) => !s)}>
        Play
      </Button>
    </div>
  );
}

function SpringLaneSized({ name, side, width }: { name: SpringName; side: boolean; width: number }) {
  const t = useSpring(name);
  const travel = Math.max(0, width - 56 - 12 - 20);
  return (
    <div className="flex items-center gap-3">
      <span className="w-14 shrink-0 text-2xs text-fg-subtle capitalize">{name}</span>
      <div className="relative h-5 flex-1 rounded-full bg-surface-2 shadow-[inset_0_0_0_1px_var(--color-line)]">
        <motion.span
          className="absolute top-0.5 left-0.5 size-4 rounded-full bg-fg shadow-[0_1px_3px_color-mix(in_oklab,var(--color-shadow)_50%,transparent)]"
          initial={false}
          animate={{ x: side ? travel : 0 }}
          transition={t}
        />
      </div>
    </div>
  );
}

const lines = [
  { label: "In", v: "--color-net-in", d: "M0 14 C 8 14, 10 6, 18 8 S 30 15, 38 9 S 52 3, 60 5" },
  { label: "Out", v: "--color-net-out", d: "M0 10 C 8 4, 14 12, 22 9 S 34 4, 42 10 S 54 13, 60 8" },
  { label: "RAM", v: "--color-ram", d: "M0 12 C 6 12, 10 5, 16 9 S 26 14, 32 6 S 48 10, 60 4" },
  { label: "CPU", v: "--color-cpu", d: "M0 15 C 10 15, 14 9, 22 11 S 36 2, 44 7 S 56 12, 60 10" },
];
const states = [
  { label: "Live", v: "--color-live" },
  { label: "Building", v: "--color-building" },
  { label: "Crashed", v: "--color-crashed" },
  { label: "Old", v: "--color-old" },
  { label: "Staged", v: "--color-staged" },
];

/** The colours as they appear: sparklines and state chips, updated live. */
export function ColorPreview() {
  return (
    <div className="flex flex-wrap items-center gap-x-6 gap-y-3 px-4 py-3">
      <div className="flex items-center gap-3">
        {lines.map((l) => (
          <span key={l.label} className="flex flex-col items-center gap-1">
            <svg width="60" height="18" viewBox="0 0 60 18" aria-hidden>
              <path d={l.d} fill="none" stroke={`var(${l.v})`} strokeWidth="1.6" strokeLinecap="round" className="transition-[stroke] duration-300" />
            </svg>
            <span className="text-[10px] text-fg-subtle">{l.label}</span>
          </span>
        ))}
      </div>
      <div className="flex flex-wrap gap-1.5">
        {states.map((s) => (
          <span
            key={s.label}
            className="inline-flex h-6 items-center gap-1.5 rounded-full px-2 text-[11px] transition-colors duration-300"
            style={{ color: `var(${s.v})`, background: `color-mix(in oklab, var(${s.v}) 14%, transparent)`, boxShadow: `inset 0 0 0 1.5px color-mix(in oklab, var(${s.v}) 60%, transparent)` }}
          >
            <span className="size-1.5 rounded-full bg-current" />
            {s.label}
          </span>
        ))}
      </div>
    </div>
  );
}

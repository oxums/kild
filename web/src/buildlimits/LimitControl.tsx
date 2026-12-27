// The control of builder.limits.* (widget "build-limit"): a slider over the
// sizes machines come in, with "No limit" at its far end where more is, and a
// field for any other value. A slider alone is hard to set exactly, so both are
// there (nngroup.com/articles/gui-slider-controls, baymard.com/blog/slider-interfaces).
// The line below always has its place: it says how much the machine has, and
// turns into a warning when the value is more than that.
import { AnimatePresence, motion } from "motion/react";
import { useMemo, useRef, useState } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import type { SettingDef } from "@/settings/types";
import { Input } from "@/ui/input";
import { Slider } from "@/ui/slider";
import { useBuildLimits } from "./api";
import { amount, chainOf, kindOf, parseAmount, stopOf, stops } from "./logic";

export function LimitControl({ def, value, onChange, id, scope }: { def: SettingDef; value: number; onChange: (v: number, o?: { debounce?: boolean }) => void; id: string; scope?: string }) {
  const kind = kindOf(def.key);
  const q = useBuildLimits(chainOf(scope));
  const machine = q.data?.[kind].machine;
  const list = useMemo(() => stops(kind, machine), [kind, machine]);
  const spring = useSpring("bouncy");
  const [text, setText] = useState<string | null>(null);
  const cancelled = useRef(false);
  const none = def.zero ?? "No limit";
  const say = (v: number) => (v === 0 ? none : amount(kind, v));
  const over = !!machine && value > machine;
  const note = over ? `More than this machine has (${amount(kind, machine)})` : machine ? `This machine has ${amount(kind, machine)}` : "";
  const commit = (t: string) => {
    setText(null);
    const n = parseAmount(kind, t);
    if (n !== undefined && n !== value) onChange(def.max === undefined ? n : Math.min(n, def.max));
  };
  const step = (dir: 1 | -1) => {
    const next = list[Math.max(0, Math.min(list.length - 1, stopOf(list, value) + dir))]!;
    setText(null);
    if (next !== value) onChange(next, { debounce: true });
  };
  return (
    <div className="relative w-full">
      <div className="flex items-center gap-3">
        <Slider
          aria-label={def.title}
          className="flex-1 [&>span:last-child]:hidden"
          value={stopOf(list, value)}
          min={0}
          max={list.length - 1}
          step={1}
          valueText={(i) => say(list[i] ?? value)}
          onChange={(i) => list[i] !== undefined && list[i] !== value && onChange(list[i], { debounce: true })}
        />
        <Input
          id={id}
          spellCheck={false}
          autoComplete="off"
          aria-label={def.title}
          aria-describedby={`${id}-note`}
          placeholder={kind === "cpu" ? "e.g. 2" : "e.g. 4 GB"}
          className={cn("h-7 w-32 text-right text-xs tabular", value === 0 && text === null ? "text-fg-muted" : "font-mono")}
          value={text ?? say(value)}
          onFocus={(e) => e.currentTarget.select()}
          onChange={(e) => setText(e.target.value)}
          onBlur={(e) => {
            if (cancelled.current) cancelled.current = false;
            else if (text !== null) commit(e.target.value);
          }}
          onKeyDown={(e) => {
            if (e.key === "Enter") commit(e.currentTarget.value);
            else if (e.key === "ArrowUp" || e.key === "ArrowDown") {
              e.preventDefault();
              step(e.key === "ArrowUp" ? 1 : -1);
            } else if (e.key === "Escape") {
              cancelled.current = true;
              setText(null);
              e.currentTarget.blur();
            }
          }}
        />
      </div>
      {/* Hangs below, so that the slider stays in line with where its value comes from. */}
      <p id={`${id}-note`} aria-live="polite" className="absolute inset-x-0 top-full mt-1 h-4 overflow-hidden text-right text-2xs">
        <AnimatePresence initial={false} mode="popLayout">
          {note && (
            <motion.span
              key={over ? "over" : "has"}
              initial={{ opacity: 0, y: 6 }}
              animate={{ opacity: 1, y: 0 }}
              exit={{ opacity: 0, y: -6 }}
              transition={spring}
              className={cn("inline-block", over ? "text-warning" : "text-fg-subtle")}
            >
              {note}
            </motion.span>
          )}
        </AnimatePresence>
      </p>
    </div>
  );
}

import type { ReactNode } from "react";
import { cn } from "@/lib/cn";
import type { Span } from "./colorize";

/**
 * The line with its tints as wrapper spans and the search marks nested inside
 * them, so a match never splits a tinted pill. Tints and ranges are sorted and
 * non-overlapping, so one pass over each suffices.
 */
export function Highlighted({ text, tints, ranges, current }: { text: string; tints: Span[]; ranges: [number, number][]; current: number }) {
  return <>{ranges.length || tints.length ? pieces(text, tints, ranges, current) : text}</>;
}

function pieces(text: string, tints: Span[], ranges: [number, number][], current: number): ReactNode[] {
  let r = 0;
  const marked = (s: number, e: number): ReactNode[] => {
    const parts: ReactNode[] = [];
    while (r < ranges.length && ranges[r]![1] <= s) r++;
    let at = s;
    for (let i = r; i < ranges.length && ranges[i]![0] < e; i++) {
      const ms = Math.max(ranges[i]![0], s);
      const me = Math.min(ranges[i]![1], e);
      if (ms > at) parts.push(text.slice(at, ms));
      parts.push(
        <mark key={ms} className={cn("rounded-[2px] text-fg", i === current ? "bg-[color-mix(in_oklab,var(--color-warning)_70%,transparent)] text-bg" : "bg-[color-mix(in_oklab,var(--color-warning)_28%,transparent)]")}>
          {text.slice(ms, me)}
        </mark>,
      );
      at = me;
    }
    if (at < e) parts.push(text.slice(at, e));
    return parts;
  };
  const out: ReactNode[] = [];
  let at = 0;
  for (const [s, e, cls] of tints) {
    if (s > at) out.push(...marked(at, s));
    out.push(
      <span key={`t${s}`} className={cls}>
        {marked(s, e)}
      </span>,
    );
    at = e;
  }
  if (at < text.length) out.push(...marked(at, text.length));
  return out;
}

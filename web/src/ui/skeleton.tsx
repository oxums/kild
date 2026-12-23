import type { CSSProperties } from "react";
import { cn } from "@/lib/cn";

/** Shimmering placeholder. Size it to the content it stands in for (same line-height) so nothing shifts. */
export function Skeleton({ className, style }: { className?: string; style?: CSSProperties }) {
  return <span aria-hidden style={style} className={cn("k-skeleton block rounded-xs", className)} />;
}

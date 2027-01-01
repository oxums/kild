import type { CSSProperties } from "react";
import { cn } from "@/lib/cn";

/** Shimmering placeholder. Size it to the content it stands in for (same line-height) so nothing shifts. fixed: what comes has exactly its size, so nothing has to wait for it (inOrder). */
export function Skeleton({ className, style, fixed }: { className?: string; style?: CSSProperties; fixed?: boolean }) {
  return <span aria-hidden data-k-fixed={fixed || undefined} style={style} className={cn("k-skeleton block rounded-xs", className)} />;
}

/** For what shows nothing while it loads: what follows it waits all the same (inOrder). */
export const Hold = () => <span hidden data-k-hold />;

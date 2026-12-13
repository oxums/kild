import { cn } from "@/lib/cn";

/** Shimmering placeholder. Size it to the content it stands in for (same line-height) so nothing shifts. */
export function Skeleton({ className }: { className?: string }) {
  return <span aria-hidden className={cn("k-skeleton block rounded-xs", className)} />;
}

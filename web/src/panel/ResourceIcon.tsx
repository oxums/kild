// A stored Icon ({kind, value}) at a fixed square size. One renderer for the
// whole app: canvas/NodeIcon (brand tiles for svgl, lazy Lucide, emoji, upload).
import type { Icon } from "@/api/types";
import { NodeIcon } from "@/canvas/NodeIcon";

/** `name` gives the fallback letter when there is no icon. */
export function ResourceIcon({ icon, size = 16, className, name }: { icon?: Icon; size?: number; className?: string; name?: string }) {
  return <NodeIcon icon={icon} name={name ?? icon?.value ?? "•"} size={size} className={className} />;
}

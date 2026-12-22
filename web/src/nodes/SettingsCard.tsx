// The Nodes entry on the Settings screen: the way into Settings, Nodes. The
// cluster.* settings list under it.
import { Link } from "@tanstack/react-router";
import { ChevronRight } from "lucide-react";
import { buttonVariants } from "@/ui/button";

export function NodesSettingsCard() {
  return (
    <div className="flex items-center gap-3 px-4 py-3">
      <span className="text-xs text-pretty text-fg-subtle">The machines of this Kild: add one with a single command, see its load and what runs there, move work away, remove it.</span>
      <span className="flex-1" />
      <Link to="/settings/nodes" className={buttonVariants({ size: "sm" })}>
        Open <ChevronRight size={14} />
      </Link>
    </div>
  );
}

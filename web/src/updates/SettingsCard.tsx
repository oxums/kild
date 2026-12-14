// The App updates entry on the Settings screen: the way into Settings › App
// updates. The ui.updates.* settings list under it.
import { Link } from "@tanstack/react-router";
import { ChevronRight } from "lucide-react";
import { buttonVariants } from "@/ui/button";

export function UpdatesSettingsCard() {
  return (
    <div className="flex items-center gap-3 px-4 py-3">
      <span className="text-xs text-pretty text-fg-subtle">New versions of deployed images and templates: what is out, staged changesets, maintenance windows, rollbacks and restores.</span>
      <span className="flex-1" />
      <Link to="/settings/updates" className={buttonVariants({ size: "sm" })}>
        Open <ChevronRight size={14} />
      </Link>
    </div>
  );
}

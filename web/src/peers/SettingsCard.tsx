// The Instances entry on the Settings screen: the way into Settings, Instances.
import { Link } from "@tanstack/react-router";
import { ChevronRight } from "lucide-react";
import { buttonVariants } from "@/ui/button";

export function InstancesSettingsCard() {
  return (
    <div className="flex items-center gap-3 px-4 py-3">
      <span className="text-xs text-pretty text-fg-subtle">Every Kild you run, on one page: what is wrong anywhere, who watches whom, and one button that updates them in turn.</span>
      <span className="flex-1" />
      <Link to="/settings/instances" className={buttonVariants({ size: "sm" })}>
        Open <ChevronRight size={14} />
      </Link>
    </div>
  );
}

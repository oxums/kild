// The Backups entry on the Settings screen: a glance at destinations,
// failures and the last export, and the way into Settings › Backups. The
// ui.backups.* settings list under it.
import { Link } from "@tanstack/react-router";
import { ChevronRight } from "lucide-react";
import { ago } from "@/lib/format";
import { buttonVariants } from "@/ui/button";
import { useDestinations, useExports, useFailures } from "./queries";

export function BackupsSettingsCard() {
  const d = useDestinations().data;
  const f = useFailures().data;
  const e = useExports().data?.find((x) => x.state === "succeeded");
  const stat = (v: string | undefined) => <span className="h-4 font-mono text-xs text-fg tabular">{v ?? ""}</span>;
  return (
    <div className="flex items-center gap-6 px-4 py-3">
      <div className="flex flex-col gap-0.5">
        <span className="text-2xs text-fg-subtle">Destinations</span>
        {stat(d && String(d.length))}
      </div>
      <div className="flex flex-col gap-0.5">
        <span className="text-2xs text-fg-subtle">Recent failures</span>
        <span className={f?.length ? "text-crashed" : undefined}>{stat(f && String(f.length))}</span>
      </div>
      <div className="flex flex-col gap-0.5">
        <span className="text-2xs text-fg-subtle">Last export</span>
        {stat(e ? ago(e.createdAt) : d ? "never" : undefined)}
      </div>
      <span className="flex-1" />
      <Link to="/settings/backups" className={buttonVariants({ size: "sm" })}>
        Destinations, policies, exports <ChevronRight size={14} />
      </Link>
    </div>
  );
}

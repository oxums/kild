// Settings > Networking > Analytics (the "analytics" widget of config.analytics):
// a one-line summary of the counting filters and a way to the Analytics tab,
// where they are edited with a test box and a preview.
import { ChartNoAxesColumnIncreasing } from "lucide-react";
import type { ReactNode } from "react";
import { getPanel } from "@/panel/panel-store";
import { Button } from "@/ui/button";
import type { AnalyticsConfig } from "./api";

export function summary(c: AnalyticsConfig | null | undefined): string {
  if (!c || typeof c !== "object") return "Following the project's defaults: bots and Kild's own checks are not counted.";
  if (c.off) return "Not counted.";
  const parts = [c.presets ? `${c.presets.length} preset${c.presets.length === 1 ? "" : "s"}` : "the default presets"];
  if (c.exclude?.length) parts.push(`${c.exclude.length} excluded`);
  if (c.alwaysCount?.length) parts.push(`${c.alwaysCount.length} always counted`);
  return `${c.count === "only-allowlisted" ? "Only the allowlist counts" : "Counting all except"}: ${parts.join(", ")}.`;
}

export function AnalyticsField({ value, label }: { value: unknown; label: ReactNode }) {
  return (
    <div className="flex flex-col gap-1.5 pb-3">
      <span className="text-xs font-medium text-fg-muted">{label}</span>
      <div className="flex items-center gap-2">
        <span className="min-w-0 flex-1 text-xs text-pretty text-fg-subtle">{summary(value as AnalyticsConfig)}</span>
        <Button size="xs" variant="ghost" icon={ChartNoAxesColumnIncreasing} onClick={() => getPanel()?.setTab("analytics")}>
          Open Analytics
        </Button>
      </div>
    </div>
  );
}

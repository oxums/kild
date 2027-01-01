// The Metrics page's sections: per-service charts, dashboards, errors, workflows, trace search, monitors and webhooks.
// Errors, workflows, traces, monitors and webhooks keep their own routes (so shared links still open)
// but shows this switch and lights the Metrics tab, so it reads as one page.
import { useNavigate } from "@tanstack/react-router";
import { BellRing, Bug, ChartSpline, LayoutDashboard, Waypoints, Webhook, Workflow } from "lucide-react";
import { lastLocation } from "@/app/last";
import { Segmented } from "@/ui/segmented";

export type MetricsSection = "services" | "dashboards" | "errors" | "workflows" | "traces" | "monitors" | "webhooks";

export function MetricsTabs({ projectId, envId: given, value }: { projectId: string; envId?: string; value: MetricsSection }) {
  const navigate = useNavigate();
  // Project-wide sections (webhooks, traces over every environment) go back to the last environment seen.
  const envId = given ?? lastLocation().envByProject[projectId];
  const go = (t: MetricsSection) => {
    if (t === "errors") return void navigate({ to: "/p/$projectId/errors", params: { projectId }, search: {} });
    if (t === "workflows") return void navigate({ to: "/p/$projectId/workflows", params: { projectId }, search: {} });
    if (t === "traces") return void navigate({ to: "/p/$projectId/traces", params: { projectId }, search: envId ? { env: envId } : {} });
    if (t === "webhooks") return void navigate({ to: "/p/$projectId/webhooks", params: { projectId }, search: {} });
    if (t === "monitors") return void navigate({ to: "/p/$projectId/monitors", params: { projectId }, search: envId ? { env: envId } : {} });
    if (!envId) return;
    void navigate({ to: "/p/$projectId/e/$envId/metrics", params: { projectId, envId }, search: t === "dashboards" ? { section: "dashboards" } : {}, replace: value === "services" || value === "dashboards" });
  };
  return (
    <Segmented
      size="sm"
      aria-label="Metrics section"
      value={value}
      onChange={go}
      items={[
        { value: "services", label: "Services", icon: ChartSpline, disabled: envId ? undefined : "Choose an environment first" },
        { value: "dashboards", label: "Dashboards", icon: LayoutDashboard, disabled: envId ? undefined : "Choose an environment first" },
        { value: "errors", label: "Errors", icon: Bug, title: "Errors  (G then E)" },
        { value: "workflows", label: "Workflows", icon: Workflow, title: "Workflows  (G then W)" },
        { value: "traces", label: "Traces", icon: Waypoints },
        { value: "monitors", label: "Monitors", icon: BellRing, title: "Monitors  (G then A)" },
        { value: "webhooks", label: "Webhooks", icon: Webhook },
      ]}
    />
  );
}

import { Link, useNavigate } from "@tanstack/react-router";
import { Boxes, ChartSpline, Grip, Settings } from "lucide-react";
import { useAppContext } from "@/app/context";
import { Segmented } from "@/ui/segmented";
import { ProjectEnvSelector } from "./ProjectEnvSelector";

type Nav = "canvas" | "metrics" | "sandboxes" | "settings";

export function TopBar() {
  const ctx = useAppContext();
  const navigate = useNavigate();
  const value: Nav = ctx.view === "metrics" ? "metrics" : ctx.view === "settings" ? "settings" : "canvas";
  const hasEnv = !!(ctx.projectId && ctx.envId);

  const go = (v: Nav) => {
    if (v === "settings") return void navigate({ to: "/settings" });
    if (!hasEnv) return void navigate({ to: "/" });
    const params = { projectId: ctx.projectId!, envId: ctx.envId! };
    if (v === "metrics") return void navigate({ to: "/p/$projectId/e/$envId/metrics", params });
    void navigate({ to: "/p/$projectId/e/$envId", params });
  };

  return (
    <header className="flex h-14 shrink-0 items-center gap-3 px-5">
      <Link to="/" className="font-display text-[30px] font-bold leading-none tracking-[-0.02em] text-fg" aria-label="Kild home">
        Kild
      </Link>
      <div className="flex-1" />
      <Segmented<Nav>
        value={value}
        onChange={go}
        size="lg"
        showLabel="active"
        items={[
          { value: "canvas", label: "Canvas", icon: Grip, title: "Canvas  (G then C)" },
          { value: "metrics", label: "Metrics", icon: ChartSpline, title: "Metrics  (G then M)", disabled: hasEnv ? undefined : "Open a project first" },
          { value: "sandboxes", label: "Sandboxes", icon: Boxes, disabled: "Arrives in P3" },
          { value: "settings", label: "Settings", icon: Settings, title: "Settings  (G then S)" },
        ]}
      />
      <ProjectEnvSelector />
    </header>
  );
}

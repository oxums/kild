import { Link, useNavigate } from "@tanstack/react-router";
import { Boxes, ChartSpline, Grip, Settings } from "lucide-react";
import { useShortcuts } from "@/actions/registry";
import { useAppContext } from "@/app/context";
import { Segmented } from "@/ui/segmented";
import { ProjectEnvSelector } from "./ProjectEnvSelector";
import { InboxBell } from "@/notify/InboxBell";
import { AssistantButton } from "@/assistant/AssistantButton";
import { InstanceName } from "@/peers/InstanceName";

type Nav = "canvas" | "metrics" | "sandboxes" | "settings" | "none";

export function TopBar() {
  const ctx = useAppContext();
  const navigate = useNavigate();
  // Pages outside these sections (notifications, components, tokens…) select nothing, rather than claiming Canvas.
  const value: Nav = ctx.view === "canvas" || ctx.view === "metrics" || ctx.view === "sandboxes" || ctx.view === "settings" ? ctx.view : "none";
  const hasEnv = !!(ctx.projectId && ctx.envId);

  const go = (v: Nav) => {
    if (v === "settings") return void navigate({ to: "/settings" });
    if (!hasEnv) return void navigate({ to: "/" });
    const params = { projectId: ctx.projectId!, envId: ctx.envId! };
    if (v === "metrics") return void navigate({ to: "/p/$projectId/e/$envId/metrics", params });
    if (v === "sandboxes") return void navigate({ to: "/p/$projectId/e/$envId/sandboxes", params });
    void navigate({ to: "/p/$projectId/e/$envId", params });
  };

  return (
    <header className="flex h-14 shrink-0 items-center gap-3 px-5">
      <Link to="/" className="group/logo inline-flex items-center gap-2 font-display text-[30px] font-bold leading-none tracking-[-0.02em] text-fg" aria-label="Kild home">
        {/* Inline size: Tailwind's preflight img { height: auto } would override the attributes. */}
        <img src="/favicon.png" alt="" width={26} height={26} style={{ width: 26, height: 26 }} draggable={false} className="shrink-0 select-none transition-transform duration-[calc(800ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.56,0.64,1)] group-hover/logo:rotate-[360deg] motion-reduce:transition-none" />
        Kild
      </Link>
      <InstanceName />
      <div className="flex-1" />
      <AssistantButton />
      <Segmented<Nav>
        value={value}
        onChange={go}
        reselect
        size="lg"
        showLabel="active"
        items={[
          { value: "canvas", label: "Canvas", icon: Grip, title: "Canvas", shortcut: useShortcuts("nav.canvas") },
          { value: "metrics", label: "Metrics", icon: ChartSpline, title: "Metrics", shortcut: useShortcuts("nav.metrics"), disabled: hasEnv ? undefined : "Open a project first" },
          { value: "sandboxes", label: "Sandboxes", icon: Boxes, title: "Sandboxes", shortcut: useShortcuts("nav.sandboxes"), disabled: hasEnv ? undefined : "Open a project first" },
          { value: "settings", label: "Settings", icon: Settings, title: "Settings", shortcut: useShortcuts("nav.settings") },
        ]}
      />
      <InboxBell />
      <ProjectEnvSelector />
    </header>
  );
}

// Components (docs/12-ui-ux.md "Component administration"): every component
// instance grouped by kind, with live health, version and the default star.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { Boxes, Copy, Power, PowerOff, RotateCcw, RotateCw, Settings2, Star, Zap } from "lucide-react";
import { useState } from "react";
import { api } from "@/api/api";
import { qk } from "@/api/queries";
import type { ComponentInstance } from "@/api/types";
import { useTopic } from "@/live/LiveProvider";
import { copy, errorText } from "@/panel/ops";
import { cn } from "@/lib/cn";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { SearchInput } from "@/ui/input";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { Tip } from "@/ui/tooltip";
import { controlComponent, HealthBadge, kindLabel, setComponentEnabled } from "./component-state";

const componentsQuery = { queryKey: qk.components, queryFn: () => api.components() };

export function ComponentsScreen() {
  useTopic("instance");
  const { data, isPending, error, refetch } = useQuery(componentsQuery);
  const [q, setQ] = useState("");
  const needle = q.trim().toLowerCase();
  const list = (data ?? []).filter((c) => !needle || `${c.name} ${c.component} ${c.kind}`.toLowerCase().includes(needle));
  const groups = new Map<string, ComponentInstance[]>();
  for (const c of list) groups.set(c.kind, [...(groups.get(c.kind) ?? []), c]);

  return (
    <div className="mx-auto flex h-full max-w-4xl flex-col gap-6 overflow-y-auto px-2 pt-6 pb-16 [scrollbar-width:thin]">
      <header className="flex items-end justify-between gap-4">
        <div>
          <h1 className="font-display text-2xl font-semibold">Components</h1>
          <p className="text-[13px] text-fg-muted">The pieces Kild runs your apps on. Each kind has one default; open one to see its lifecycle or change its configuration.</p>
        </div>
        <SearchInput value={q} onChange={setQ} placeholder="Filter components" className="w-56 shrink-0" />
      </header>
      {isPending ? (
        <div className="grid grid-cols-2 gap-3">
          {Array.from({ length: 6 }, (_, i) => (
            <Skeleton key={i} className="h-[76px] rounded-lg" />
          ))}
        </div>
      ) : error ? (
        <EmptyState icon={Boxes} title="Couldn't load components" body={errorText(error)} action={<Button size="sm" icon={RotateCw} onClick={() => refetch()}>Try again</Button>} />
      ) : list.length === 0 ? (
        <EmptyState icon={Boxes} title={needle ? `Nothing matches “${q}”` : "No components installed"} body={needle ? "Try the component id, like c/container." : "Components appear here once Kild discovers them."} />
      ) : (
        <div className="grid grid-cols-2 gap-x-3 gap-y-6">
          {[...groups].map(([kind, items]) => (
            <section key={kind} className="flex flex-col gap-2">
              <h2 className="text-xs font-medium text-fg-subtle">
                {kindLabel[kind] ?? kind} <span className="font-mono text-fg-faint">{kind}</span>
              </h2>
              {items.map((c) => (
                <ComponentCard key={c.id} c={c} />
              ))}
            </section>
          ))}
        </div>
      )}
    </div>
  );
}

function ComponentCard({ c }: { c: ComponentInstance }) {
  const navigate = useNavigate();
  const qc = useQueryClient();
  const open = (configure?: boolean) => navigate({ to: "/components/$id", params: { id: c.id }, hash: configure ? "configure" : undefined });
  const menu = useContextMenu(() => [
    { kind: "item", label: "Open", onSelect: () => void open() },
    { kind: "item", label: "Configure…", icon: Settings2, onSelect: () => void open(true) },
    c.enabled
      ? { kind: "item", label: "Disable…", icon: PowerOff, danger: true, onSelect: () => void setComponentEnabled(qc, c, false) }
      : { kind: "item", label: "Enable", icon: Power, onSelect: () => void setComponentEnabled(qc, c, true) },
    { kind: "item", label: "Restart", icon: RotateCcw, disabled: !c.enabled && "Disabled: enable it first", onSelect: () => void controlComponent(c, "restart") },
    { kind: "item", label: "Crash to test recovery…", icon: Zap, danger: true, disabled: !c.enabled && "Disabled: nothing to crash", onSelect: () => void controlComponent(c, "crash") },
    { kind: "separator" },
    { kind: "item", label: "Copy id", icon: Copy, onSelect: () => void copy(c.id, "id") },
    { kind: "item", label: "Copy component", icon: Copy, onSelect: () => void copy(c.component, "component") },
  ]);
  // Stretched-button card: the whole card opens the component, the switch sits above it (no button-in-button).
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- context menu on the card; every entry is also on the component page
    <div
      onContextMenu={menu}
      onPointerEnter={() => void qc.prefetchQuery({ queryKey: qk.component(c.id), queryFn: () => api.component(c.id) })}
      className="group relative flex flex-col gap-2 rounded-lg bg-surface p-3.5 text-left shadow-[0_0_0_1px_var(--color-line)] transition-[background-color,box-shadow,scale] duration-150 ease-out hover:bg-surface-2 hover:shadow-[0_0_0_1px_var(--color-line-strong)] active:scale-[0.99] has-[[role=switch]:active]:scale-100"
    >
      <button type="button" aria-label={`Open ${c.name}`} onClick={() => void open()} className="k-ring absolute inset-0 rounded-lg outline-none" />
      <div className={cn("pointer-events-none flex w-full items-center gap-2 transition-opacity duration-200", !c.enabled && "opacity-60")}>
        <span className="min-w-0 flex-1 truncate text-[14px] font-medium text-fg">{c.name}</span>
        {c.isDefault && (
          <Tip content="Default for its kind">
            <Star size={13} className="pointer-events-auto shrink-0 fill-warning text-warning" aria-label="Default" />
          </Tip>
        )}
        <HealthBadge state={c.state} enabled={c.enabled} />
        <Tip content={c.enabled ? "Enabled · click to disable" : "Disabled · click to enable"}>
          <span className="pointer-events-auto relative flex">
            <Switch aria-label={`${c.name} enabled`} checked={c.enabled} onCheckedChange={(v) => void setComponentEnabled(qc, c, v)} />
          </span>
        </Tip>
      </div>
      <div className={cn("pointer-events-none flex w-full items-center gap-2 font-mono text-[11px] text-fg-subtle transition-opacity duration-200", !c.enabled && "opacity-60")}>
        <span className="truncate">{c.component}</span>
        {c.version && <span className="rounded-full bg-white/[0.05] px-1.5">v{c.version}</span>}
        <span className="flex-1" />
        {c.restarts > 0 && <span className="text-warning">{c.restarts === 1 ? "1 restart" : `${c.restarts} restarts`}</span>}
      </div>
    </div>
  );
}

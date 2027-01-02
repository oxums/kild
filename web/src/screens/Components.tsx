// Components (docs/12-ui-ux.md "Component administration"): every component
// instance, one card per type and one line each, with live health and the default star.
// The agent's components are listed with the rest (D76); Add creates one from
// its settings form (#add=<component> opens it preselected, as the setup
// wizard's "needs setup" rows link), Add missing the ones that need nothing.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate, useRouterState } from "@tanstack/react-router";
import { Boxes, Copy, PackagePlus, Plus, Power, PowerOff, RotateCcw, RotateCw, Settings2, Star, Trash2, Zap } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { api } from "@/api/api";
import { qk } from "@/api/queries";
import type { ComponentInstance } from "@/api/types";
import { decodeHash } from "@/settings/links";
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
import { AddComponentDialog } from "./AddComponentDialog";
import { clickCard } from "@/components/card";
import { ItemIcon } from "@/components/index/parts";
import { BrowseButton, RevokedComponents, UpdateChip, useRevokedPending } from "@/components/index/Entry";
import { PackagesSection } from "@/components/PackagesSection";
import { SandboxChip } from "@/components/SandboxChip";
import { TierBadge } from "@/components/TierBadge";
import type { MenuEntry } from "@/ui/menu-types";
import { addMissingComponents, AgentPill, agentPoll, byKind, canDeleteComponent, controlComponent, deleteComponent, HealthBadge, kindLabel, setComponentEnabled } from "./component-state";

const componentsQuery = { queryKey: qk.components, queryFn: () => api.components(), refetchInterval: (q: { state: { data?: ComponentInstance[] } }) => agentPoll(q.state.data) };
/** The component page and the Add dialogs share it. */
const catalogQuery = { queryKey: [...qk.components, "catalog"], queryFn: () => api.componentCatalog(), staleTime: 60_000 };

export function ComponentsScreen() {
  useTopic("instance");
  const { data, isPending: loading, error, refetch } = useQuery(componentsQuery);
  const isPending = useRevokedPending() || loading;
  const qc = useQueryClient();
  const navigate = useNavigate();
  const hash = decodeHash(useRouterState({ select: (s) => s.location.hash }));
  const adding = hash.startsWith("add") ? hash.slice(4) || "" : undefined; // #add or #add=<component>
  // Opening and picking push history (Back returns to the list); closing and "Change" replace it.
  const setAdding = (component?: string, replace = component === undefined) =>
    void navigate({ to: "/components", hash: component === undefined ? undefined : component ? `add=${component}` : "add", replace });
  // #packages: "Install from file…" in the component index leads here, once the list above it has its height.
  const packages = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (hash === "packages" && !isPending) packages.current?.scrollIntoView({ block: "start" });
  }, [hash, isPending]);
  const [q, setQ] = useState("");
  const needle = q.trim().toLowerCase();
  const list = (data ?? []).filter((c) => !needle || `${c.name} ${c.component} ${c.kind} ${c.nodeName ?? ""}`.toLowerCase().includes(needle));
  const groups = new Map<string, ComponentInstance[]>();
  for (const c of list) groups.set(c.kind, [...(groups.get(c.kind) ?? []), c]);
  // Each card goes under the shorter column, so a long one leaves no hole beside it.
  const columns: [string, ComponentInstance[]][][] = [[], []];
  const height = [0, 0];
  for (const g of [...groups].toSorted((a, b) => byKind(a[0], b[0]))) {
    const at = height[1]! < height[0]! ? 1 : 0;
    columns[at]!.push(g);
    height[at]! += g[1].length + 1;
  }

  return (
    <div className="mx-auto flex h-full max-w-4xl flex-col gap-4 overflow-y-auto px-2 pt-6 pb-16">
      <header className="flex items-center justify-between gap-4">
        <h1 className="font-display text-2xl font-semibold">Components</h1>
        <div className="flex shrink-0 items-center gap-2">
          <SearchInput value={q} onChange={setQ} placeholder="Filter components" className="w-56" />
          <BrowseButton />
          <Tip content="Create every component this build ships that works with its defaults and isn't set up yet. Safe to repeat.">
            <Button size="md" icon={PackagePlus} onClick={() => addMissingComponents(qc)}>
              Add missing
            </Button>
          </Tip>
          <Button size="md" variant="primary" icon={Plus} onClick={() => setAdding("")}>
            Add
          </Button>
        </div>
      </header>
      {!isPending && <RevokedComponents />}
      <AddComponentDialog component={adding} onClose={() => setAdding(undefined)} onPick={(c) => setAdding(c, c === "")} />
      {isPending ? (
        <div key="wait" className="grid grid-cols-2 gap-x-3 gap-y-4 pt-5">
          {Array.from({ length: 8 }, (_, i) => (
            <Skeleton key={i} className="h-10 rounded-lg" />
          ))}
        </div>
      ) : error ? (
        <EmptyState icon={Boxes} title="Couldn't load components" body={errorText(error)} action={<Button size="sm" icon={RotateCw} onClick={() => refetch()}>Try again</Button>} />
      ) : list.length === 0 ? (
        <EmptyState icon={Boxes} title={needle ? `Nothing matches “${q}”` : "No components installed"} body={needle ? "Try the component id, like c/container." : "Components appear here once Kild discovers them."} />
      ) : (
        <div className="grid grid-cols-2 items-start gap-x-3">
          {columns.map((col, i) => (
            <div key={i} className="flex min-w-0 flex-col gap-4">
              {col.map(([kind, items]) => (
                <section key={kind} className="flex flex-col gap-1.5">
                  <h2 className="flex items-baseline gap-1.5 px-1 text-xs font-medium text-fg-muted">
                    {kindLabel[kind] ?? kind} <span className="font-mono text-2xs font-normal text-fg-faint">{kind}</span>
                  </h2>
                  <div className="divide-y divide-line overflow-hidden rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]">
                    {items.map((c) => (
                      <ComponentRow key={c.id} c={c} />
                    ))}
                  </div>
                </section>
              ))}
            </div>
          ))}
        </div>
      )}
      {/* Loads with the rest and is shown once the list above has its height. */}
      <div ref={packages} className={cn(isPending && "invisible")}>
        <PackagesSection />
      </div>
    </div>
  );
}

function ComponentRow({ c }: { c: ComponentInstance }) {
  const navigate = useNavigate();
  const qc = useQueryClient();
  const catalog = useQuery(catalogQuery);
  const catalogIcon = catalog.data?.find((x) => x.component === c.component)?.icon;
  const open = (configure?: boolean) => navigate({ to: "/components/$id", params: { id: c.id }, hash: configure ? "configure" : undefined });
  const del: MenuEntry[] = canDeleteComponent(c) ? [{ kind: "separator" }, { kind: "item", label: "Delete…", icon: Trash2, danger: true, onSelect: () => void deleteComponent(qc, c) }] : [];
  const menu = useContextMenu(() =>
    c.agent
      ? [
          { kind: "item", label: "Open", onSelect: () => void open() },
          { kind: "item", label: c.configNote ? "View configuration" : "Configure…", icon: Settings2, onSelect: () => void open(true) },
          { kind: "item", label: "Copy restart command", icon: RotateCcw, onSelect: () => void copy("sudo systemctl restart kild-agent", c.nodeName ? `command for ${c.nodeName}` : "command") },
          { kind: "separator" },
          { kind: "item", label: "Copy id", icon: Copy, onSelect: () => void copy(c.id, "id") },
          { kind: "item", label: "Copy component", icon: Copy, onSelect: () => void copy(c.component, "component") },
          ...del,
        ]
      : [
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
    ...del,
  ]);
  // Stretched-button row: the whole row opens the component, the switch sits above it (no button-in-button).
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions, jsx-a11y/click-events-have-key-events -- the stretched button is the keyboard path; every menu entry is also on the component page
    <div
      onContextMenu={menu}
      onClick={clickCard}
      onPointerEnter={() => void qc.prefetchQuery({ queryKey: qk.component(c.id), queryFn: () => api.component(c.id) })}
      className="group relative flex h-10 cursor-pointer items-center gap-2 px-3 text-left transition-[background-color] duration-150 ease-out hover:bg-tint/[0.03] active:bg-tint/[0.05]"
    >
      <button type="button" title={c.name} aria-label={`Open ${c.name}`} onClick={() => void open()} className="k-ring absolute inset-0.5 cursor-pointer rounded-md outline-none" />
      <div className={cn("pointer-events-none flex w-full min-w-0 items-center gap-2 transition-opacity duration-200", !c.enabled && "opacity-60")}>
        {/* The catalog looks at the host and can take a second: the place is kept and the icon fades in. */}
        <span className="relative size-[18px] shrink-0">
          {(c.icon?.kind || !catalog.isLoading) && (
            <span className="k-emoji-in absolute inset-0">
              <ItemIcon item={{ icon: catalogIcon, id: c.component, name: c.name }} custom={c.icon} size={18} plain />
            </span>
          )}
        </span>
        <span className="min-w-0 truncate text-[13px] font-medium text-fg">{c.name}</span>
        {c.isDefault && (
          <Tip content="Default for its kind">
            <Star size={12} className="pointer-events-auto relative shrink-0 fill-warning text-warning" aria-label="Default" />
          </Tip>
        )}
        {/* The id gives way first: the name is what people look for. */}
        <span className="min-w-0 flex-1 shrink-[99] truncate font-mono text-[11px] text-fg-faint" title={c.version ? `${c.component} v${c.version}` : c.component}>
          {c.component}
        </span>
        {c.restarts > 0 && (
          <Tip content={c.restarts === 1 ? "1 restart" : `${c.restarts} restarts`}>
            <span className="tabular pointer-events-auto relative inline-flex shrink-0 items-center gap-0.5 text-2xs text-warning">
              <RotateCcw size={10} strokeWidth={2.4} aria-hidden />
              {c.restarts}
            </span>
          </Tip>
        )}
        {c.package?.index && <UpdateChip component={c.component} />}
        {c.package && <TierBadge tier={c.tier} pkg={c.package} compact />}
        <SandboxChip sandbox={c.sandbox} />
        <HealthBadge state={c.state} enabled={c.enabled} />
        {c.agent ? (
          <AgentPill c={c} className="pointer-events-auto relative" />
        ) : (
          <Tip content={c.enabled ? "Enabled · click to disable" : "Disabled · click to enable"}>
            <span className="pointer-events-auto relative flex">
              <Switch aria-label={`${c.name} enabled`} checked={c.enabled} onCheckedChange={(v) => void setComponentEnabled(qc, c, v)} />
            </span>
          </Tip>
        )}
      </div>
    </div>
  );
}

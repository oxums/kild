// The service panel (docs/18-ui-design.md "Service panel", docs/ui/canvas.png):
// icon and name (click either to edit), icon tabs on the right, and the tab
// content crossfading in place. The lead's CanvasPage animates the panel in and
// out and sets its width (ui.layout.panel_width).
import { Asterisk, CalendarClock, ChartSpline, GalleryVerticalEnd, Route as RouteIcon, Settings, Shield, ShieldCheck, SquareTerminal, Workflow, X } from "lucide-react";
import { AnimatePresence, motion, useIsPresent } from "motion/react";
import { lazy, Suspense, useEffect, useRef, useState, type ComponentProps, type KeyboardEvent } from "react";
import { actionItem } from "@/actions/registry";
import { api } from "@/api/api";
import { useQuery } from "@tanstack/react-query";
import { envQuery, qk, useResource, useStagedIds } from "@/api/queries";
import type { Icon, Resource } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { BuildElsewhereHost } from "@/buildlists/Elsewhere";
import { mentionItem, resourceMention } from "@/assistant/mention-menu";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { useSettingReader } from "@/settings/store";
import { IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { inOrder } from "@/ui/in-order";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { IconTabs } from "@/ui/tabs";
import { Tip } from "@/ui/tooltip";
import { panelTabShortcut } from "./actions";
import { DataIcon, DataTab } from "@/data/DataTab";
import { PartBanner } from "@/data/ha/PartBanner";
import { isPart } from "@/data/ha/parts";
import { CronTab } from "./cron/CronTab";
import { isCron } from "./runtime/logic";
import { pauseItem } from "./runtime/menus";
import { PauseBanner, SilentBanner } from "./runtime/SleepBanner";
import { DeploymentSheet } from "./DeploymentSheet";
import { DeploymentsTab } from "./DeploymentsTab";
import { IconPicker } from "./IconPicker";
import { MetricsTab } from "./MetricsTab";
import { stage } from "./ops";
import { clearIconRequest, iconRequested, setPanel, useOnSignal } from "./panel-store";
import { ResourceIcon } from "./ResourceIcon";
import { SettingsTab } from "./SettingsTab";
import { VariablesTab } from "./VariablesTab";
import { FilesTab } from "./files/FilesTab";
import { RouterTab } from "@/router/RouterTab";
import { WafTab } from "@/router/WafTab";
import { LostNode } from "@/nodes/LostNode";
import { usePlaces } from "@/nodes/placement-queries";
import { AccessTab } from "@/access/AccessTab";
// The Shell tab (wterm + its WASM core) loads on first open.
const ShellTab = lazy(() => import("@/shell-tab/ShellTab").then((m) => ({ default: m.ShellTab })));
import { FolderOpen } from "lucide-react";
import { FileCode2 } from "lucide-react";
import { ChartNoAxesColumnIncreasing } from "lucide-react";
import { Bug, Webhook } from "lucide-react";
import { AnalyticsTab } from "@/analytics/AnalyticsTab";
import { WebhooksTab } from "@/inspector/WebhooksTab";
import { ErrorsTab } from "@/issues/ErrorsTab";
import { WorkflowsTab } from "@/workflows/WorkflowsTab";
import { StaticDeploymentsTab } from "@/static/DeploymentsTab";
import { StaticFilesTab } from "@/static/FilesTab";
import { assistantMenu } from "@/settings/ai/from-service";
const FunctionTab = lazy(() => import("@/functions/FunctionTab").then((m) => ({ default: m.FunctionTab })));

type Tab = "deployments" | "data" | "cron" | "variables" | "files" | "router" | "access" | "metrics" | "analytics" | "errors" | "workflows" | "waf" | "webhooks" | "shell" | "settings" | "code";

const tabs = [
  { value: "deployments" as const, label: "Deployments", icon: GalleryVerticalEnd },
  // Only for databases; disabled until deployed (tabsOf).
  { value: "data" as const, label: "Data", icon: DataIcon },
  // Only for services with a cron schedule (tabsOf).
  { value: "cron" as const, label: "Cron runs", icon: CalendarClock },
  { value: "variables" as const, label: "Variables", icon: Asterisk },
  // The service's storage in one place (D24, D46): attached volumes, then mounted files (own and shared), and Browse (live).
  { value: "files" as const, label: "Files", icon: FolderOpen },
  // Services only: router rules, maintenance mode, error pages (web/src/router).
  { value: "router" as const, label: "Router", icon: RouteIcon },
  // Services: who can open it, and its share links (web/src/access, D199). Databases: who may use its TCP addresses (D327).
  { value: "access" as const, label: "Access", icon: ShieldCheck },
  { value: "metrics" as const, label: "Metrics", icon: ChartSpline },
  // Services only: visitors and requests the router counted, and the counting filters (web/src/analytics, D202).
  { value: "analytics" as const, label: "Analytics", icon: ChartNoAxesColumnIncreasing },
  // Stack traces and errors found in its logs, grouped (web/src/issues, D375).
  { value: "errors" as const, label: "Errors", icon: Bug },
  // Only where Workflows is turned on: its durable workflows and their runs (web/src/workflows, D380).
  { value: "workflows" as const, label: "Workflows", icon: Workflow },
  // Services only: the managed firewall, its matches and exclusions (web/src/router/WafTab, D217).
  { value: "waf" as const, label: "WAF", icon: Shield },
  // Services only: recorded webhooks, replay and compare (web/src/inspector, D210).
  { value: "webhooks" as const, label: "Webhooks", icon: Webhook },
  // Functions only, where Shell sits for the rest: the code editor, Deploy, Test, invocations and triggers (web/src/functions).
  { value: "code" as const, label: "Code", icon: FileCode2 },
  // Not for functions: an isolate has no shell to open.
  { value: "shell" as const, label: "Shell", icon: SquareTerminal },
  { value: "settings" as const, label: "Settings", icon: Settings },
];

const loaded = () => true;

/** The tabs this resource shows: Cron runs only for a scheduled service. */
/** Static sites (web/src/static): no shell, code, cron or variables (nothing runs); errors come from browsers (D384); Router, Access and Analytics work as for services. */
const staticHides = new Set(["shell", "code", "cron", "variables"]);
/** Parts of a high-availability group (D360) run what their group says: their variables and who may reach them are the database's. */
const partShows = new Set(["deployments", "data", "files", "metrics", "errors", "shell", "settings"]);
const web = (r: Resource | undefined) => r?.kind === "service" || r?.kind === "static";
const tabsOf = (r: Resource | undefined) => tabs.filter((t) => !(isPart(r) && !partShows.has(t.value)) && !(r?.kind === "static" && staticHides.has(t.value)) && (t.value !== "cron" || isCron(r)) && (t.value !== "router" || web(r)) && (t.value !== "access" || web(r) || r?.kind === "database") && (t.value !== "analytics" || web(r)) && ((t.value !== "waf" && t.value !== "webhooks") || r?.kind === "service") && (t.value !== "workflows" || !!r?.config?.workflows) && (t.value !== "code" || r?.kind === "function") && (t.value !== "shell" || r?.kind !== "function")).flatMap(dataTab(r));
/** Data: databases only, disabled with the reason until the first deploy. */
const dataTab = (r: Resource | undefined) => (t: (typeof tabs)[number]): (Omit<(typeof tabs)[number], "disabled"> & { disabled?: string })[] =>
  t.value !== "data" ? [t] : r?.kind === "database" ? [{ ...t, disabled: r.status ? undefined : "Deploy it first" }] : [];

/** Sections shown inside another tab, so the icon row stays short: the parent's icon stays lit and a switch
 *  at the top of the tab picks the section. Their ids stay tab ids, so links and actions still open them. */
const parents: Partial<Record<Tab, Tab>> = { access: "router", analytics: "metrics", errors: "metrics", workflows: "metrics", waf: "settings", webhooks: "settings" };
/** Databases have no Router tab, so their Access sits in Settings. */
const parentOf = (r: Resource | undefined, t: Tab) => (t === "access" && r?.kind === "database" ? "settings" : parents[t]);
const sectionLabel: Partial<Record<Tab, string>> = { router: "Rules", metrics: "Usage", settings: "General" };
/** The sections of the tab `top` this resource has: the tab itself, then the others in tab order (one: no switch). */
const sectionsOf = (r: Resource | undefined, top: Tab) =>
  [...tabsOf(r).filter((t) => t.value === top), ...tabsOf(r).filter((t) => parentOf(r, t.value) === top)]
    .map((t) => ({ value: t.value, label: sectionLabel[t.value] ?? t.label, icon: t.icon }));

/** Starts the tab queries before the tab is shown, so switching is instant. */
function prefetch(resourceId: string, t: Tab) {
  if (t === "deployments") void queryClient.prefetchQuery({ queryKey: qk.deployments(resourceId), queryFn: () => api.deployments(resourceId) });
  if (t === "variables") void queryClient.prefetchQuery({ queryKey: qk.variables(resourceId), queryFn: () => api.variables(resourceId) });
}

export function ServicePanel({
  envId,
  resourceId,
  tab,
  onTabChange,
  onClose,
}: {
  envId: string;
  resourceId: string;
  tab: string;
  onTabChange(tab: string): void;
  onClose(): void;
}) {
  const r = useResource(envId, resourceId);
  const isPending = useQuery({ ...envQuery(envId), select: loaded }).isPending;
  const current: Tab = tabsOf(r).some((t) => t.value === tab && !t.disabled) ? (tab as Tab) : "deployments";
  const top = parentOf(r, current) ?? current;
  const sections = sectionsOf(r, top);
  const reduce = useReduce();
  const places = usePlaces(envId, resourceId, r?.volumes?.map((v) => v.id), r?.status?.deploymentId);
  const fade = useSpring("snappy");

  // Expose the panel to actions (palette, menus, shortcuts).
  const handle = useRef({ setTab: onTabChange, close: onClose });
  useEffect(() => {
    handle.current = { setTab: onTabChange, close: onClose };
  });
  useEffect(() => {
    setPanel({
      envId,
      resourceId,
      setTab: (t) => handle.current.setTab(t),
      close: () => handle.current.close(),
    });
    return () => setPanel(null);
  }, [envId, resourceId]);

  // Both list queries start together, before their tab is opened (no waterfall).
  useEffect(() => {
    prefetch(resourceId, "deployments");
    prefetch(resourceId, "variables");
  }, [resourceId]);

  const onKeyDown = (e: KeyboardEvent) => {
    if (e.key !== "Escape" || e.defaultPrevented) return;
    const t = e.target as HTMLElement;
    if (t.closest("input, textarea, [contenteditable], [role=dialog]")) return;
    e.preventDefault();
    onClose();
  };

  if (!r)
    return (
      <div className="flex h-full flex-col pt-4">
        {isPending ? (
          <div className="flex items-center gap-1.5">
            <Skeleton className="size-10 rounded-md" />
            <Skeleton className="h-8 w-40" />
          </div>
        ) : (
          <EmptyState
            icon={X}
            title="This service is gone"
            body="It was deleted or moved to another environment."
            action={<IconButton label="Close panel" icon={X} variant="outline" onClick={onClose} />}
          />
        )}
      </div>
    );

  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- Escape closes the panel from anywhere inside it
    <section ref={inOrder} aria-label={`${r.name} panel`} className="flex h-full flex-col gap-4 pt-4" onKeyDown={onKeyDown}>
      <Header envId={envId} r={r} tab={top} onTabChange={onTabChange} />
      <PauseBanner envId={envId} resource={r} />
      <SilentBanner resource={r} />
      <PartBanner envId={envId} resource={r} />
      {!r.ha && <LostNode envId={envId} places={places} />}
      {sections.length > 1 && <Segmented size="sm" aria-label="Sections" className="self-start" value={current} onChange={onTabChange} items={sections} />}
      <div className="relative min-h-0 flex-1">
        <AnimatePresence initial={false}>
          <TabBody
            key={current}
            initial={{ opacity: 0, y: reduce ? 0 : 4, filter: "blur(2px)" }}
            animate={{ opacity: 1, y: 0, filter: "blur(0px)" }}
            exit={{ opacity: 0, filter: "blur(2px)", transition: { duration: 0.1 } }}
            transition={fade}
            // 4px breathing room, offset back out, so focus rings (3px, drawn outside fields) are never clipped by the scroller.
            className="absolute -inset-x-1 -top-1 bottom-0 overflow-x-hidden overflow-y-auto px-1 pt-1 pb-6"
            style={{ scrollbarGutter: "stable" }}
          >
            {current === "deployments" && (r.kind === "static" ? <StaticDeploymentsTab envId={envId} resource={r} /> : <DeploymentsTab envId={envId} resource={r} />)}
            {current === "data" && <DataTab envId={envId} resource={r} />}
            {current === "cron" && <CronTab envId={envId} resource={r} />}
            {current === "variables" && <VariablesTab envId={envId} resource={r} />}
            {current === "files" && (r.kind === "static" ? <StaticFilesTab resource={r} /> : <FilesTab envId={envId} resource={r} />)}
            {current === "shell" && (
              <Suspense fallback={null}>
                <ShellTab envId={envId} resource={r} />
              </Suspense>
            )}
            {current === "router" && <RouterTab envId={envId} resource={r} />}
            {current === "access" && <AccessTab envId={envId} resource={r} />}
            {current === "analytics" && <AnalyticsTab envId={envId} resource={r} />}
            {current === "errors" && <ErrorsTab envId={envId} resource={r} />}
            {current === "workflows" && <WorkflowsTab envId={envId} resource={r} />}
            {current === "waf" && <WafTab envId={envId} resource={r} />}
            {current === "webhooks" && <WebhooksTab envId={envId} resource={r} />}
            {current === "metrics" && <MetricsTab resourceId={r.id} requests={r.kind === "service" || r.kind === "function" || r.kind === "static"} process={r.kind !== "static"} />}
            {current === "settings" && <SettingsTab envId={envId} resource={r} />}
            {current === "code" && (
              <Suspense fallback={null}>
                <FunctionTab envId={envId} resource={r} />
              </Suspense>
            )}
          </TabBody>
        </AnimatePresence>
      </div>
      <DeploymentSheet />
      <BuildElsewhereHost />
    </section>
  );
}

/** What a tab shows. While it fades out it says so: a field in it keeps the keyboard from nobody (shell-tab/terminal.ts). */
function TabBody(p: ComponentProps<typeof motion.div>) {
  return <motion.div data-closed={useIsPresent() ? undefined : ""} {...p} />;
}

function Header({ envId, r, tab, onTabChange }: { envId: string; r: Resource; tab: Tab; onTabChange(t: string): void }) {
  const [renaming, setRenaming] = useState(false);
  const [picking, setPicking] = useState(false);
  const staged = useStagedIds(envId).has(r.id);
  const get = useSettingReader(); // the tabs' shortcuts follow ui.shortcuts.panel_tab_*
  useOnSignal("panel.rename", () => setRenaming(true));
  useOnSignal("panel.icon", () => setPicking(true));
  // A "Change icon" from the canvas that arrived before this resource was shown.
  const [served, setServed] = useState<string | null>(null);
  // store-read-ok: only asked when r.id changes; a later request arrives as the panel.icon signal
  if (served !== r.id && iconRequested(r.id)) {
    setServed(r.id);
    setPicking(true);
  }
  useEffect(() => {
    if (served) clearIconRequest(served);
  }, [served]);

  const menu = useContextMenu(() => [
    actionItem("panel.rename"),
    actionItem("panel.icon"),
    { kind: "separator" },
    ...assistantMenu(envId, r),
    mentionItem(resourceMention(envId, r.id, r.name)),
    actionItem("panel.copy_id"),
    actionItem("panel.copy_host"),
    actionItem("panel.copy_url"),
    actionItem("panel.open_url"),
    { kind: "separator" },
    ...(isCron(r) ? [actionItem("service.runCron", { targets: [r.id] }, "Run now")] : []),
    ...(r.kind === "static" ? [] : [r.status?.state === "sleeping" ? actionItem("service.wake", { targets: [r.id] }, "Start") : actionItem("service.sleep", { targets: [r.id] }, "Sleep now")]), // a static site has no process to sleep
    ...(r.kind === "function" || (r.kind === "service" && !isCron(r)) ? [pauseItem(envId, r)] : []),
    { kind: "separator" },
    actionItem("panel.close"),
  ]);

  const setIcon = (icon: Icon | null) => void stage(envId, r.id, { icon: icon ?? { kind: "emoji", value: "" } }, "icon");

  return (
    <header className="flex items-center gap-1.5" onContextMenu={menu}>
      <IconPicker value={r.icon} onChange={setIcon} open={picking} onOpenChange={setPicking}>
        <button
          type="button"
          aria-label="Change icon"
          className="grid size-11 shrink-0 place-items-center rounded-md transition-[background-color,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out hover:bg-tint/[0.05] active:scale-[0.94] data-popup-open:bg-tint/[0.07]"
        >
          <ResourceIcon icon={r.icon} size={34} />
        </button>
      </IconPicker>
      <div className="relative flex min-w-0 flex-1 items-center gap-2">
        <NameField name={r.name} editing={renaming} onEditingChange={setRenaming} onSave={(name) => void stage(envId, r.id, { name }, "name")} />
        {staged && (
          <Tip content="Has staged changes">
            <span className="size-1.5 shrink-0 rounded-full bg-staged" />
          </Tip>
        )}
      </div>
      <div className="shrink-0 rounded-[14px] bg-surface p-1 shadow-[0_0_0_1px_var(--color-line)]">
        <IconTabs<Tab>
          aria-label="Service sections"
          value={tab}
          onChange={(t) => onTabChange(t)}
          items={tabsOf(r)
            .filter((t) => !parentOf(r, t.value))
            .map((t) => ({ ...t, shortcut: panelTabShortcut(t.value, get) }))}
        />
      </div>
    </header>
  );
}

const selectOnMount = (el: HTMLInputElement | null) => el?.select();

/** The service name in Cal Sans; click to rename in place (Enter saves, Escape cancels). */
export function NameField({
  name,
  editing,
  onEditingChange,
  onSave,
}: {
  name: string;
  editing: boolean;
  onEditingChange(v: boolean): void;
  onSave(name: string): void;
}) {
  const [draft, setDraft] = useState(name);
  const [wasEditing, setWasEditing] = useState(editing);
  const spring = useSpring("bouncy");
  const text = "font-display text-[26px] leading-9 font-semibold tracking-[-0.01em]";
  // Each edit starts from the current name.
  if (editing !== wasEditing) {
    setWasEditing(editing);
    if (editing) setDraft(name);
  }

  const commit = () => {
    const n = draft.trim();
    onEditingChange(false);
    if (n && n !== name) onSave(n);
  };

  return (
    <div className="relative min-w-0">
      <AnimatePresence>
        {editing && (
          <motion.span
            aria-hidden
            initial={{ opacity: 0, scale: 0.94 }}
            animate={{ opacity: 1, scale: 1 }}
            exit={{ opacity: 0, scale: 0.97 }}
            transition={spring}
            className="absolute -inset-x-2 -inset-y-0.5 rounded-md bg-surface-2 shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-accent)_60%,transparent),0_0_0_4px_color-mix(in_oklab,var(--color-accent)_18%,transparent)]"
          />
        )}
      </AnimatePresence>
      {editing ? (
        <input
          ref={selectOnMount}
          aria-label="Service name"
          value={draft}
          maxLength={64}
          spellCheck={false}
          onChange={(e) => setDraft(e.target.value)}
          onBlur={commit}
          onKeyDown={(e) => {
            if (e.key === "Enter") commit();
            if (e.key === "Escape") {
              e.preventDefault();
              e.stopPropagation();
              onEditingChange(false);
            }
          }}
          className={cn(text, "relative block max-w-full min-w-[4ch] bg-transparent text-fg outline-none [field-sizing:content]")}
        />
      ) : (
        <button
          type="button"
          title="Rename"
          onClick={() => onEditingChange(true)}
          className={cn(text, "k-ring relative block max-w-full truncate rounded-xs text-left text-fg outline-none")}
        >
          {name}
        </button>
      )}
    </div>
  );
}

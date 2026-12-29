// /p/$projectId/dashboards/$dashboardId: panels on a 12-column grid
// (Grafana's gridPos model, rows of ui.dashboards.row_height px). View mode:
// range, environment, auto-refresh. Edit mode: drag a panel by its header to
// move it, drag its corner to resize (both snap to cells; panels it lands on
// get pushed down and everything floats up), or use the keyboard (arrows
// move, Shift+arrows resize) and the panel menu. Built-ins are read-only:
// Duplicate to edit.
import { useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { ArrowLeft, ArrowUpRight, Copy, Ellipsis, LayoutDashboard, Link2, Lock, Move, Pencil, Plus, RotateCw, Shapes, Share2, Trash2 } from "lucide-react";
import { motion } from "motion/react";
import { useEffect, useRef, useState, type KeyboardEvent, type PointerEvent } from "react";
import { setAppContext } from "@/app/context";
import { dashboardRoute, type DashboardSearch } from "@/app/router";
import { dashboardMention, mentionItem } from "@/assistant/mention-menu";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { useObsLive } from "@/monitors/live";
import { copy } from "@/panel/ops";
import { errText } from "@/traces/http";
import { EnvSelect, useProjectEnv } from "@/traces/parts";
import { numList, useObsSetting } from "@/traces/settings";
import { SlowSpinner } from "@/traces/TracesPage";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { openContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { COLS, firstFree, moveTo } from "./grid";
import { KIND_LABEL, kindIcon } from "./kinds";
import { newPanel, RANGES, showAs, switchKinds } from "./logic";
import { NameDialog } from "./NameDialog";
import { PanelBody, panelViz } from "./Panel";
import { PanelEditor } from "./PanelEditor";
import { dk, deleteDashboard, duplicateDashboard, saveDashboard, setShared, toInput, useDashboard } from "./queries";
import type { Dashboard, DashRange, Panel, PanelKind } from "./types";

const GAP = 12;


const refreshLabel = (s: number) => (s === 0 ? "Off" : s < 60 ? `${s}s` : `${Math.round(s / 60)}m`);

export function DashboardView() {
  const { projectId, dashboardId } = dashboardRoute.useParams();
  const search = dashboardRoute.useSearch();
  const navigate = useNavigate({ from: dashboardRoute.fullPath });
  const go = (patch: Partial<DashboardSearch>) => void navigate({ search: (s: DashboardSearch) => ({ ...s, ...patch }), replace: true });
  const qc = useQueryClient();
  const res = useDashboard(projectId, dashboardId);
  const d = res.data;
  const { envs, envId, names } = useProjectEnv(projectId, search.env);
  const range: DashRange = search.range ?? d?.range ?? "1h";
  const refresh = search.refresh ?? d?.refreshSeconds ?? 0;
  const presets = [...new Set([...numList(useObsSetting("ui.dashboards.refresh_presets")), refresh])].sort((a, b) => a - b);
  const [draft, setDraft] = useState<Panel[] | null>(null);
  const [editing, setEditing] = useState<Panel | "new" | null>(null);
  const [dup, setDup] = useState(false);
  useObsLive(projectId);
  useEffect(() => setAppContext({ projectId, envId, view: "metrics", selection: [] }), [projectId, envId]);
  // ?edit=1 (from the list or after create) opens edit mode once the dashboard is loaded.
  if (search.edit && d && !d.builtin && !draft) setDraft(d.panels);

  const panels = draft ?? d?.panels ?? [];
  const dirty = !!draft && !!d && JSON.stringify(draft) !== JSON.stringify(d.panels);
  const startEdit = () => {
    if (!d) return;
    if (d.builtin) return setDup(true);
    setDraft(d.panels);
    go({ edit: true });
  };
  const stopEdit = () => {
    setDraft(null);
    go({ edit: undefined });
  };
  const cancel = async () => {
    if (dirty && !(await confirm({ title: "Discard your changes?", body: "Panels you added, moved or changed since you started editing go back to how they were.", confirmLabel: "Discard", danger: true }))) return;
    stopEdit();
  };
  const save = async () => {
    if (!d || !draft) return;
    try {
      await saveDashboard(qc, d, { ...toInput(d), panels: draft });
      toast({ tone: "success", title: `Saved “${d.name}”` });
      stopEdit();
    } catch (err) {
      toast({ tone: "danger", title: `Couldn't save “${d.name}”`, description: errText(err) });
    }
  };
  const addPanel = (kind: PanelKind) => {
    const p = newPanel(kind);
    const at = firstFree(panels, p.w, p.h);
    setEditing({ ...p, ...at });
  };
  const putPanel = (p: Panel) => setDraft((cur) => {
    const list = cur ?? d?.panels ?? [];
    return list.some((x) => x.id === p.id) ? moveTo(list.map((x) => (x.id === p.id ? p : x)), p.id, p) : moveTo([...list, p], p.id, p);
  });
  const removePanel = (id: string) => setDraft((cur) => (cur ?? []).filter((x) => x.id !== id));

  const moreMenu = (): MenuEntry[] => d
    ? [
        { kind: "item", label: "Duplicate…", icon: Copy, onSelect: () => setDup(true) },
        { kind: "item", label: "Copy link to this view", icon: Link2, onSelect: () => void copy(location.href, "the link") },
        mentionItem(dashboardMention(projectId, d)),
        { kind: "separator" },
        { kind: "item", label: d.shared ? "Make private" : "Share with the project", icon: d.shared ? Lock : Share2, disabled: d.builtin ? "Built-in dashboards are always shared" : false, onSelect: () => void setShared(qc, d, !d.shared) },
        {
          kind: "item",
          label: "Delete…",
          icon: Trash2,
          danger: true,
          disabled: d.builtin ? "Built-in dashboards can't be deleted" : false,
          onSelect: async () => {
            if (await deleteDashboard(qc, d)) void navigate({ to: "/p/$projectId/dashboards", params: { projectId } }) /* forwards to Metrics → Dashboards */;
          },
        },
      ]
    : [];

  return (
    <div className="flex h-full flex-col overflow-y-auto px-2 pt-5 pb-10">
      {/* oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the same menu as the More button */}
      <header onContextMenu={(e) => d && openContextMenu(e, moreMenu)} className="flex shrink-0 flex-wrap items-end justify-between gap-3 pb-4">
        <div className="min-w-0">
          <button
            type="button"
            onClick={() => void navigate({ to: "/p/$projectId/dashboards", params: { projectId } }) /* forwards to Metrics → Dashboards */}
            className="inline-flex items-center gap-1 rounded-xs text-xs text-fg-subtle outline-none k-ring hover:text-fg"
          >
            <ArrowLeft size={12} aria-hidden /> Dashboards
          </button>
          <div className="flex items-center gap-2">
            <h1 className="truncate font-display text-2xl font-semibold">{d?.name ?? " "}</h1>
            {d?.builtin && <span className="shrink-0 rounded-full bg-tint/[0.06] px-2 text-2xs leading-5 text-fg-muted">Built-in</span>}
            {d && !d.builtin && !d.shared && <Lock size={13} className="shrink-0 text-fg-subtle" aria-label="Private" />}
            {draft && <span className="shrink-0 rounded-full bg-accent/14 px-2 text-2xs leading-5 text-accent">Editing{dirty ? ", unsaved" : ""}</span>}
          </div>
          <p className="h-5 truncate text-[13px] text-fg-muted">{d?.description ?? " "}</p>
        </div>
        {draft ? (
          <div className="flex items-center gap-2">
            <DropdownMenu
              align="end"
              entries={(Object.keys(KIND_LABEL) as PanelKind[]).map((k) => ({ kind: "item", label: KIND_LABEL[k], icon: kindIcon[k], onSelect: () => addPanel(k) }))}
              trigger={
                <Button icon={Plus} size="sm">
                  Add panel
                </Button>
              }
            />
            <Button size="sm" variant="ghost" onClick={cancel}>
              Cancel
            </Button>
            <Button size="sm" variant="primary" disabled={!dirty} onClick={save}>
              Save
            </Button>
          </div>
        ) : (
          <div className="flex items-center gap-2">
            <EnvSelect envs={envs} value={search.env === "all" ? "all" : envId} onChange={(v) => go({ env: v })} />
            <Segmented size="sm" aria-label="Range" value={range} onChange={(v) => go({ range: v })} items={RANGES.map((r) => ({ value: r, label: r }))} />
            <Select
              aria-label="Auto-refresh"
              className="w-28"
              value={String(refresh)}
              onChange={(v) => go({ refresh: Number(v) })}
              items={presets.map((s) => ({ value: String(s), label: s ? `Every ${refreshLabel(s)}` : "Refresh off" }))}
            />
            <IconButton label="Refresh now" icon={RotateCw} size="icon-sm" onClick={() => void qc.invalidateQueries({ queryKey: dk.data })} />
            <Button size="sm" icon={Pencil} disabled={!d} onClick={startEdit}>
              {d?.builtin ? "Duplicate to edit" : "Edit"}
            </Button>
            <DropdownMenu align="end" entries={moreMenu} trigger={<IconButton label="More" icon={Ellipsis} size="icon-sm" disabled={!d} />} />
            <SlowSpinner on={res.isFetching} />
          </div>
        )}
      </header>

      {res.error ? (
        <EmptyState icon={LayoutDashboard} title="Couldn't load this dashboard" body={errText(res.error)} action={<Button onClick={() => res.refetch()}>Try again</Button>} />
      ) : !d ? (
        <div className="grid grid-cols-2 gap-3">
          {Array.from({ length: 4 }, (_, i) => (
            <Skeleton key={i} className="h-[236px] rounded-lg" />
          ))}
        </div>
      ) : panels.length === 0 ? (
        <EmptyState
          icon={LayoutDashboard}
          title="No panels yet"
          body="Add a chart, a stat, or a list of logs or traces. Each panel is one query over this dashboard's range."
          action={
            <Button variant="primary" icon={Plus} onClick={() => (draft ? addPanel("line") : startEdit())}>
              Add a panel
            </Button>
          }
        />
      ) : (
        <Grid
          d={d}
          agent={(p) => mentionItem({ kind: "metric", id: `${d.id}/${p.id}`, name: p.title || KIND_LABEL[p.kind], projectId, environmentId: envId, range })}
          panels={panels}
          editing={!!draft}
          onLayout={setDraft}
          onEdit={(p) => setEditing(p)}
          onRemove={removePanel}
          onDuplicatePanel={(p) => {
            const at = firstFree(panels, p.w, p.h);
            putPanel({ ...p, id: newPanel().id, title: `${p.title} copy`, ...at });
          }}
          onExplore={envId ? (p) => void navigate({ to: "/p/$projectId/e/$envId/metrics", params: { projectId, envId }, search: { q: p.query, viz: panelViz(p) || undefined, range } }) : undefined}
          render={(p) => <PanelBody projectId={projectId} env={envId} panel={p} range={range} refreshMs={refresh * 1000} names={names} syncKey={`dash-${d.id}`} />}
        />
      )}

      <PanelEditor
        panel={editing === "new" ? null : editing}
        open={!!editing}
        onClose={() => setEditing(null)}
        onSave={(p) => {
          putPanel(p);
          setEditing(null);
        }}
        preview={(p) => <PanelBody projectId={projectId} env={envId} panel={p} range={range} refreshMs={0} names={names} />}
        projectId={projectId}
        envId={envId}
      />
      {d && (
        <NameDialog
          open={dup}
          title={`Duplicate “${d.name}”`}
          description={d.builtin ? "Built-in dashboards are generated by Kild. Your copy can be edited freely." : "The copy is yours to change."}
          initialName={`${d.name} copy`}
          confirmLabel="Duplicate and edit"
          onClose={() => setDup(false)}
          onSubmit={async (name, shared) => {
            const c = await duplicateDashboard(qc, d, { name, shared });
            if (c) void navigate({ to: "/p/$projectId/dashboards/$dashboardId", params: { projectId, dashboardId: c.id }, search: { edit: true } });
          }}
        />
      )}
    </div>
  );
}

// ---------------------------------------------------------------- grid

function Grid({
  d,
  agent,
  panels,
  editing,
  onLayout,
  onEdit,
  onRemove,
  onDuplicatePanel,
  onExplore,
  render,
}: {
  d: Dashboard;
  /** A panel's entry "Mention to agent". */
  agent: (p: Panel) => MenuEntry;
  panels: Panel[];
  editing: boolean;
  onLayout: (p: Panel[]) => void;
  onEdit: (p: Panel) => void;
  onRemove: (id: string) => void;
  onDuplicatePanel: (p: Panel) => void;
  /** Not with all environments chosen: the explorer shows one. */
  onExplore?: (p: Panel) => void;
  render: (p: Panel) => React.ReactNode;
}) {
  const rowH = useObsSetting("ui.dashboards.row_height");
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const box = useRef<HTMLDivElement>(null);
  const drag = useRef<{ id: string; mode: "move" | "resize"; x0: number; y0: number; start: Panel; base: Panel[] } | null>(null);
  const [active, setActive] = useState<string | null>(null);

  const begin = (e: PointerEvent<HTMLElement>, p: Panel, mode: "move" | "resize") => {
    if (!editing || e.button !== 0) return;
    e.preventDefault();
    e.currentTarget.setPointerCapture(e.pointerId);
    drag.current = { id: p.id, mode, x0: e.clientX, y0: e.clientY, start: p, base: panels };
    setActive(p.id);
  };
  const move = (e: PointerEvent<HTMLElement>) => {
    const g = drag.current;
    const el = box.current;
    if (!g || !el) return;
    const colW = (el.clientWidth + GAP) / COLS;
    const dx = Math.round((e.clientX - g.x0) / colW);
    const dy = Math.round((e.clientY - g.y0) / (rowH + GAP));
    const s = g.start;
    onLayout(moveTo(g.base, g.id, g.mode === "move" ? { x: s.x + dx, y: s.y + dy } : { w: s.w + dx, h: s.h + dy }));
  };
  const end = () => {
    drag.current = null;
    setActive(null);
  };
  const nudge = (p: Panel, to: Partial<Panel>) => onLayout(moveTo(panels, p.id, to));
  const keys = (e: KeyboardEvent<HTMLElement>, p: Panel) => {
    if (!editing) return;
    const dir: Record<string, [number, number]> = { ArrowLeft: [-1, 0], ArrowRight: [1, 0], ArrowUp: [0, -1], ArrowDown: [0, 1] };
    const v = dir[e.key];
    if (v) {
      e.preventDefault();
      if (e.shiftKey) nudge(p, { w: p.w + v[0], h: p.h + v[1] });
      else nudge(p, { x: p.x + v[0], y: p.y + v[1] });
    } else if (e.key === "Enter") {
      e.preventDefault();
      onEdit(p);
    } else if (e.key === "Delete" || e.key === "Backspace") {
      e.preventDefault();
      onRemove(p.id);
    }
  };
  const menu = (p: Panel): MenuEntry[] => {
    const ro = d.builtin ? "Built-in: duplicate the dashboard to change it" : editing ? false : "Click Edit first";
    return [
      { kind: "item", label: "Edit panel…", icon: Pencil, shortcut: ["enter"], disabled: ro, onSelect: () => onEdit(p) },
      { kind: "item", label: "Duplicate panel", icon: Copy, disabled: ro, onSelect: () => onDuplicatePanel(p) },
      {
        kind: "submenu",
        label: "Move and size",
        icon: Move,
        disabled: ro,
        items: [
          { kind: "item", label: "Move left", shortcut: ["left"], onSelect: () => nudge(p, { x: p.x - 1 }) },
          { kind: "item", label: "Move right", shortcut: ["right"], onSelect: () => nudge(p, { x: p.x + 1 }) },
          { kind: "item", label: "Move up", shortcut: ["up"], onSelect: () => nudge(p, { y: p.y - 1 }) },
          { kind: "item", label: "Move down", shortcut: ["down"], onSelect: () => nudge(p, { y: p.y + 1 }) },
          { kind: "separator" },
          { kind: "item", label: "Wider", shortcut: ["shift", "right"], onSelect: () => nudge(p, { w: p.w + 1 }) },
          { kind: "item", label: "Narrower", shortcut: ["shift", "left"], onSelect: () => nudge(p, { w: p.w - 1 }) },
          { kind: "item", label: "Taller", shortcut: ["shift", "down"], onSelect: () => nudge(p, { h: p.h + 1 }) },
          { kind: "item", label: "Shorter", shortcut: ["shift", "up"], onSelect: () => nudge(p, { h: p.h - 1 }) },
          { kind: "separator" },
          { kind: "item", label: "Full width", onSelect: () => nudge(p, { x: 0, w: COLS }) },
          { kind: "item", label: "Half width", onSelect: () => nudge(p, { w: COLS / 2 }) },
        ],
      },
      ...(switchKinds(p.kind).length
        ? ([
            {
              kind: "submenu",
              label: "Show as",
              icon: Shapes,
              disabled: ro,
              items: switchKinds(p.kind).map((k): MenuEntry => ({ kind: "item", label: KIND_LABEL[k], icon: kindIcon[k], checked: p.kind === k && (!p.views?.length || p.views.every((v) => v === k)), onSelect: () => onLayout(panels.map((x) => (x.id === p.id ? showAs(x, k) : x))) })),
            },
          ] satisfies MenuEntry[])
        : []),
      { kind: "separator" },
      ...(p.signal === "query"
        ? ([{ kind: "item", label: "Open in explorer", icon: ArrowUpRight, disabled: onExplore ? false : "Choose one environment above first: the explorer shows one at a time", onSelect: () => onExplore?.(p) }] satisfies MenuEntry[])
        : []),
      { kind: "item", label: "Copy query", icon: Copy, disabled: p.query ? false : "This panel has no query", onSelect: () => void copy(p.query, "the query") },
      agent(p),
      { kind: "separator" },
      { kind: "item", label: "Remove panel", icon: Trash2, danger: true, shortcut: ["delete"], disabled: ro, onSelect: () => onRemove(p.id) },
    ];
  };

  return (
    <div
      ref={box}
      className={cn("grid rounded-lg", editing && "bg-[radial-gradient(var(--color-grid-dot)_1px,transparent_1px)] [background-size:24px_24px] p-1")}
      style={{ gridTemplateColumns: `repeat(${COLS}, minmax(0, 1fr))`, gridAutoRows: rowH, gap: GAP }}
    >
      {panels.map((p) => {
        const Icon = kindIcon[p.kind];
        return (
          <motion.section
            key={p.id}
            layout={!reduce}
            transition={spring}
            aria-label={p.title || KIND_LABEL[p.kind]}
            tabIndex={editing ? 0 : undefined}
            onKeyDown={(e) => keys(e, p)}
            onContextMenu={(e) => openContextMenu(e, menu(p))}
            className={cn(
              "group relative flex min-w-0 flex-col overflow-hidden rounded-lg bg-surface p-3 shadow-[0_0_0_1px_var(--color-line)] outline-none k-ring",
              editing && "shadow-[0_0_0_1px_var(--color-line-strong)]",
              active === p.id && "z-10 shadow-float",
            )}
            style={{ gridColumn: `${p.x + 1} / span ${p.w}`, gridRow: `${p.y + 1} / span ${p.h}` }}
          >
            <header
              onPointerDown={(e) => begin(e, p, "move")}
              onPointerMove={move}
              onPointerUp={end}
              onPointerCancel={end}
              onDoubleClick={() => editing && onEdit(p)}
              className={cn("mb-1.5 flex min-w-0 shrink-0 items-center gap-1.5", editing && "cursor-grab active:cursor-grabbing")}
            >
              <Icon size={13} className="shrink-0 text-fg-subtle" aria-hidden />
              <h3 className="min-w-0 flex-1 truncate text-xs font-medium text-fg-muted">{p.title || KIND_LABEL[p.kind]}</h3>
              {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- keeps the menu button from starting a drag */}
              <span onPointerDown={(e) => e.stopPropagation()} className={cn("transition-opacity duration-[calc(160ms*var(--k-dur,1))]", editing ? "opacity-100" : "opacity-0 group-hover:opacity-100 focus-within:opacity-100")}>
                <DropdownMenu align="end" entries={menu(p)} trigger={<IconButton label={`Panel actions: ${p.title}`} icon={Ellipsis} size="icon-sm" className="-my-1" />} />
              </span>
            </header>
            {/* keyed by kind: switching from "Show as" settles in with a spring instead of popping */}
            <motion.div key={`${p.kind} ${p.views?.join() ?? ""}`} initial={reduce ? false : { opacity: 0, scale: 0.98 }} animate={{ opacity: 1, scale: 1 }} transition={spring} className={cn("min-h-0 flex-1", editing && "pointer-events-none")}>
              {render(p)}
            </motion.div>
            {editing && (
              // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- Shift+arrows on the focused panel resize from the keyboard
              <span
                aria-hidden
                onPointerDown={(e) => begin(e, p, "resize")}
                onPointerMove={move}
                onPointerUp={end}
                onPointerCancel={end}
                className="absolute right-0.5 bottom-0.5 size-4 cursor-nwse-resize rounded-br-md bg-[linear-gradient(135deg,transparent_50%,var(--color-fg-subtle)_50%,var(--color-fg-subtle)_60%,transparent_60%,transparent_70%,var(--color-fg-subtle)_70%,var(--color-fg-subtle)_80%,transparent_80%)] opacity-60 hover:opacity-100"
              />
            )}
          </motion.section>
        );
      })}
    </div>
  );
}

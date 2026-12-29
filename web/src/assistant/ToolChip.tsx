// Tool calls (assistant panel and coding transcripts) as a stack of rows:
// [status] [what it did], one per line. A click expands a row to its input
// and result (the chevron turns down); right-click copies them. Once the
// model has answered, ToolStack folds the rows into one line,
// "12s · 5 tool calls", that expands back to the stack. Panels the assistant
// put on a dashboard stay visible under it, with Open dashboard and Undo (D156),
// and so do approval cards and suggested notes (AssistantCards, D158, D159).
// A running command's output streams into a terminal-styled block under its row.
import { useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { ArrowUpRight, Check, ChevronDown, ChevronRight, Copy, LayoutDashboard, Undo2, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { dashboardMention, mentionItem } from "./mention-menu";
import { dashboardsApi } from "@/dashboards/api";
import { dropDashboard, saveDashboard, toInput } from "@/dashboards/queries";
import { errText } from "@/traces/http";
import { Button } from "@/ui/button";
import { toast } from "@/ui/toast";
import { cn } from "@/lib/cn";
import { duration } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { copy } from "@/sandboxes/actions";
import { useSetting } from "@/settings/store";
import { useContextMenu } from "@/ui/context-menu";
import { SpinnerFill } from "@/ui/spinners";
import { ApprovalCards, NoteCards, WebSources } from "./AssistantCards";
import { panelAdded, preview, pretty, routerTryOf, toolLabel, waits, type PanelAdded, type ToolUI } from "./logic";

const rowClass =
  "k-ring group/tool flex w-full min-w-0 items-center gap-2 rounded-sm px-1.5 py-1 text-left text-[12.5px] text-fg-muted " +
  "transition-[background-color,color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:bg-tint/[0.05] hover:text-fg active:scale-[0.99]";

/** One tool call: a row that expands to its input and result. */
export function ToolChip({ t }: { t: ToolUI }) {
  const [open, setOpen] = useState(false);
  const n = useSetting("ui.assistant.tool_preview_chars");
  const spring = useSpring("bouncy");
  const menu = useContextMenu(() => [
    { kind: "item", label: open ? "Collapse" : "Show input and result", onSelect: () => setOpen((o) => !o) },
    { kind: "separator" },
    { kind: "item", label: "Copy input", icon: Copy, onSelect: () => copy(pretty(t.input), "Input") },
    { kind: "item", label: "Copy result", icon: Copy, disabled: t.result ? false : "No result yet", onSelect: () => copy(t.result ?? "", "Result") },
  ]);
  return (
    <motion.div layout="position" initial={{ opacity: 0, y: 4 }} animate={{ opacity: 1, y: 0 }} transition={spring} className="min-w-0">
      <button type="button" onClick={() => setOpen((o) => !o)} onContextMenu={menu} aria-expanded={open} title={t.name} className={cn(rowClass, t.isError && "text-crashed hover:text-crashed")}>
        <span className="grid size-4 shrink-0 place-items-center">
          {t.pending ? <SpinnerFill size={11} /> : t.isError ? <X size={12} strokeWidth={2.2} /> : <Check size={12} strokeWidth={2.2} className="text-live" />}
        </span>
        <span className="min-w-0 truncate">
          {toolLabel(t.name, t.input, waits(t.result))}
          {t.name === "try-router-rules" && routerTryOf(t.result) && <span className="text-fg-subtle"> · {routerTryOf(t.result)}</span>}
        </span>
        <ChevronDown
          size={13}
          aria-hidden
          className={cn(
            "shrink-0 text-fg-subtle transition-[rotate,opacity] duration-[calc(180ms*var(--k-dur,1))] ease-out",
            open ? "rotate-0 opacity-100" : "-rotate-90 opacity-0 group-hover/tool:opacity-100",
          )}
        />
      </button>
      <AnimatePresence initial={false}>
        {t.pending && !!t.output && !open && (
          // Live output of a command: the last lines, scrolled to the end; the whole result is in the expanded row once it ends.
          <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <pre
              ref={(el) => void (el && (el.scrollTop = el.scrollHeight))}
              aria-live="polite"
              className="mt-0.5 mb-1 ml-7 max-h-36 overflow-auto rounded-md border border-line bg-canvas p-2 font-mono text-[11px] leading-[1.45] whitespace-pre-wrap text-fg-muted"
            >
              {t.output}
            </pre>
          </motion.div>
        )}
      </AnimatePresence>
      {t.name === "web_search" && <WebSources t={t} />}
      <AnimatePresence initial={false}>
        {open && (
          <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <div className="mt-0.5 mb-1 ml-7 space-y-1.5 rounded-md border border-line bg-canvas p-2 font-mono text-[11px] leading-[1.45]">
              <div className="text-fg-subtle">{t.name}</div>
              <pre className="max-h-40 overflow-auto whitespace-pre-wrap text-fg-muted">{pretty(t.input)}</pre>
              {t.result !== undefined && (
                <pre className={cn("max-h-56 overflow-auto whitespace-pre-wrap", t.isError ? "text-crashed" : "text-fg")} title={t.result.length > n ? "Right-click to copy all of it" : undefined}>
                  {t.result.length > n * 8 ? preview(t.result, n * 8) : pretty(t.result)}
                </pre>
              )}
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </motion.div>
  );
}

/** A panel the assistant added: where it went, Open dashboard and Undo (which removes the panel, and the dashboard too when it was made for it and is empty). */
function PanelAddedRow({ a }: { a: PanelAdded }) {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const spring = useSpring("bouncy");
  const [undone, setUndone] = useState(false);
  const open = () => void navigate({ to: "/p/$projectId/dashboards/$dashboardId", params: { projectId: a.projectId, dashboardId: a.dashboardId }, search: {} });
  const undo = async () => {
    try {
      const d = await dashboardsApi.get(a.projectId, a.dashboardId);
      const rest = d.panels.filter((p) => p.id !== a.panelId);
      if (a.created && rest.length === 0) {
        await dashboardsApi.remove(a.projectId, d.id, d.name);
        dropDashboard(qc, a.projectId, d.id);
      } else if (rest.length !== d.panels.length) {
        await saveDashboard(qc, d, { ...toInput(d), panels: rest });
      }
      setUndone(true);
      toast({ tone: "success", title: `Removed “${a.title}”`, description: a.created && rest.length === 0 ? `“${d.name}” was made for it, so it went too.` : `From “${d.name}”.` });
    } catch (err) {
      toast({ tone: "danger", title: `Couldn't remove “${a.title}”`, description: `${errText(err)} Remove it from the dashboard's panel menu instead.` });
    }
  };
  const menu = useContextMenu(() => [
    { kind: "item", label: "Open dashboard", icon: ArrowUpRight, disabled: undone && a.created ? "The dashboard was removed" : false, onSelect: open },
    ...(undone && a.created ? [] : [mentionItem(dashboardMention(a.projectId, { id: a.dashboardId, name: a.dashboardName }))]),
    { kind: "item", label: "Undo", icon: Undo2, disabled: undone ? "Already removed" : false, onSelect: () => void undo() },
  ]);
  return (
    <motion.div
      layout="position"
      initial={{ opacity: 0, y: 4 }}
      animate={{ opacity: 1, y: 0 }}
      transition={spring}
      onContextMenu={menu}
      className="mt-1 flex min-w-0 items-center gap-2 rounded-md border border-line bg-canvas py-1 pr-1 pl-2 text-[12.5px]"
    >
      <LayoutDashboard size={13} aria-hidden className="shrink-0 text-fg-subtle" />
      <span className={cn("min-w-0 flex-1 truncate transition-[color,opacity] duration-[calc(160ms*var(--k-dur,1))] ease-out", undone ? "text-fg-subtle line-through opacity-70" : "text-fg-muted")}>
        {a.created ? "New dashboard " : "Added to "}
        <span className="text-fg">{a.dashboardName}</span>: {a.title}
      </span>
      {!(undone && a.created) && (
        <Button size="xs" variant="ghost" icon={ArrowUpRight} onClick={open}>
          Open dashboard
        </Button>
      )}
      {!undone && (
        <Button size="xs" variant="ghost" icon={Undo2} onClick={undo}>
          Undo
        </Button>
      )}
    </motion.div>
  );
}

/** The panels these calls added to dashboards. */
function PanelsAdded({ tools }: { tools: readonly ToolUI[] }) {
  const added = tools.flatMap((t) => {
    const a = panelAdded(t);
    return a ? [{ id: t.id, a }] : [];
  });
  return added.map(({ id, a }) => <PanelAddedRow key={id} a={a} />);
}

/** "12s · 5 tool calls · 1 failed" (time only when known). */
export function stackSummary(tools: readonly ToolUI[], tookMs?: number): string {
  const failed = tools.filter((t) => t.isError).length;
  return [tookMs ? duration(tookMs) : "", `${tools.length} tool ${tools.length === 1 ? "call" : "calls"}`, failed ? `${failed} failed` : ""].filter(Boolean).join(" · ");
}

type Where = { environmentId?: string; projectId?: string };

/** What stays visible under the rows, folded or not: panels added, approval cards, suggested notes. */
function Kept({ tools, where }: { tools: readonly ToolUI[]; where: Where }) {
  return (
    <>
      <PanelsAdded tools={tools} />
      <ApprovalCards tools={tools} where={where} />
      <NoteCards tools={tools} projectId={where.projectId} />
    </>
  );
}

/** The tool calls of one answer: live rows while it runs, one folded line once it's done. */
export function ToolStack({ tools, done, tookMs, where = {} }: { tools: readonly ToolUI[]; done: boolean; tookMs?: number; where?: Where }) {
  const [open, setOpen] = useState(false);
  const spring = useSpring("bouncy");
  const rows = (
    <div className="flex min-w-0 flex-col">
      {tools.map((t) => (
        <ToolChip key={t.id} t={t} />
      ))}
    </div>
  );
  if (!done)
    return (
      <div className="-mx-1.5">
        {rows}
        <Kept tools={tools} where={where} />
      </div>
    );
  return (
    <div className="-mx-1.5 min-w-0">
      <button type="button" onClick={() => setOpen((o) => !o)} aria-expanded={open} className={rowClass}>
        <ChevronRight
          size={13}
          aria-hidden
          className={cn("shrink-0 text-fg-subtle transition-[rotate] duration-[calc(180ms*var(--k-dur,1))] ease-out", open && "rotate-90")}
        />
        <span className="min-w-0 truncate tabular-nums">{stackSummary(tools, tookMs)}</span>
      </button>
      <AnimatePresence initial={false}>
        {open && (
          <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            {rows}
          </motion.div>
        )}
      </AnimatePresence>
      <Kept tools={tools} where={where} />
    </div>
  );
}

// Add the explorer's query to a dashboard as a panel (signal query): pick a
// custom dashboard or make a new one, name the panel, and it lands under the
// dashboard's last row in the view the explorer shows. From a saved query, the
// panel follows it by id (D280): a new text reaches the panel too.
import { useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { useRef, useState, type ComponentProps } from "react";
import { createDashboard, saveDashboard, toInput, useDashboards } from "@/dashboards/queries";
import { dashboardsApi } from "@/dashboards/api";
import { showAs } from "@/dashboards/logic";
import type { Panel } from "@/dashboards/types";
import { errText } from "@/traces/http";
import { useOpenKey } from "@/traces/parts";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { Select } from "@/ui/select";
import { toast } from "@/ui/toast";
import { graphsIn } from "./graphs";
import { graphTexts, guessViz } from "./lang";
import type { Viz } from "./ResultView";

const NEW = "__new__";

/** The panel kind for an explorer view. */
export function panelKind(viz: Viz): Panel["kind"] {
  switch (viz) {
    case "heatmap":
    case "histogram":
    case "bar":
    case "stacked":
    case "step":
    case "indexed":
    case "pie":
    case "table":
      return viz;
    case "number":
      return "stat";
    case "rows":
      return "logs";
  }
  return "line";
}

export function AddToDashboard(props: ComponentProps<typeof Body>) {
  return <Body key={useOpenKey(props.open)} {...props} />;
}

function Body({ open, onClose, projectId, query, savedQuery, viz, title: initialTitle }: { open: boolean; onClose(): void; projectId: string; query: string; savedQuery?: string; /** A view, or one per graph (graphs.ts vizList); undefined takes what fits. */ viz?: string; title: string }) {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const { data: list } = useDashboards(projectId);
  const custom = (list ?? []).filter((d) => !d.builtin);
  const [target, setTarget] = useState<string>(custom[0]?.id ?? NEW);
  const [name, setName] = useState("Requests");
  const [title, setTitle] = useState(initialTitle);
  const [error, setError] = useState<string | null>(null);
  const input = useRef<HTMLInputElement>(null);
  const submit = async () => {
    if (!title.trim()) return setError("Name the panel");
    const each = (viz ?? "").split(",") as (Viz | "")[];
    const kind = panelKind(each[0] || guessViz(query));
    const texts = graphTexts(query);
    // a graph without a view takes the panel's kind, so where that is no line the others say theirs
    const views = each.length > 1 ? each.map((v, i) => (v || kind !== "line" ? panelKind(v || guessViz(texts[i]?.[0] ?? "")) : ("" as const))) : showAs({ kind, signal: "query", query }, kind).views;
    const big = kind === "heatmap" || kind === "logs";
    // two more rows for each further graph, as the server and the assistant do (core/api/ops_dashboard_panel.go)
    const more = kind === "indexed" && !views ? 0 : 2 * (Math.max(each.length, graphsIn(query)) - 1);
    const panel = (y: number): Panel => ({ id: `pnl_${Math.random().toString(36).slice(2, 10)}`, title: title.trim(), kind, views, signal: "query", query, savedQuery, x: 0, y, w: big ? 12 : 6, h: Math.min(12, (big ? 4 : 3) + more) });
    try {
      let d;
      if (target === NEW) {
        if (!name.trim()) return setError("Name the new dashboard");
        d = await createDashboard(qc, projectId, { name: name.trim(), shared: false, range: "1h", panels: [panel(0)] });
      } else {
        const full = await dashboardsApi.get(projectId, target);
        const y = full.panels.reduce((m, p) => Math.max(m, p.y + p.h), 0);
        d = await saveDashboard(qc, full, { ...toInput(full), panels: [...full.panels, panel(y)] });
      }
      toast({
        tone: "success",
        title: `Added to “${d.name}”`,
        description: savedQuery ? "The panel follows the saved query: when it changes, the panel does too." : "The panel runs the same query, on the dashboard's range.",
        action: { label: "Open", onClick: () => void navigate({ to: "/p/$projectId/dashboards/$dashboardId", params: { projectId, dashboardId: d.id } }) },
      });
      onClose();
    } catch (err) {
      setError(errText(err));
    }
  };
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title="Add to dashboard"
      description="A panel that runs this query, shown the way the explorer shows it now."
      size="sm"
      initialFocus={input}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" onClick={submit}>
            Add panel
          </Button>
        </>
      }
    >
      <form
        className="flex flex-col gap-3"
        onSubmit={(e) => {
          e.preventDefault();
          void submit();
        }}
      >
        <Field label="Dashboard">
          <Select aria-label="Dashboard" value={target} onChange={setTarget} items={[...custom.map((d) => ({ value: d.id, label: d.name })), { value: NEW, label: "New dashboard…" }]} />
        </Field>
        {target === NEW && (
          <Field label="New dashboard's name" htmlFor="add-dash-name">
            <Input id="add-dash-name" value={name} maxLength={120} onChange={(e) => setName(e.target.value)} />
          </Field>
        )}
        <Field label="Panel title" htmlFor="add-panel-title" error={error}>
          <Input id="add-panel-title" ref={input} value={title} maxLength={120} onChange={(e) => (setTitle(e.target.value), setError(null))} />
        </Field>
      </form>
    </Dialog>
  );
}

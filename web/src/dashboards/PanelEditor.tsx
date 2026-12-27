// The panel editor: what a panel shows (kind, signal, query, aggregate,
// group by, unit, colour) with a live preview that updates as you type.
import { motion } from "motion/react";
import { useDeferredValue, useId, useState, type ComponentProps, type ReactNode } from "react";
import { useOpenKey } from "@/traces/parts";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { rovingKeys } from "@/ui/roving";
import { Tip } from "@/ui/tooltip";
import { graphTexts, guessViz, readCompare } from "@/explorer/lang";
import { QueryField } from "@/explorer/QueryField";
import { parsePalette, useObsSetting } from "@/traces/settings";
import { AutocompleteInput } from "@/ui/autocomplete";
import { Button } from "@/ui/button";
import { Sheet } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { kindIcon } from "./kinds";
import { KINDS as KIND_ORDER, newPanel, showAs, signalsFor, switchKinds, UNITS } from "./logic";
import type { Panel, PanelKind, Signal, Unit } from "./types";

const SHORT: Record<PanelKind, string> = { line: "Line", area: "Area", bar: "Bar", stacked: "Stacked", step: "Step", indexed: "Indexed", pie: "Donut", table: "Table", stat: "Stat", logs: "Logs", traces: "Traces", heatmap: "Heatmap", histogram: "Histogram" };
/** What each kind is for, on hover (Grafana's and Datadog's visualization guides, docs in the commit). */
const WHAT: Record<PanelKind, string> = {
  line: "Trends over time; best for comparing a few series",
  area: "One total over time, with weight under the line",
  bar: "Counts per time bucket",
  stacked: "Parts of a whole over time: each series on top of the last",
  step: "Values that jump between levels: replicas, limits, counts",
  indexed: "Every line starts at 100: compares the form of lines with different units",
  pie: "Each series' share of the whole. Counts add up over the range; other units read now",
  table: "Each series' now, average and max, sortable",
  stat: "One big number with a sparkline",
  logs: "Matching log lines",
  traces: "Matching traces",
  heatmap: "A latency distribution over time",
  histogram: "A latency distribution",
};
const KINDS = KIND_ORDER.map((value) => ({ value, label: SHORT[value], icon: kindIcon[value], title: WHAT[value] }));
const SIGNALS: Signal[] = ["metrics", "logs", "traces", "query"];

const PLACEHOLDER: Record<Signal, string> = { metrics: "cpu service=…", logs: "level>=error \"timed out\"", traces: "name=GET status=error", query: "http rollup histogram(total_duration) | p95" };
const HINT: Record<Signal, string> = {
  metrics: "The metric name first (cpu, memory, net_rx_bps, net_tx_bps, io_write_bps, oom_kills), then label filters.",
  logs: "A log filter: level>=error, service=…, \"quoted words\". Charts count matching lines.",
  traces: "A span filter: name=…, @http.route=/orders, status=error, kind=server.",
  query: "A kQL query, like in the Metrics explorer. Several graphs: metric cpu ; metric memory. Heatmap and histogram panels need a histogram rollup.",
};
const UNIT_LABEL: Record<Unit, string> = { none: "Number", count: "Count", percent: "Percent", bytes: "Bytes", bps: "Bytes per second", ms: "Milliseconds", s: "Seconds", cores: "CPU cores" };

export function PanelEditor(props: ComponentProps<typeof PanelEditorBody>) {
  return <PanelEditorBody key={useOpenKey(props.open)} {...props} />;
}

function PanelEditorBody({ panel, open, onClose, onSave, preview, projectId, envId }: { panel: Panel | null; open: boolean; onClose: () => void; onSave: (p: Panel) => void; preview: (p: Panel) => ReactNode; projectId: string; envId?: string }) {
  const [p, setP] = useState<Panel>(() => panel ?? { ...newPanel(), x: 0, y: 0 });
  const palette = parsePalette(useObsSetting("ui.dashboards.palette"));
  const set = (patch: Partial<Panel>) => setP((x) => ({ ...x, ...patch }));
  const setKind = (kind: PanelKind) => {
    const sigs = signalsFor(kind);
    if (sigs.includes(p.signal)) return setP((x) => showAs(x, kind));
    // A kind that needs a different signal starts from that kind's example query.
    const { signal, query } = newPanel(kind);
    set({ kind, signal, query, views: undefined });
  };
  const metricsQueryBad = p.signal === "metrics" && (!p.query.trim() || p.query.trim().split(/\s+/)[0]!.includes("="));
  const shown = useDeferredValue(p);
  const graphs = p.signal === "query" ? graphTexts(p.query) : [];
  const setView = (i: number, v: PanelKind | "") => {
    const views = graphs.map((_, k) => (k === i ? v : (p.views?.[k] ?? "")));
    set({ views: views.some(Boolean) ? views : undefined });
  };
  const chart = p.kind !== "logs" && p.kind !== "traces";

  return (
    <Sheet
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={panel?.title ? `Edit “${panel.title}”` : "Panel"}
      description="Changes show in the preview right away. Save the dashboard to keep them."
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" disabled={metricsQueryBad} onClick={() => onSave({ ...p, title: p.title.trim() })}>
            Apply
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-1">
        <div className="mb-3 h-44 rounded-md bg-surface p-3 shadow-[0_0_0_1px_var(--color-line)]">{!metricsQueryBad && open ? preview(shown) : <p className="grid h-full place-items-center text-2xs text-fg-subtle">Start the query with a metric name to see a preview.</p>}</div>
        <Field label="Title" htmlFor="pnl-title">
          <Input id="pnl-title" value={p.title} maxLength={120} onChange={(e) => set({ title: e.target.value })} placeholder="CPU by service" />
        </Field>
        <Field label="Show as">
          <KindPicker value={p.kind} onChange={setKind} />
        </Field>
        <Field label="Data" hint={p.kind === "traces" ? "A traces panel lists traces." : p.signal === "query" ? "Query panels take their unit and colours from the result." : undefined}>
          <Segmented
            aria-label="Signal"
            value={p.signal}
            onChange={(signal) => set({ signal })}
            size="sm"
            items={SIGNALS.map((s) => ({ value: s, label: s[0]!.toUpperCase() + s.slice(1), disabled: signalsFor(p.kind).includes(s) ? undefined : `A ${p.kind} panel needs ${signalsFor(p.kind)[0]}` }))}
          />
        </Field>
        <Field label="Query" htmlFor="pnl-q" hint={HINT[p.signal]} error={metricsQueryBad ? "Start with the metric name, like: cpu service=…" : undefined}>
          {p.signal === "query" ? (
            <QueryField projectId={projectId} envId={envId} value={p.query} onChange={(query) => set({ query })} placeholder={PLACEHOLDER.query} />
          ) : (
            <Input id="pnl-q" mono value={p.query} onChange={(e) => set({ query: e.target.value })} placeholder={PLACEHOLDER[p.signal]} spellCheck={false} />
          )}
        </Field>
        {graphs.length > 1 && (
          <Field label="Each graph" hint="The graphs share the panel's height, on one time axis.">
            <div className="flex flex-col gap-1.5">
              {graphs.map((g, i) => {
                const name = /\bas\s+"([^"]+)"/i.exec(g[0]!)?.[1] ?? readCompare(g[0]!).bare;
                const guess = guessViz(g[0]!);
                const fits: PanelKind[] = guess === "rows" ? ["logs"] : guess === "heatmap" ? switchKinds("heatmap") : switchKinds("line");
                return (
                  <div key={i} className="flex items-center gap-2">
                    <span className="min-w-0 flex-1 truncate font-mono text-2xs text-fg-muted" title={g.join(" & ")}>
                      {name}
                    </span>
                    <Select aria-label={`Show ${name} as`} className="w-36" value={p.views?.[i] ?? ""} onChange={(v) => setView(i, v)} items={[{ value: "" as PanelKind | "", label: "Like the panel" }, ...fits.map((k) => ({ value: k, label: SHORT[k] }))]} />
                  </div>
                );
              })}
            </div>
          </Field>
        )}
        {p.signal === "metrics" && chart && (
          <div className="grid grid-cols-2 gap-3">
            <Field label="Combine series">
              <Select
                aria-label="Aggregate"
                value={p.aggregate ?? "sum"}
                onChange={(aggregate) => set({ aggregate })}
                items={[
                  { value: "sum", label: "Sum" },
                  { value: "avg", label: "Average" },
                  { value: "max", label: "Max" },
                  { value: "min", label: "Min" },
                  { value: "none", label: "Keep every series" },
                ]}
              />
            </Field>
            <Field label="One line per" htmlFor="pnl-group" hint="Empty: one line">
              <AutocompleteInput id="pnl-group" value={p.groupBy ?? ""} onChange={(groupBy) => set({ groupBy })} items={["service", "replica", "environment"]} placeholder="service" />
            </Field>
          </div>
        )}
        {chart && p.signal !== "query" && (
          <Field label="Unit">
            <Select aria-label="Unit" value={p.unit ?? "none"} onChange={(unit) => set({ unit })} items={UNITS.map((u) => ({ value: u, label: UNIT_LABEL[u] }))} />
          </Field>
        )}
        {chart && p.signal !== "query" && (
          <Field label="Colour" hint={p.groupBy ? "With several lines, the first takes this colour and the rest follow the palette." : undefined}>
            <div role="radiogroup" aria-label="Colour" className="flex flex-wrap items-center gap-1.5">
              <Swatch label="Automatic" bg={`conic-gradient(${palette.map((c) => c.hex).join(",")})`} on={!p.color} onPick={() => set({ color: undefined })} />
              {palette.map((c) => (
                <Swatch key={c.name} label={c.name} bg={c.hex} on={p.color === c.name} onPick={() => set({ color: c.name })} />
              ))}
            </div>
          </Field>
        )}
      </div>
    </Sheet>
  );
}

/** Every panel kind as a tile, six to a row; the highlight springs to the picked one. Arrow keys move it. */
function KindPicker({ value, onChange }: { value: PanelKind; onChange: (k: PanelKind) => void }) {
  const id = useId();
  const spring = useSpring("snappy");
  return (
    <div role="radiogroup" aria-label="Panel kind" tabIndex={-1} onKeyDown={(e) => rovingKeys(e, KINDS, value, onChange)} className="grid grid-cols-7 gap-0.5 rounded-lg bg-surface p-0.5 shadow-[0_0_0_1px_var(--color-line)]">
      {KINDS.map((k) => {
        const on = k.value === value;
        const Icon = k.icon;
        return (
          <Tip key={k.value} content={k.title} side="bottom">
            <button
              type="button"
              // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- the APG radio-group pattern on buttons, like Segmented
              role="radio"
              aria-checked={on}
              tabIndex={on ? 0 : -1}
              onClick={() => !on && onChange(k.value)}
              className={cn(
                "relative isolate flex h-12 flex-col items-center justify-center gap-1 rounded-md text-2xs font-medium outline-none select-none k-ring",
                "transition-[color,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out active:scale-[0.96]",
                on ? "text-fg" : "text-fg-subtle hover:text-fg-muted",
              )}
            >
              {on && <motion.span layoutId={`kind-${id}`} transition={spring} className="absolute inset-0 -z-10 rounded-md bg-surface-3 shadow-[0_1px_0_#ffffff0d_inset]" />}
              <Icon aria-hidden size={15} strokeWidth={1.9} />
              {k.label}
            </button>
          </Tip>
        );
      })}
    </div>
  );
}

function Swatch({ label, bg, on, onPick }: { label: string; bg: string; on: boolean; onPick: () => void }) {
  return (
    <button
      type="button"
      // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a colour radio; the APG radio pattern on buttons
      role="radio"
      aria-checked={on}
      aria-label={label}
      title={label}
      onClick={onPick}
      className={cn(
        "grid size-6 place-items-center rounded-full outline-none k-ring transition-[scale,box-shadow] duration-[calc(180ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.36,0.64,1)] active:scale-90",
        on ? "scale-110 shadow-[0_0_0_2px_var(--color-surface-2),0_0_0_3.5px_var(--color-fg)]" : "hover:scale-105",
      )}
      style={{ background: bg }}
    />
  );
}

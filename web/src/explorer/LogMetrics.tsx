// Log-based metrics (D213, D282): Create metric turns a logs{…} or http{…}
// filter into kild_log_<name>, counted or summed per interval from each line
// as it arrives, split by up to queries.metrics.max_labels fields. The preview
// reads the last queries.metrics.preview_range of logs the same way, so the
// series count and the chart show what the metric would have been. Like
// Datadog's and Google Cloud's log-based metrics, it counts from creation
// on; there is no backfill. The list dialog shows each metric's health.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Activity, Copy, Ellipsis, LineChart, Trash2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type ComponentProps } from "react";
import { ApiError } from "@/api/api";
import { useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { errText } from "@/traces/http";
import { useOpenKey } from "@/traces/parts";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { openContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { DropdownMenu } from "@/ui/dropdown";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerScan } from "@/ui/spinners";
import { toast } from "@/ui/toast";
import { normalize, type Diagnostic } from "./api";
import { ResultView, vizFor } from "./ResultView";
import { savedApi, sk, useLogMetrics, type LogMetricView } from "./saved";

const PREFIX = "kild_log_";

/** The query that charts a log metric per environment. */
export const chartQuery = (stored: string) => `metric ${stored} rollup sum by environment`;

/** A name the server would take: lowercase letters, digits and _, from a query's or saved query's name. */
export function metricName(from: string): string {
  const n = from
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "_")
    .replace(/^[^a-z]+|_+$/g, "")
    .slice(0, 40);
  return n.startsWith("kild_") ? n.slice(5) : n;
}

const splitLabels = (s: string) =>
  s
    .split(/[\s,]+/)
    .map((x) => x.trim())
    .filter(Boolean);

export function CreateMetric(props: ComponentProps<typeof CreateBody>) {
  return <CreateBody key={useOpenKey(props.open)} {...props} />;
}

function CreateBody({
  open,
  onClose,
  projectId,
  envId,
  query,
  title,
  savedQuery,
  onChart,
}: {
  open: boolean;
  onClose(): void;
  projectId: string;
  envId: string;
  query: string;
  title: string;
  savedQuery?: string;
  onChart(q: string): void;
}) {
  const qc = useQueryClient();
  const spring = useSpring("snappy");
  const delay = useSetting("ui.query.check_delay");
  const [name, setName] = useState(() => metricName(title));
  const [mode, setMode] = useState<"count" | "sum">("count");
  const [field, setField] = useState("");
  const [labels, setLabels] = useState("");
  const [error, setError] = useState<{ name?: string; field?: string; labels?: string; query?: string }>({});
  const nameRef = useRef<HTMLInputElement>(null);

  // The preview follows the form once typing pauses.
  const spec = { query, field: mode === "sum" ? field.trim() : "", labels: splitLabels(labels) };
  const key = JSON.stringify(spec);
  const [settled, setSettled] = useState(key);
  useEffect(() => {
    const t = setTimeout(() => setSettled(key), delay);
    return () => clearTimeout(t);
  }, [key, delay]);
  const preview = useQuery({
    queryKey: ["queries", "metric-preview", projectId, envId, settled],
    queryFn: () => savedApi.preview(projectId, { ...(JSON.parse(settled) as typeof spec), environment: envId }),
    enabled: open && !(mode === "sum" && !field.trim()),
    retry: false,
    staleTime: 30_000,
  });
  const p = preview.data;
  const r = p ? normalize(p.result) : undefined;
  const why = preview.error ? problemText(preview.error) : null;

  const submit = async () => {
    const n = name.trim();
    if (!n) return setError({ name: "Name it: the series is stored as kild_log_<name>" });
    if (mode === "sum" && !field.trim()) return setError({ field: "Name the numeric field to sum, like @duration_ms" });
    try {
      const m = await savedApi.createMetric(projectId, { name: n, query, field: spec.field, labels: spec.labels, savedQuery });
      void qc.invalidateQueries({ queryKey: sk.metrics(projectId) });
      toast({
        tone: "success",
        title: `Created ${m.stored}`,
        description: "It counts lines from now on; the chart fills in each interval.",
        action: { label: "Chart it", onClick: () => onChart(chartQuery(m.stored)) },
      });
      onClose();
    } catch (err) {
      const text = problemText(err);
      const d = diagOf(err);
      setError(d?.message.startsWith("the field") ? { field: text } : d?.message.startsWith("the label") ? { labels: text } : err instanceof ApiError && err.code === "conflict" ? { name: text } : { query: text });
    }
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title="Create metric from logs"
      description="Counts the matching lines (or sums a field) each interval, as they arrive. It starts now: older lines are not counted."
      size="md"
      initialFocus={nameRef}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" icon={Activity} onClick={submit}>
            Create metric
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
        <Field label="Lines" error={error.query}>
          <code className="block truncate rounded-md bg-surface-2 px-2 py-1.5 font-mono text-2xs text-fg-muted" title={query}>
            {query}
          </code>
        </Field>
        <Field label="Name" htmlFor="lm-name" error={error.name} hint={`Stored and queried as ${PREFIX}${name.trim() || "<name>"}`}>
          <Input id="lm-name" ref={nameRef} mono value={name} maxLength={63} onChange={(e) => (setName(e.target.value), setError({}))} />
        </Field>
        <div className="grid grid-cols-[auto_1fr] items-start gap-3">
          <Field label="Value">
            <Segmented<"count" | "sum">
              aria-label="Value"
              size="sm"
              value={mode}
              onChange={(v) => (setMode(v), setError({}))}
              items={[
                { value: "count", label: "Count lines" },
                { value: "sum", label: "Number from field" },
              ]}
            />
          </Field>
          {/* the field input keeps its space when hidden, so switching never moves the labels row */}
          <Field label="Field" htmlFor="lm-field" error={error.field} className={mode === "count" ? "invisible" : undefined}>
            <Input id="lm-field" mono placeholder="@duration_ms" value={field} onChange={(e) => (setField(e.target.value), setError({}))} disabled={mode === "count"} />
          </Field>
        </div>
        <Field label="Split by" htmlFor="lm-labels" error={error.labels} hint="Up to 3 fields, like level or @user.tier; environment is always one. Keep to fields with few values.">
          <Input id="lm-labels" mono placeholder="level, service" value={labels} onChange={(e) => (setLabels(e.target.value), setError({}))} />
        </Field>

        <div className="flex min-h-5 items-center gap-2 text-2xs text-fg-subtle tabular-nums">
          {preview.isFetching && <SpinnerScan size={12} />}
          {p ? (
            <span className={p.series > p.maxSeries ? "text-[var(--color-warning)]" : undefined}>
              {p.series} {p.series === 1 ? "series" : "series"} in the last {Math.round(p.rangeMs / 60000)} min
              {p.series > p.maxSeries && ` · over the cap of ${p.maxSeries}: the rest go to (other). Split by fewer or calmer fields.`}
            </span>
          ) : why ? (
            <span className="text-danger">{why}</span>
          ) : (
            <span>Reading the logs…</span>
          )}
        </div>
        <div className="h-36 rounded-md bg-surface p-2 shadow-[0_0_0_1px_var(--color-line)]">
          <AnimatePresence initial={false} mode="wait">
            {r ? (
              <motion.div key="chart" className="h-full" initial={{ opacity: 0 }} animate={{ opacity: preview.isFetching ? 0.6 : 1 }} exit={{ opacity: 0 }} transition={spring}>
                <ResultView r={r} viz={vizFor(r.kind)[0]!} lines={[]} names={{}} height={128} />
              </motion.div>
            ) : (
              <Skeleton key="skeleton" className="h-full w-full rounded-sm" />
            )}
          </AnimatePresence>
        </div>
      </form>
    </Dialog>
  );
}

const diagOf = (e: unknown): Diagnostic | undefined => (e instanceof ApiError ? (e.problem?.diagnostics as Diagnostic[] | undefined)?.[0] : undefined);

/** A refused query: what, why and the fix, from the first diagnostic; anything else as the server said it. */
function problemText(e: unknown): string {
  const d = diagOf(e);
  if (!d) return errText(e);
  return [d.message, d.why, d.fix].filter(Boolean).join(". ");
}

export function LogMetricsDialog(props: ComponentProps<typeof ListBody>) {
  return <ListBody key={useOpenKey(props.open)} {...props} />;
}

function ListBody({ open, onClose, projectId, onChart }: { open: boolean; onClose(): void; projectId: string; onChart(q: string): void }) {
  const qc = useQueryClient();
  const { data, isPending, error } = useLogMetrics(projectId, open);
  const remove = async (m: LogMetricView) => {
    const ok = await confirm({
      title: `Delete ${m.stored}?`,
      body: "It stops counting now. Its past points stay until metrics retention removes them; charts and monitors that read it show no new data.",
      confirmLabel: "Delete metric",
      danger: true,
      typeToConfirm: m.name,
    });
    if (!ok) return;
    try {
      await savedApi.removeMetric(projectId, m.id, m.name);
      void qc.invalidateQueries({ queryKey: sk.metrics(projectId) });
      toast({ tone: "success", title: `Deleted ${m.stored}` });
    } catch (err) {
      toast({ tone: "danger", title: `Couldn't delete ${m.stored}`, description: errText(err) });
    }
  };
  const menu = (m: LogMetricView) => [
    { kind: "item" as const, label: "Chart it", icon: LineChart, onSelect: () => (onChart(chartQuery(m.stored)), onClose()) },
    { kind: "item" as const, label: "Copy name", icon: Copy, onSelect: () => void copy(m.stored, "the name") },
    { kind: "separator" as const },
    { kind: "item" as const, label: "Delete…", icon: Trash2, danger: true, onSelect: () => void remove(m) },
  ];
  return (
    <Dialog open={open} onOpenChange={(o) => !o && onClose()} title="Log metrics" description="Metrics counted from this project's logs as they arrive. Click one to chart it." size="lg">
      {error ? (
        <p role="alert" className="text-xs text-danger">
          {errText(error)}
        </p>
      ) : isPending ? (
        <div className="flex flex-col gap-1.5">
          {[0, 1, 2].map((i) => (
            <Skeleton key={i} className="h-10 w-full rounded-md" />
          ))}
        </div>
      ) : !data?.length ? (
        <p className="text-xs text-fg-muted">None yet. Right-click a saved query, or open the explorer's menu on a logs query, and pick Create metric.</p>
      ) : (
        <ul className="flex flex-col divide-y divide-line">
          {data.map((m) => (
            <li key={m.id} className="flex items-center gap-1">
              <button
                type="button"
                onClick={() => (onChart(chartQuery(m.stored)), onClose())}
                onContextMenu={(e) => openContextMenu(e, menu(m))}
                className="flex min-w-0 flex-1 cursor-pointer flex-col gap-0.5 rounded-sm px-2 py-2 text-left transition-[background-color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:bg-surface-2 active:scale-[0.99]"
              >
                <span className="flex items-baseline gap-2">
                  <span className="font-mono text-xs text-fg">{m.stored}</span>
                  <span className="truncate font-mono text-2xs text-fg-subtle">{m.query}</span>
                </span>
                <span className="text-2xs text-fg-subtle tabular-nums">
                  {m.field ? `sum of ${m.field}` : "count"}
                  {m.labels?.length ? ` by ${m.labels.join(", ")}` : ""} · {m.status.lines} lines since start · {m.status.series} series
                  {m.status.capped && <span className="text-[var(--color-warning)]"> · capped: new combinations go to (other)</span>}
                  {m.status.invalid > 0 && <span className="text-[var(--color-warning)]"> · {m.status.invalid} lines without a number in {m.field}</span>}
                  {m.status.error && <span className="text-danger"> · {m.status.error}</span>}
                  {m.changes?.length ? ` · ${m.changes.length} edits` : ""}
                </span>
              </button>
              <DropdownMenu align="end" entries={menu(m)} trigger={<IconButton label={`Actions for ${m.stored}`} icon={Ellipsis} size="icon-sm" />} />
            </li>
          ))}
        </ul>
      )}
    </Dialog>
  );
}

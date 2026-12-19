// The monitor editor: kind (metric, logs, absence, uptime), its query or
// URL, the condition, timing (Prometheus' for / keep_firing_for, Alertmanager's
// repeat), scope and severity, with Test: the server evaluates the unsaved
// rule once and says what it saw and whether it would fire.
import { useQueryClient } from "@tanstack/react-query";
import { Activity, CalendarClock, CircleAlert, CircleCheck, FlaskConical, Globe, ScrollText, SearchX, Sigma } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useMemo, useState, type ComponentProps, type ReactNode } from "react";
import { useOpenKey } from "@/traces/parts";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { fmtValue } from "@/dashboards/logic";
import { errText } from "@/traces/http";
import type { Environment, Resource } from "@/api/types";
import { Button } from "@/ui/button";
import { Sheet } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { AutocompleteInput } from "@/ui/autocomplete";
import { Switch } from "@/ui/switch";
import { CronFields } from "@/cronmon/CronFields";
import { monitorsApi } from "./api";
import { blank, changeKind, describe, draftErrors, fmtSeconds, parseSeconds, toInput, unitOf } from "./logic";
import { saveMonitor } from "./queries";
import { QueryField } from "@/explorer/QueryField";
import type { CheckResult, Monitor, MonitorInput, MonitorKind } from "./types";

const KINDS: { value: MonitorKind; label: string; icon: typeof Activity; title: string }[] = [
  { value: "metric", label: "Metric", icon: Activity, title: "A threshold on a metric: CPU, memory, network, disk" },
  { value: "logs", label: "Logs", icon: ScrollText, title: "Too many matching log lines in the window" },
  { value: "absence", label: "Absence", icon: SearchX, title: "Fires when data stops arriving" },
  { value: "uptime", label: "Uptime", icon: Globe, title: "An HTTP check from the Kild server" },
  { value: "cron", label: "Cron job", icon: CalendarClock, title: "A scheduled job: missed, late, failed or too-long runs" },
  { value: "query", label: "Query", icon: Sigma, title: "A threshold on any telemetry query: p95 latency, 5xx share, errors per second" },
];

export function MonitorEditor(props: ComponentProps<typeof MonitorEditorBody>) {
  return <MonitorEditorBody key={useOpenKey(props.open)} {...props} />;
}

// Built-in metric names (the same list the metrics query API documents).
const METRICS = ["cpu", "memory", "memory_limit", "net_rx_bps", "net_tx_bps", "io_read_bps", "io_write_bps", "pids", "oom_kills", "uptime_up", "uptime_latency_ms"];
const LOG_FILTERS = ["level>=error", "level>=warn", '"timed out"', '"connection reset"'];

/** Whole-query suggestions: the popup filters by what is typed, so "cpu ser" finds "cpu service=api". */
function querySuggestions(resources: Resource[]) {
  const services = resources.map((r) => `service=${r.name}`);
  return {
    metric: [...METRICS, ...METRICS.slice(0, 3).flatMap((m) => services.map((s) => `${m} ${s}`))],
    log: [...LOG_FILTERS, ...services, ...services.map((s) => `level>=error ${s}`)],
  };
}

function MonitorEditorBody({
  projectId,
  open,
  monitor,
  preset,
  envs,
  resources,
  onClose,
  onSaved,
}: {
  projectId: string;
  open: boolean;
  /** null: a new monitor. */
  monitor: Monitor | null;
  preset?: MonitorInput;
  envs: Environment[];
  resources: Resource[];
  onClose: () => void;
  onSaved: (m: Monitor) => void;
}) {
  const qc = useQueryClient();
  const { metric: metricSuggestions, log: logSuggestions } = useMemo(() => querySuggestions(resources), [resources]);
  const [d, setD] = useState<MonitorInput>(() => (monitor ? toInput(monitor) : (preset ?? blank("metric"))));
  const [raw, setRaw] = useState<Record<string, string>>(() => ({ windowSeconds: fmtSeconds(d.windowSeconds), intervalSeconds: fmtSeconds(d.intervalSeconds), forSeconds: fmtSeconds(d.forSeconds), keepFiringForSeconds: fmtSeconds(d.keepFiringForSeconds) }));
  const [test, setTest] = useState<{ r?: CheckResult; error?: string; at: number } | null>(null);
  const [saveErr, setSaveErr] = useState<string | null>(null);
  const [touched, setTouched] = useState(false);
  const set = (patch: Partial<MonitorInput>) => setD((x) => ({ ...x, ...patch }));
  const dur = (k: "windowSeconds" | "intervalSeconds" | "forSeconds" | "keepFiringForSeconds") => ({
    value: raw[k] ?? "",
    onChange: (e: { target: { value: string } }) => {
      setRaw((r) => ({ ...r, [k]: e.target.value }));
      set({ [k]: parseSeconds(e.target.value) });
    },
  });
  const errs = draftErrors(d);
  const valid = !Object.keys(errs).length;
  const show = (k: keyof MonitorInput) => (touched ? errs[k] : undefined);
  const unit = unitOf(d);

  const runTest = async () => {
    setTouched(true);
    if (!valid) return;
    try {
      setTest({ r: await monitorsApi.test(projectId, d), at: Date.now() });
    } catch (err) {
      setTest({ error: errText(err), at: Date.now() });
    }
  };
  const save = async () => {
    setTouched(true);
    if (!valid) return;
    try {
      onSaved(await saveMonitor(qc, projectId, monitor?.id ?? null, d));
    } catch (err) {
      setSaveErr(errText(err));
    }
  };
  const svcItems = [{ value: "", label: "Whole project" }, ...resources.map((r) => ({ value: r.id, label: r.name }))];

  return (
    <Sheet
      open={open}
      onOpenChange={(o) => !o && onClose()}
      title={monitor ? `Edit “${monitor.name}”` : "New monitor"}
      description={describe(d)}
      footer={
        <>
          {saveErr && (
            <p role="alert" className="mr-auto line-clamp-3 max-w-[60%] text-2xs text-pretty text-danger">
              {saveErr}
            </p>
          )}
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button icon={FlaskConical} onClick={runTest}>
            Test
          </Button>
          <Button variant="primary" onClick={save}>
            {monitor ? "Save" : "Create monitor"}
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-1">
        <Field label="Name" htmlFor="mon-name" error={show("name")}>
          <Input id="mon-name" value={d.name} maxLength={120} onChange={(e) => set({ name: e.target.value })} placeholder="API error spike" />
        </Field>
        <Field label="Watch">
          <Segmented aria-label="Kind" value={d.kind} onChange={(k) => (setD(changeKind(d, k)), setTest(null))} items={KINDS} size="sm" />
        </Field>

        {d.kind === "cron" ? (
          <CronFields projectId={projectId} monitorId={monitor?.id ?? null} d={d} set={set} resources={resources} touched={touched} />
        ) : d.kind === "uptime" ? (
          <>
            <div className="grid grid-cols-[96px_1fr] gap-2">
              <Field label="Method">
                <Select className="w-full min-w-0" aria-label="Method" value={d.method ?? "GET"} onChange={(method) => set({ method })} items={["GET", "HEAD", "POST"].map((m) => ({ value: m as "GET", label: m }))} />
              </Field>
              <Field label="URL" htmlFor="mon-url" error={show("url")} hint="Checked from the Kild server">
                <Input id="mon-url" mono value={d.url ?? ""} onChange={(e) => set({ url: e.target.value })} placeholder="https://example.com/health" spellCheck={false} />
              </Field>
            </div>
            <div className="grid grid-cols-3 gap-2">
              <Field label="Accepted status" htmlFor="mon-status" hint="200-399 or 200,204">
                <Input id="mon-status" mono value={d.expectStatus ?? ""} onChange={(e) => set({ expectStatus: e.target.value })} placeholder="200-399" />
              </Field>
              <Field label="Body contains" htmlFor="mon-kw" hint="Optional">
                <Input id="mon-kw" value={d.keyword ?? ""} onChange={(e) => set({ keyword: e.target.value || undefined })} placeholder="ok" />
              </Field>
              <Field label="Slowest, ms" htmlFor="mon-slow" hint="0: any">
                <Input id="mon-slow" mono inputMode="numeric" value={d.threshold ?? ""} onChange={(e) => set({ threshold: Number(e.target.value) || undefined })} placeholder="2000" />
              </Field>
            </div>
          </>
        ) : (
          <>
            {d.kind === "absence" && (
              <Field label="Data">
                <Segmented aria-label="Signal" size="sm" value={d.signal ?? "metrics"} onChange={(signal) => set({ signal })} items={[{ value: "metrics", label: "Metrics" }, { value: "logs", label: "Logs" }]} />
              </Field>
            )}
            <Field
              label="Query"
              htmlFor="mon-q"
              error={show("query")}
              hint={
                d.kind === "query"
                  ? "Run over the window; each series must give a number: http rollup histogram(total_duration) | p95"
                  : d.kind === "logs" || d.signal === "logs"
                    ? "A log filter: level>=error, \"timed out\", service=…"
                    : "The metric name, then filters: cpu, memory service=…, net_tx_bps"
              }
            >
              {d.kind === "query" ? (
                <QueryField projectId={projectId} envId={d.environmentId} value={d.query ?? ""} onChange={(query) => set({ query })} services={resources.map((r) => r.name)} />
              ) : (
                <AutocompleteInput id="mon-q" mono value={d.query ?? ""} onChange={(query) => set({ query })} items={d.kind === "logs" || d.signal === "logs" ? logSuggestions : metricSuggestions} />
              )}
            </Field>
            {d.kind !== "absence" && (
              <div className="grid grid-cols-[1fr_76px_1fr] gap-2">
                {d.kind === "query" ? (
                  <Field label="Value">
                    <div className="flex h-8 items-center text-xs text-fg-muted">the query over the window</div>
                  </Field>
                ) : d.kind === "metric" ? (
                  <Field label="Reduce each series by">
                    <Select
                      className="w-full min-w-0" aria-label="Aggregate"
                      value={d.aggregate ?? "avg"}
                      onChange={(aggregate) => set({ aggregate })}
                      items={[
                        { value: "avg", label: "Average" },
                        { value: "max", label: "Max" },
                        { value: "min", label: "Min" },
                        { value: "sum", label: "Sum" },
                        { value: "last", label: "Last value" },
                      ]}
                    />
                  </Field>
                ) : (
                  <Field label="Lines in the window">
                    <div className="flex h-8 items-center text-xs text-fg-muted">matching lines</div>
                  </Field>
                )}
                <Field label="Is">
                  <Select className="w-full min-w-0" aria-label="Comparison" value={d.op ?? ">"} onChange={(op) => set({ op })} items={([">", ">=", "<", "<=", "==", "!="] as const).map((o) => ({ value: o, label: o }))} />
                </Field>
                <Field label="Threshold" htmlFor="mon-thr" hint={d.threshold !== undefined && unit !== "none" ? fmtValue(d.threshold, unit) : undefined}>
                  <Input id="mon-thr" mono inputMode="decimal" value={d.threshold ?? ""} onChange={(e) => set({ threshold: e.target.value === "" ? undefined : Number(e.target.value) })} />
                </Field>
              </div>
            )}
            {(d.kind === "metric" || d.kind === "query") && (
              <div className="grid grid-cols-2 gap-2">
                <Field label="Across series" hint="Replicas and services">
                  <Select
                    className="w-full min-w-0" aria-label="Across"
                    value={d.across ?? "each"}
                    onChange={(across) => set({ across })}
                    items={[
                      { value: "each", label: "Any series breaches" },
                      { value: "sum", label: "Sum of series" },
                      { value: "avg", label: "Average of series" },
                    ]}
                  />
                </Field>
                <Field label="Resolve below" htmlFor="mon-rec" hint="Hysteresis; empty: the threshold">
                  <Input id="mon-rec" mono inputMode="decimal" value={d.recoverThreshold ?? ""} onChange={(e) => set({ recoverThreshold: e.target.value === "" ? undefined : Number(e.target.value) })} />
                </Field>
              </div>
            )}
          </>
        )}

        <TestResult t={test} unit={unit} onDismiss={() => setTest(null)} />

        <h3 className="mt-2 mb-1 text-xs font-medium text-fg-muted">Timing</h3>
        <div className="grid grid-cols-2 gap-2">
          {d.kind !== "uptime" && d.kind !== "cron" && (
            <Field label="Window" htmlFor="mon-win" error={show("windowSeconds")} hint="Empty: monitors.default_window">
              <Input id="mon-win" mono placeholder="5m" {...dur("windowSeconds")} />
            </Field>
          )}
          <Field label="Check every" htmlFor="mon-int" error={show("intervalSeconds")} hint="Empty: monitors.default_interval">
            <Input id="mon-int" mono placeholder="1m" {...dur("intervalSeconds")} />
          </Field>
          <Field label="Fire after" htmlFor="mon-for" error={show("forSeconds")} hint="Pending until it holds this long">
            <Input id="mon-for" mono placeholder="0s" {...dur("forSeconds")} />
          </Field>
          <Field label="Keep firing for" htmlFor="mon-keep" error={show("keepFiringForSeconds")} hint="Stops flapping">
            <Input id="mon-keep" mono placeholder="0s" {...dur("keepFiringForSeconds")} />
          </Field>
        </div>

        <h3 className="mt-2 mb-1 text-xs font-medium text-fg-muted">Scope and notifications</h3>
        <div className="grid grid-cols-2 gap-2">
          <Field label="Environment">
            <Select aria-label="Environment" value={d.environmentId ?? ""} onChange={(v) => set({ environmentId: v || undefined })} items={[{ value: "", label: "Every environment" }, ...envs.map((e) => ({ value: e.id, label: e.name }))]} />
          </Field>
          <Field label="Service">
            <Select aria-label="Service" value={d.serviceId ?? ""} onChange={(v) => set({ serviceId: v || undefined })} items={svcItems} />
          </Field>
          <Field label="Severity">
            <Segmented
              aria-label="Severity"
              size="sm"
              value={d.severity ?? "warning"}
              onChange={(severity) => set({ severity })}
              items={[
                { value: "info", label: "Info" },
                { value: "warning", label: "Warning" },
                { value: "critical", label: "Critical" },
              ]}
            />
          </Field>
          <Field label="Repeat while firing" htmlFor="mon-rep" hint="Empty: monitors.default_repeat; never: -1">
            <Input
              id="mon-rep"
              mono
              placeholder="4h"
              value={d.repeatSeconds === -1 ? "never" : fmtSeconds(d.repeatSeconds)}
              onChange={(e) => set({ repeatSeconds: e.target.value.trim() === "never" || e.target.value.trim() === "-1" ? -1 : parseSeconds(e.target.value) })}
            />
          </Field>
        </div>
        <Toggle label="Enabled" hint="Off: not evaluated, state paused." checked={d.enabled} onChange={(enabled) => set({ enabled })} />
        <Toggle label="Send notifications" hint="On firing and resolving, to the project's channels. The activity feed always records them." checked={d.notify} onChange={(notify) => set({ notify })} />
      </div>
    </Sheet>
  );
}

function Toggle({ label, hint, checked, onChange }: { label: string; hint: ReactNode; checked: boolean; onChange: (v: boolean) => void }) {
  const id = `mon-${label.replace(/\W/g, "")}`;
  return (
    <label htmlFor={id} className="flex items-center justify-between gap-3 py-1.5 text-[13px]">
      <span>
        <span className="text-fg">{label}</span>
        <span className="block text-2xs text-fg-subtle">{hint}</span>
      </span>
      <Switch id={id} checked={checked} onCheckedChange={onChange} />
    </label>
  );
}

/** Test outcome, sprung open in place. */
export function TestResult({ t, unit, onDismiss }: { t: { r?: CheckResult; error?: string; at: number } | null; unit: Parameters<typeof fmtValue>[1]; onDismiss: () => void }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const failed = !!t?.error || !!t?.r?.error;
  const breach = !!t?.r?.breach;
  return (
    <AnimatePresence initial={false}>
      {t && (
        <motion.div
          key={t.at}
          initial={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }}
          animate={{ height: "auto", opacity: 1 }}
          exit={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }}
          transition={spring}
          className="overflow-hidden"
        >
          {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a live region around rich content */}
          <div role="status" className={cn("mb-2 flex items-start gap-2 rounded-sm px-2.5 py-2 text-xs", failed ? "bg-danger/10" : breach ? "bg-warning/10" : "bg-live/10")}>
            {failed ? <CircleAlert size={13} className="mt-px shrink-0 text-danger" /> : breach ? <CircleAlert size={13} className="mt-px shrink-0 text-warning" /> : <CircleCheck size={13} className="mt-px shrink-0 text-live" />}
            <div className="min-w-0 flex-1">
              <div className={cn("font-medium", failed ? "text-danger" : breach ? "text-warning" : "text-live")}>
                {failed ? "The check failed" : breach ? "It would fire now" : "It wouldn't fire now"}
                {t.r?.hasValue && <span className="ml-2 font-mono text-2xs text-fg-muted">{fmtValue(t.r.value, unit)}</span>}
              </div>
              <p className="text-pretty break-words text-fg-muted">{t.error ?? t.r?.error ?? t.r?.message}</p>
            </div>
            <button type="button" onClick={onDismiss} aria-label="Dismiss" className="text-2xs text-fg-subtle outline-none k-ring hover:text-fg">
              ✕
            </button>
          </div>
        </motion.div>
      )}
    </AnimatePresence>
  );
}

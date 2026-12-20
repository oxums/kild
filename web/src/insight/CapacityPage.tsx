// Capacity (D214), for instance admins: per node, bars of CPU, memory and
// disk with capacity as the track, limits (kill lines), reserved and real use
// layered on it; a bar past 100% is drawn as such (the track rescales and a
// 100% tick stays). "Will it fit" takes a service, a template or sizes and
// answers per node. The forecast card has the days until the disk is full
// and each category's share of it.
import { useQuery } from "@tanstack/react-query";
import { CheckCircle2, HardDrive, RefreshCw, Server, XCircle } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useId, useState } from "react";
import { Problem } from "@/data/parts";
import { bytes } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { Button, IconButton } from "@/ui/button";
import { Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import { insightApi, insightKey, type FitView, type InsightDim, type InsightNode, type InsightShare } from "./api";
import { barScale, barWidth, daysLeftText } from "./logic";

const fmt = { cpu: (v: number) => `${+v.toFixed(2)} vCPU`, memory: bytes, disk: bytes };

function Bar({ label, d, kind }: { label: string; d: InsightDim; kind: keyof typeof fmt }) {
  const spring = useSpring("gentle");
  const reduce = useReduce();
  const scale = barScale(d);
  const over = scale > 100;
  const f = fmt[kind];
  const seg = (pct: number, cls: string, key: string) => (
    <motion.span
      key={key}
      className={`absolute inset-y-0 left-0 rounded-full ${cls}`}
      initial={reduce ? false : { width: 0 }}
      animate={{ width: barWidth(pct, scale) }}
      transition={spring}
    />
  );
  return (
    <div className="flex flex-col gap-1">
      <div className="flex h-4 items-baseline justify-between text-xs">
        <span className="text-fg-muted">{label}</span>
        <span className="font-mono tabular-nums text-fg-muted">
          {d.known ? (
            <>
              <span className="text-fg">{f(d.used)}</span> used · {f(d.limits)} limits · {f(d.capacity)}
            </>
          ) : (
            "size unknown"
          )}
        </span>
      </div>
      <Tip
        content={
          <span className="flex flex-col gap-0.5 tabular-nums">
            <span>Used {f(d.used)} ({d.usedPct.toFixed(0)}%)</span>
            <span>Limits {f(d.limits)} ({d.limitsPct.toFixed(0)}%)</span>
            {kind === "memory" && <span>Reserved {f(d.reserved)} ({d.reservedPct.toFixed(0)}%)</span>}
            <span>Promised {f(d.committed)} ({d.committedPct.toFixed(0)}%)</span>
            {d.unlimited > 0 && <span className="text-warning">{d.unlimited} without a limit: they can use it all</span>}
            {over && <span className="text-danger">Overcommitted: more is promised than the node has</span>}
          </span>
        }
      >
        {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- stacked segments (committed, limits, reserved, used) that a <meter> cannot draw */}
        <div className="relative h-2 overflow-hidden rounded-full bg-tint/[0.06]" role="meter" aria-label={label} aria-valuenow={Math.round(d.committedPct)} aria-valuemin={0} aria-valuemax={100}>
          {seg(d.committedPct, over ? "bg-danger/30" : "bg-tint/[0.12]", "committed")}
          {seg(d.limitsPct, over ? "bg-danger/45" : "bg-accent/30", "limits")}
          {kind === "memory" && seg(d.reservedPct, "bg-accent/55", "reserved")}
          {seg(d.usedPct, "bg-accent", "used")}
          {over && <span aria-hidden className="absolute inset-y-0 w-px bg-fg" style={{ left: barWidth(100, scale) }} />}
        </div>
      </Tip>
    </div>
  );
}

function NodeCard({ n }: { n: InsightNode }) {
  return (
    <div className="flex flex-col gap-3 rounded-lg bg-surface-2 p-4 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="flex items-center gap-2">
        <Server size={15} className="text-fg-muted" />
        <span className="font-medium text-fg">{n.name}</span>
        <span className="text-xs text-fg-subtle tabular-nums">
          {n.workloads} {n.workloads === 1 ? "workload" : "workloads"}
        </span>
      </div>
      <Bar label="CPU" d={n.cpu} kind="cpu" />
      <Bar label="Memory" d={n.memory} kind="memory" />
      {n.disk ? <Bar label="Disk" d={n.disk} kind="disk" /> : <div className="h-7 text-xs text-fg-subtle">Disk: not reported by this node</div>}
      {(n.notes ?? []).map((t) => (
        <div key={t} className="text-xs text-fg-subtle">
          {t}
        </div>
      ))}
    </div>
  );
}

type FitMode = "resource" | "template" | "size";

function FitBox() {
  const spring = useSpring("bouncy");
  const [mode, setMode] = useState<FitMode>("size");
  const [text, setText] = useState("");
  const [mem, setMem] = useState("512");
  const [cpu, setCpu] = useState("0.5");
  const [replicas, setReplicas] = useState("1");
  const id = useId();
  const [res, setRes] = useState<FitView | undefined>();
  const [err, setErr] = useState<unknown>();
  const run = async () => {
    setErr(undefined);
    try {
      const body =
        mode === "resource"
          ? { resourceId: text.trim() }
          : mode === "template"
            ? { template: text.trim() }
            : { specs: [{ memory: Number(mem) * 1024 * 1024, cpu: Number(cpu), replicas: Math.max(1, Math.round(Number(replicas))) }] };
      setRes(await insightApi.fit(body));
    } catch (e) {
      setErr(e);
      setRes(undefined);
    }
  };
  return (
    <div className="flex flex-col gap-3 rounded-lg bg-surface-2 p-4 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="flex items-center justify-between">
        <span className="font-medium text-fg">Will it fit?</span>
        <Segmented
          size="sm"
          aria-label="What to fit"
          value={mode}
          onChange={(m) => (setMode(m), setRes(undefined))}
          items={[
            { value: "size", label: "Sizes" },
            { value: "resource", label: "Service" },
            { value: "template", label: "Template" },
          ]}
        />
      </div>
      <form
        className="flex items-end gap-2"
        // Enter clicks the submit button, so its onClick runs the check (with its busy state) once.
        onSubmit={(e) => e.preventDefault()}
      >
        {mode === "size" ? (
          <>
            <label htmlFor={`${id}-mem`} className="flex flex-col gap-1 text-xs text-fg-muted">
              Memory (MiB, kill line)
              <Input id={`${id}-mem`} value={mem} onChange={(e) => setMem(e.target.value)} inputMode="numeric" className="w-28" />
            </label>
            <label htmlFor={`${id}-cpu`} className="flex flex-col gap-1 text-xs text-fg-muted">
              CPU (vCPU)
              <Input id={`${id}-cpu`} value={cpu} onChange={(e) => setCpu(e.target.value)} inputMode="decimal" className="w-24" />
            </label>
            <label htmlFor={`${id}-rep`} className="flex flex-col gap-1 text-xs text-fg-muted">
              Replicas
              <Input id={`${id}-rep`} value={replicas} onChange={(e) => setReplicas(e.target.value)} inputMode="numeric" className="w-20" />
            </label>
          </>
        ) : (
          <label htmlFor={`${id}-text`} className="flex flex-1 flex-col gap-1 text-xs text-fg-muted">
            {mode === "resource" ? "Service id (res_…)" : "Template id (postgres, redis…)"}
            <Input id={`${id}-text`} value={text} onChange={(e) => setText(e.target.value)} placeholder={mode === "resource" ? "res_…" : "postgres"} />
          </label>
        )}
        <Button type="submit" size="sm" variant="primary" onClick={run}>
          Check
        </Button>
      </form>
      <div className="min-h-6">
        <AnimatePresence mode="popLayout" initial={false}>
          {err ? (
            <Problem key="err" error={err} />
          ) : res ? (
            <motion.ul key="res" initial={{ opacity: 0, y: 4 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0 }} transition={spring} className="flex flex-col gap-1.5 text-[13px]">
              {(res.nodes ?? []).map((f) => (
                <li key={f.nodeId} className="flex items-start gap-2">
                  {f.fits ? <CheckCircle2 size={15} className="mt-0.5 shrink-0 text-success" /> : <XCircle size={15} className="mt-0.5 shrink-0 text-danger" />}
                  <span className="flex flex-col">
                    <span className="text-fg">
                      {f.name}: {f.fits ? "fits" : "does not fit"}
                      <span className="ml-2 text-xs text-fg-subtle tabular-nums">memory after {f.memoryAfterPct.toFixed(0)}%</span>
                    </span>
                    {[...(f.blocking ?? []), ...(f.warnings ?? [])].map((t) => (
                      <span key={t} className="text-xs text-fg-muted">
                        {t}
                      </span>
                    ))}
                  </span>
                </li>
              ))}
            </motion.ul>
          ) : null}
        </AnimatePresence>
      </div>
    </div>
  );
}

const catLabel: Record<string, string> = { volumes: "Volumes", registry: "Registry", build_cache: "Build caches", telemetry: "Telemetry", other: "Other" };
const catClass: Record<string, string> = { volumes: "bg-accent", registry: "bg-building", build_cache: "bg-warning", telemetry: "bg-success", other: "bg-tint/30" };

function ForecastCard() {
  const q = useQuery({ queryKey: insightKey.forecast, queryFn: insightApi.forecast, retry: false });
  const f = q.data?.forecast;
  return (
    <div className="flex flex-col gap-3 rounded-lg bg-surface-2 p-4 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="flex items-center gap-2">
        <HardDrive size={15} className="text-fg-muted" />
        <span className="font-medium text-fg">Disk forecast</span>
      </div>
      {q.isPending ? (
        <Skeleton className="h-16 rounded-md" />
      ) : q.isError ? (
        <Problem error={q.error} onRetry={() => q.refetch()} />
      ) : (
        <>
          <div className="flex items-baseline gap-2">
            <span className="font-display text-2xl font-semibold tabular-nums text-fg">{f!.enough ? daysLeftText(f!.daysLeft, f!.growing) : "Not enough data"}</span>
            {f!.growing && <span className="text-xs text-fg-muted">until full, at {bytes(f!.bytesPerDay)} a day</span>}
          </div>
          <div className="text-xs text-fg-muted">{f!.text}</div>
          {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a bar of category shares, named by its label */}
          <div className="flex h-2 overflow-hidden rounded-full bg-tint/[0.06]" role="img" aria-label="Disk use by category">
            {(q.data!.shares ?? []).map((s: InsightShare) => (
              <span key={s.category} className={catClass[s.category] ?? "bg-tint/30"} style={{ width: `${f!.size > 0 ? (s.bytes / f!.size) * 100 : 0}%` }} />
            ))}
          </div>
          <ul className="grid grid-cols-2 gap-x-4 gap-y-1 text-xs">
            {(q.data!.shares ?? []).map((s) => (
              <li key={s.category} className="flex items-center gap-1.5 text-fg-muted">
                <span className={`size-2 rounded-full ${catClass[s.category] ?? "bg-tint/30"}`} />
                <span className="text-fg">{catLabel[s.category] ?? s.category}</span>
                {s.measured ? (
                  <span className="tabular-nums">
                    {bytes(s.bytes)} · {s.pct.toFixed(0)}%
                  </span>
                ) : (
                  <Tip content={s.note}>
                    <span className="text-fg-subtle">not measured</span>
                  </Tip>
                )}
              </li>
            ))}
          </ul>
        </>
      )}
    </div>
  );
}

export function CapacityPage() {
  const q = useQuery({ queryKey: insightKey.capacity, queryFn: insightApi.capacity, retry: false });
  return (
    <div className="mx-auto flex h-full w-full max-w-5xl flex-col gap-5 overflow-y-auto px-4 pt-5 pb-16">
      <header className="flex items-center justify-between">
        <h1 className="font-display text-2xl font-semibold">Capacity</h1>
        <IconButton label="Refresh" size="icon-sm" icon={RefreshCw} onClick={() => q.refetch()} />
      </header>
      {q.isPending ? (
        <div className="grid gap-3 md:grid-cols-2">
          <Skeleton className="h-44 rounded-lg" />
          <Skeleton className="h-44 rounded-lg" />
        </div>
      ) : q.isError ? (
        <Problem error={q.error} onRetry={() => q.refetch()} />
      ) : (
        <div className="grid gap-3 md:grid-cols-2">
          {(q.data.nodes ?? []).map((n) => (
            <NodeCard key={n.id} n={n} />
          ))}
          {(q.data.notes ?? []).map((t) => (
            <div key={t} className="text-xs text-fg-muted md:col-span-2">
              {t}
            </div>
          ))}
        </div>
      )}
      <div className="grid gap-3 md:grid-cols-2">
        <FitBox />
        <ForecastCard />
      </div>
    </div>
  );
}

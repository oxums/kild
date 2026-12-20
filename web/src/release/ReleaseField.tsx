// Settings > Deploy > Release (D196): rolling, blue-green or canary as a
// segmented control, the ones this service or its router can't do dimmed with
// the reason (GET /v1/resources/{id}/release). Canary gets a steps editor with
// two presets and the analysis switches; blue-green its switch options. Both
// carry the notice that the two versions share one database.
import { useQuery } from "@tanstack/react-query";
import { Database, Minus, Plus } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useId } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { Button, IconButton } from "@/ui/button";
import { Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Switch } from "@/ui/switch";
import { PRESETS, releaseApi, releaseSupportKey, type AnalysisSpec, type ReleaseConfig, type ReleaseStep, type Strategy } from "./api";
import { nextStep, sameSteps, stepProblems } from "./logic";

const NOTICE = "During a release both versions run at once and share the same databases, buckets and queues: keep schema changes backwards compatible (expand, then contract).";

export function ReleaseField({ value, onChange, readOnly, resourceId }: { value: unknown; onChange: (v: unknown) => void; readOnly?: boolean; resourceId?: string }) {
  const rc = (value ?? {}) as ReleaseConfig;
  const strategy = rc.strategy ?? "rolling";
  const spring = useSpring("snappy");
  // Mock mode and older servers answer with an error: everything stays enabled and the server checks on save.
  const support = useQuery({ queryKey: releaseSupportKey(resourceId ?? ""), queryFn: () => releaseApi.support(resourceId!), enabled: !!resourceId, retry: false }).data;
  const why = (s: Strategy) => support?.strategies.find((x) => x.strategy === s && !x.available)?.reason;
  const set = (patch: Partial<ReleaseConfig>) => onChange({ ...rc, ...patch });
  const pick = (s: Strategy) => set({ strategy: s, steps: s === "canary" && !rc.steps?.length ? PRESETS[0]!.steps : rc.steps });
  return (
    <div className="flex flex-col gap-2 pb-3">
      <span className="text-xs font-medium text-fg-muted">Release strategy</span>
      <Segmented<Strategy>
        aria-label="Release strategy"
        value={strategy}
        onChange={(s) => !readOnly && pick(s)}
        items={[
          { value: "rolling", label: "Rolling", title: "All at once, once the new version is healthy" },
          { value: "blue-green", label: "Blue-green", disabled: why("blue-green"), title: "Next to the old version, then switched in one go" },
          { value: "canary", label: "Canary", disabled: why("canary"), title: "A share of requests in steps, checked against the old version" },
        ]}
      />
      {why(strategy) && <p className="text-2xs text-warning">{why(strategy)} Deploys fall back to rolling until then.</p>}
      <AnimatePresence initial={false} mode="popLayout">
        {strategy !== "rolling" && (
          <motion.div key={strategy} initial={{ opacity: 0, y: 4 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, y: -4 }} transition={spring} className="flex flex-col gap-2">
            <p className="flex items-start gap-1.5 rounded-md bg-warning/[0.07] px-2 py-1.5 text-2xs leading-4 text-fg-muted">
              <Database size={12} aria-hidden className="mt-0.5 shrink-0 text-warning" />
              {support?.notice || NOTICE}
            </p>
            {strategy === "canary" ? <Canary rc={rc} set={set} readOnly={readOnly} limits={support} /> : <BlueGreen rc={rc} set={set} readOnly={readOnly} />}
            <Toggle label="Sticky visitors" hint="A visitor keeps the version they got (a cookie), so a session never flips between versions." checked={rc.sticky ?? true} onChange={(v) => set({ sticky: v })} readOnly={readOnly} />
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

function Toggle({ label, hint, checked, onChange, readOnly }: { label: string; hint: string; checked: boolean; onChange: (v: boolean) => void; readOnly?: boolean }) {
  const id = useId();
  return (
    <div className="flex min-h-10 items-start gap-3 py-1">
      <Switch id={id} checked={checked} disabled={readOnly} onCheckedChange={onChange} className="mt-px" />
      <div className="min-w-0">
        <label htmlFor={id} className="block text-[13px] leading-[18px] text-fg">
          {label}
        </label>
        <div className="text-2xs leading-4 text-fg-subtle">{hint}</div>
      </div>
    </div>
  );
}

function Canary({ rc, set, readOnly, limits }: { rc: ReleaseConfig; set: (p: Partial<ReleaseConfig>) => void; readOnly?: boolean; limits?: { maxSteps: number; minStepMs: number } }) {
  const steps = rc.steps ?? [];
  const lim = limits ?? { maxSteps: 10, minStepMs: 30_000 };
  const problems = stepProblems(steps, lim);
  const setStep = (i: number, s: Partial<ReleaseStep>) => set({ steps: steps.map((x, k) => (k === i ? { ...x, ...s } : x)) });
  const has = (m: AnalysisSpec["metric"]) => !!rc.analysis?.some((a) => a.metric === m);
  const toggle = (m: AnalysisSpec["metric"], on: boolean) =>
    set({ analysis: on ? [...(rc.analysis ?? []), { metric: m }] : (rc.analysis ?? []).filter((a) => a.metric !== m) });
  return (
    <>
      <div className="flex flex-wrap items-center gap-1.5">
        <span className="text-2xs text-fg-subtle">Presets</span>
        {PRESETS.map((p) => (
          <Button key={p.label} size="xs" variant={sameSteps(steps, p.steps) ? "primary" : "outline"} disabled={readOnly} onClick={() => set({ steps: p.steps })}>
            {p.label}
          </Button>
        ))}
      </div>
      <ol aria-label="Canary steps" className="flex flex-col gap-1">
        {steps.map((s, i) => (
          <li key={i} className="flex flex-col">
            <div className="flex h-8 items-center gap-1.5 text-xs">
              <span className="w-4 shrink-0 text-right font-mono text-2xs text-fg-subtle tabular">{i + 1}</span>
              <Input aria-label={`Step ${i + 1} share`} type="number" min={0.1} max={100} step={0.1} value={s.weight} disabled={readOnly} onChange={(e) => setStep(i, { weight: Number(e.target.value) })} className={cn("w-20 font-mono tabular", problems[i] && "shadow-[0_0_0_1px_var(--color-crashed)]")} />
              <span className="text-fg-muted">%</span>
              <Segmented<"timed" | "approval">
                size="sm"
                aria-label={`Step ${i + 1} length`}
                value={s.approval ? "approval" : "timed"}
                onChange={(m) => !readOnly && setStep(i, m === "approval" ? { approval: true } : { approval: false, duration: s.duration || 600 })}
                items={[
                  { value: "timed", label: "for" },
                  { value: "approval", label: "until approved" },
                ]}
              />
              {!s.approval && (
                <>
                  <Input aria-label={`Step ${i + 1} minutes`} type="number" min={0.5} step={0.5} value={(s.duration ?? 0) / 60} disabled={readOnly} onChange={(e) => setStep(i, { duration: Math.round(Number(e.target.value) * 60) })} className="w-16 font-mono tabular" />
                  <span className="text-fg-muted">min</span>
                </>
              )}
              <span className="flex-1" />
              <IconButton label={`Remove step ${i + 1}`} icon={Minus} size="icon-sm" disabled={readOnly || steps.length <= 1} onClick={() => set({ steps: steps.filter((_, k) => k !== i) })} />
            </div>
            {problems[i] && <span className="pl-6 text-2xs text-crashed">{problems[i]}</span>}
          </li>
        ))}
      </ol>
      <div>
        <Button size="xs" variant="ghost" icon={Plus} disabled={readOnly || steps.length >= lim.maxSteps} onClick={() => set({ steps: [...steps, nextStep(steps)] })}>
          {steps.length >= lim.maxSteps ? `At most ${lim.maxSteps} steps (release.steps.max)` : "Add step"}
        </Button>
      </div>
      <span className="pt-1 text-xs font-medium text-fg-muted">Analysis: the new version against the old one, every step</span>
      <Toggle label="Error rate" hint="5xx responses, at most 1 point above the old version." checked={has("error_rate")} onChange={(v) => toggle("error_rate", v)} readOnly={readOnly} />
      <Toggle label="Latency (p95)" hint="At most 20% slower than the old version." checked={has("latency")} onChange={(v) => toggle("latency", v)} readOnly={readOnly} />
      <Toggle label="Restarts" hint="No more crashes than the old version had since the release began." checked={has("restarts")} onChange={(v) => toggle("restarts", v)} readOnly={readOnly} />
      <div className="flex h-8 items-center gap-2 text-xs text-fg-muted">
        <span>When a check fails</span>
        <Segmented<"abort" | "pause">
          size="sm"
          aria-label="When a check fails"
          value={rc.onFailure ?? "abort"}
          onChange={(v) => !readOnly && set({ onFailure: v })}
          items={[
            { value: "abort", label: "Abort" },
            { value: "pause", label: "Pause" },
          ]}
        />
      </div>
    </>
  );
}

function BlueGreen({ rc, set, readOnly }: { rc: ReleaseConfig; set: (p: Partial<ReleaseConfig>) => void; readOnly?: boolean }) {
  const bg = rc.blueGreen ?? {};
  const put = (p: Partial<NonNullable<ReleaseConfig["blueGreen"]>>) => set({ blueGreen: { ...bg, ...p } });
  return (
    <>
      <Toggle label="Switch automatically" hint="Traffic switches once the new version is healthy; off: it waits for Switch traffic." checked={!!bg.autoSwitch} onChange={(v) => put({ autoSwitch: v })} readOnly={readOnly} />
      <Toggle label="Private preview" hint="Before the switch, requests with a generated header reach the new version (shown on the deployment)." checked={bg.preview ?? true} onChange={(v) => put({ preview: v })} readOnly={readOnly} />
      <div className="flex h-8 items-center gap-1.5 text-xs text-fg-muted">
        <span>Keep the old version for</span>
        <Input aria-label="Minutes the old version is kept" type="number" min={0} step={1} placeholder="default" value={bg.keep ? bg.keep / 60 : ""} disabled={readOnly} onChange={(e) => put({ keep: e.target.value ? Math.round(Number(e.target.value) * 60) : undefined })} className="w-20 font-mono tabular" />
        <span>min after the switch (empty: release.bluegreen.keep)</span>
      </div>
    </>
  );
}

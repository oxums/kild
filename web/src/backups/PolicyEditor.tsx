// A resource's backup policy: on/off, schedule (preset chips, the cron field
// with an English preview and the next runs in the policy's time zone),
// retention steppers with a one-line summary, destination, method (what
// "Automatic" picks and why; unsafe methods disabled with the reason) and the
// restore test. Edits collect in a draft; a save bar springs up while dirty.
import { Minus, Plus, RotateCcw } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useMemo, useState } from "react";
import { cn } from "@/lib/cn";
import { bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { router } from "@/app/router";
import { useQueryClient } from "@tanstack/react-query";
import { AutocompleteInput } from "@/ui/autocomplete";
import { Button } from "@/ui/button";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { confirmDeletes } from "@/ui/confirm-deletes";
import { toast } from "@/ui/toast";
import { backups } from "./api";
import { explainSchedule, METHOD_LABEL, nextRunsIn, problemOf, retentionReach, retentionSummary, until, zoneOr, type Subject } from "./logic";
import { ProblemCard } from "./parts";
import { bk, useDestinations, usePolicy } from "./queries";
import type { BackupMethod, BackupPolicy, PolicyInput, Problem, Retention } from "./types";

const ZONES: readonly string[] = (() => {
  try {
    return ["UTC", ...Intl.supportedValuesOf("timeZone").filter((z) => z !== "UTC")];
  } catch {
    return ["UTC"];
  }
})();

const toInput = (p: BackupPolicy): PolicyInput => ({ enabled: p.enabled, schedule: p.schedule, timezone: p.timezone, retention: p.retention, destinationId: p.destinationId, method: p.method, restoreTest: p.restoreTest });

export function PolicyEditor({ subject }: { subject: Subject }) {
  const q = usePolicy(subject.envId, subject.resourceId);
  const qc = useQueryClient();
  const [draft, setDraft] = useState<PolicyInput | null>(null);
  const [problem, setProblem] = useState<Problem | null>(null);
  const snappy = useSpring("snappy");
  const base = q.data ? toInput(q.data) : null;
  // A draft equal to the server's (edited back, or saved elsewhere) is no draft: later server changes show through.
  const dirty = !!draft && JSON.stringify(draft) !== JSON.stringify(base);
  const cur = dirty ? draft : base;

  if (q.isPending || !cur || !q.data)
    return (
      <div className="flex flex-col gap-4 pt-3" aria-busy>
        {[56, 150, 96, 52, 64].map((h, i) => (
          <div key={i} style={{ height: h }}>
            <Skeleton className="size-full rounded-md" />
          </div>
        ))}
      </div>
    );
  if (q.isError) return <ProblemCard className="mt-3" problem={problemOf(q.error)} actions={<Button size="sm" onClick={() => q.refetch()}>Retry</Button>} />;

  const set = (patch: Partial<PolicyInput>) => {
    setProblem(null);
    setDraft({ ...cur, ...patch });
  };
  const save = async () => {
    try {
      const p = await confirmDeletes((yes) => backups.setPolicy(subject.envId, subject.resourceId, cur, yes));
      if (!p) return; // the draft stays
      qc.setQueryData(bk.policy(subject.envId, subject.resourceId), p);
      void qc.invalidateQueries({ queryKey: bk.policies(subject.envId) });
      setDraft(null);
      toast({ title: `Saved ${subject.name}'s backup policy`, description: p.enabled ? `Next backup ${p.nextRunAt ? until(Date.parse(p.nextRunAt) - Date.now()) : "soon"}.` : "Scheduled backups are off; Back up now still works.", tone: "success" });
    } catch (err) {
      setProblem(problemOf(err));
    }
  };

  const detected = q.data.detected;
  return (
    <div className="flex flex-col gap-5 pt-3 pb-20">
      <div className="flex items-center justify-between gap-4 rounded-lg bg-surface-2 px-3.5 py-3 shadow-[0_0_0_1px_var(--color-line)]">
        <div className="min-w-0">
          <label htmlFor="bk-enabled" className="text-[13px] text-fg">
            Scheduled backups
          </label>
          <p className="text-2xs text-fg-subtle">{q.data.inherited && !draft ? "Using the defaults: saving makes this resource's own policy." : cur.enabled ? retentionSummary(cur.retention) : "Off. Back up now still works."}</p>
        </div>
        <Switch id="bk-enabled" checked={cur.enabled} onCheckedChange={(enabled) => set({ enabled })} />
      </div>

      <fieldset disabled={!cur.enabled} className="flex flex-col gap-5 transition-opacity duration-200 disabled:opacity-50">
        <Schedule value={cur.schedule} tz={cur.timezone} onChange={(schedule) => set({ schedule })} onZone={(timezone) => set({ timezone })} />
        <RetentionField value={cur.retention} onChange={(retention) => set({ retention })} />
      </fieldset>

      <DestinationField value={cur.destinationId} onChange={(destinationId) => set({ destinationId })} />

      <div className="flex flex-col gap-1.5">
        <span className="text-xs font-medium text-fg-muted">Method</span>
        <Segmented<BackupMethod>
          aria-label="Backup method"
          value={cur.method}
          onChange={(method) => set({ method })}
          items={(["auto", "dump", "archive", "snapshot"] as const).map((m) => ({ value: m, label: METHOD_LABEL[m], disabled: methodDisabled(m, subject) }))}
        />
        <p className="min-h-8 text-2xs text-pretty text-fg-subtle">
          {detected ? (
            <>
              {cur.method === "auto" ? `Automatic picks ${METHOD_LABEL[detected.method]?.toLowerCase()}` : "Detected"}
              {detected.engine && (
                <>
                  {" "}for <span className="font-mono text-fg-muted">{detected.engine}</span>
                </>
              )}
              : {detected.reason}
            </>
          ) : (
            subject.kind === "vm" ? "The machine's whole disk, from a snapshot, while it runs on." : "Automatic picks a dump for databases and a snapshot or archive for volumes."
          )}
        </p>
      </div>

      <div className="flex flex-col gap-2 rounded-lg bg-surface-2 px-3.5 py-3 shadow-[0_0_0_1px_var(--color-line)]">
        <div className="flex items-center justify-between gap-4">
          <div className="min-w-0">
            <label htmlFor="bk-rt" className="text-[13px] text-fg">
              Restore tests
            </label>
            <p className="text-2xs text-fg-subtle">Restores the newest backup into a throwaway workload and checks it starts. A backup you never restored is a hope, not a backup.</p>
          </div>
          <Switch id="bk-rt" checked={cur.restoreTest.enabled} onCheckedChange={(enabled) => set({ restoreTest: { ...cur.restoreTest, enabled } })} />
        </div>
        <AnimatePresence initial={false}>
          {cur.restoreTest.enabled && (
            <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={snappy} className="overflow-hidden">
              <CronInput id="bk-rt-cron" label="Test schedule" value={cur.restoreTest.schedule} tz={cur.timezone} onChange={(schedule) => set({ restoreTest: { ...cur.restoreTest, schedule } })} />
            </motion.div>
          )}
        </AnimatePresence>
      </div>

      <AnimatePresence initial={false}>{problem && <motion.div initial={{ opacity: 0, y: 6 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0 }} transition={snappy}><ProblemCard problem={problem} /></motion.div>}</AnimatePresence>

      {/* Save bar: floats over the bottom of the sheet, so showing it never moves the form. */}
      <AnimatePresence>
        {dirty && (
          <motion.div
            initial={{ y: 24, opacity: 0, scale: 0.97 }}
            animate={{ y: 0, opacity: 1, scale: 1 }}
            exit={{ y: 16, opacity: 0, scale: 0.98 }}
            transition={snappy}
            className="sticky bottom-3 z-20 mx-auto flex items-center gap-2 rounded-full bg-overlay py-1.5 pr-1.5 pl-4 shadow-float backdrop-blur-xl"
          >
            <span className="text-xs text-fg-muted">Unsaved changes</span>
            <Button size="sm" variant="ghost" className="rounded-full" icon={RotateCcw} onClick={() => (setDraft(null), setProblem(null))}>
              Revert
            </Button>
            <Button size="sm" variant="primary" className="rounded-full" onClick={save}>
              Save policy
            </Button>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

function methodDisabled(m: BackupMethod, s: Subject): string | undefined {
  if (s.kind === "vm") return m === "auto" ? undefined : "A machine is backed up as its whole disk";
  if (m === "archive" && s.kind === "database") return "A file copy of a running database is corrupt; use a dump";
  if (m === "dump" && s.kind !== "database") return "Dumps are for databases";
  if (m === "snapshot" && s.kind === "database") return "Databases are backed up with a dump";
  return undefined;
}

// ---------------------------------------------------------------- schedule

function presetsOf(text: string, tz: string) {
  return text
    .split(",")
    .map((p) => p.trim())
    .flatMap((expr) => {
      const e = explainSchedule(expr, tz);
      return e.ok ? [{ expr, label: e.text.replace(/ (UTC|[A-Za-z_]+\/[A-Za-z_/-]+)$/, "") }] : [];
    });
}

const norm = (s: string) => s.trim().replace(/\s+/g, " ");

function Schedule({ value, tz, onChange, onZone }: { value: string; tz: string; onChange(v: string): void; onZone(v: string): void }) {
  const presetsText = useSetting("ui.backups.schedule_presets");
  const presets = useMemo(() => presetsOf(presetsText, tz), [presetsText, tz]);
  return (
    <div className="flex flex-col gap-2">
      <span className="text-xs font-medium text-fg-muted">Schedule</span>
      <fieldset className="flex flex-wrap gap-1" aria-label="Schedule presets">
        {presets.map((p) => {
          const on = norm(value) === norm(p.expr);
          return (
            <button
              key={p.expr}
              type="button"
              title={p.expr}
              aria-pressed={on}
              onClick={() => onChange(p.expr)}
              className={cn(
                "k-ring h-6 rounded-full px-2 text-2xs font-medium transition-[background-color,color,scale,box-shadow] duration-150 ease-out active:scale-[0.96]",
                on ? "bg-accent/16 text-accent shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-accent)_40%,transparent)]" : "bg-surface-2 text-fg-muted shadow-[0_0_0_1px_var(--color-line)] hover:text-fg",
              )}
            >
              {p.label}
            </button>
          );
        })}
      </fieldset>
      <div className="grid grid-cols-[1fr_200px] gap-2">
        <CronInput id="bk-cron" value={value} tz={tz} onChange={onChange} />
        <Field label="Time zone" htmlFor="bk-tz" hint="Cron fields read in this zone">
          <AutocompleteInput id="bk-tz" mono value={tz} items={ZONES} onChange={onZone} placeholder="UTC" aria-invalid={zoneOr(tz) !== tz || undefined} />
        </Field>
      </div>
    </div>
  );
}

const whenFmt = (tz: string) => new Intl.DateTimeFormat(undefined, { weekday: "short", day: "numeric", month: "short", hour: "2-digit", minute: "2-digit", hourCycle: "h23", timeZone: zoneOr(tz) });

/** A cron field: the English description is its hint (an error replaces it in place), the next runs list under it. */
export function CronInput({ id, label = "Cron", value, tz, onChange }: { id: string; label?: string; value: string; /** undefined: the server's own, which has no name; so nobody can say when that is here. */ tz: string | undefined; onChange(v: string): void }) {
  const count = useSetting("ui.backups.next_runs");
  const snappy = useSpring("snappy");
  const [now, setNow] = useState(Date.now);
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), 60_000);
    return () => clearInterval(t);
  }, []);
  const e = explainSchedule(value, tz ?? "UTC");
  const runs = e.ok && count > 0 && tz ? nextRunsIn(e.cron, new Date(now), count, tz) : [];
  const fmt = whenFmt(tz ?? "UTC");
  return (
    <div className="flex flex-col">
      <Field label={label} htmlFor={id} hint={e.ok ? (tz ? e.text : e.text.replace(/ UTC$/, " on the server's clock")) : undefined} error={e.ok ? undefined : e.text}>
        <Input id={id} mono spellCheck={false} autoComplete="off" placeholder="0 3 * * *" value={value} aria-invalid={!e.ok || undefined} onChange={(ev) => onChange(ev.target.value)} />
      </Field>
      {/* Reserved rows: the list never pushes the form when it appears or changes length. */}
      <ol aria-label="Next runs" className="flex flex-col" style={{ minHeight: tz ? count * 20 : 0 }}>
        <AnimatePresence initial={false}>
          {runs.map((d, i) => (
            <motion.li key={d.getTime()} layout="position" initial={{ opacity: 0, x: -4 }} animate={{ opacity: 1, x: 0 }} exit={{ opacity: 0 }} transition={snappy} className="flex h-5 items-center gap-2 text-2xs">
              <span className={cn("size-1 rounded-full", i === 0 ? "bg-live" : "bg-fg-faint")} />
              <span className="font-mono text-fg-muted tabular" title={d.toString()}>
                {fmt.format(d)}
              </span>
              <span className="text-fg-subtle">{until(d.getTime() - now)}</span>
            </motion.li>
          ))}
        </AnimatePresence>
      </ol>
    </div>
  );
}

// ---------------------------------------------------------------- retention

const TIERS: { key: keyof Retention; label: string; hint: string }[] = [
  { key: "keepLast", label: "Last", hint: "newest, whatever their age" },
  { key: "hourly", label: "Hourly", hint: "one per hour" },
  { key: "daily", label: "Daily", hint: "one per day" },
  { key: "weekly", label: "Weekly", hint: "one per week" },
  { key: "monthly", label: "Monthly", hint: "one per month" },
];

function RetentionField({ value, onChange }: { value: Retention; onChange(v: Retention): void }) {
  const max = useSetting("ui.backups.retention_max");
  return (
    <div className="flex flex-col gap-2">
      <div className="flex items-baseline justify-between">
        <span className="text-xs font-medium text-fg-muted">Keep</span>
        <span className="text-2xs text-fg-subtle">reaches back {retentionReach(value)}</span>
      </div>
      <div className="grid grid-cols-5 gap-1.5">
        {TIERS.map((t) => (
          <KeepStepper key={t.key} label={t.label} hint={t.hint} value={value[t.key]} max={max} onChange={(n) => onChange({ ...value, [t.key]: n })} />
        ))}
      </div>
      <p className="text-2xs text-pretty text-fg-subtle">{retentionSummary(value)}.</p>
    </div>
  );
}

/** How many of one kind stay, with a step up and down. */
export function KeepStepper({ label, hint, of = "backups", value, max, onChange }: { label: string; hint: string; of?: string; value: number; max: number; onChange(n: number): void }) {
  const spring = useSpring("bouncy");
  const clamp = (n: number) => Math.max(0, Math.min(max, Math.round(n) || 0));
  const btn = "k-ring grid size-5 place-items-center rounded-full text-fg-subtle transition-[color,background-color,scale] duration-150 hover:bg-tint/[0.06] hover:text-fg active:scale-90 disabled:opacity-30";
  return (
    <div className="flex flex-col items-center gap-1 rounded-md bg-surface-2 px-1 py-2 shadow-[0_0_0_1px_var(--color-line)]" title={`${label}: ${hint}`}>
      <span className="text-2xs text-fg-subtle">{label}</span>
      <div className="flex items-center gap-0.5">
        <button type="button" aria-label={`Fewer ${label.toLowerCase()}`} className={btn} disabled={value <= 0} onClick={() => onChange(clamp(value - 1))}>
          <Minus size={10} strokeWidth={2.5} />
        </button>
        <div className="relative h-5 w-8 overflow-hidden">
          <AnimatePresence mode="popLayout" initial={false}>
            <motion.input
              key={value}
              initial={{ y: 8, opacity: 0 }}
              animate={{ y: 0, opacity: 1 }}
              exit={{ y: -8, opacity: 0 }}
              transition={spring}
              aria-label={`${label} ${of} to keep`}
              inputMode="numeric"
              value={value}
              onChange={(e) => onChange(clamp(Number(e.target.value)))}
              onKeyDown={(e) => {
                if (e.key !== "ArrowUp" && e.key !== "ArrowDown") return;
                e.preventDefault();
                onChange(clamp(value + (e.key === "ArrowUp" ? 1 : -1) * (e.shiftKey ? 10 : 1)));
              }}
              className={cn("k-no-ring absolute inset-0 w-full bg-transparent text-center font-mono text-[13px] tabular outline-none", value ? "text-fg" : "text-fg-faint")}
            />
          </AnimatePresence>
        </div>
        <button type="button" aria-label={`More ${label.toLowerCase()}`} className={btn} disabled={value >= max} onClick={() => onChange(clamp(value + 1))}>
          <Plus size={10} strokeWidth={2.5} />
        </button>
      </div>
    </div>
  );
}

// ---------------------------------------------------------------- destination

function DestinationField({ value, onChange }: { value: string; onChange(v: string): void }) {
  const q = useDestinations();
  const list = q.data ?? [];
  return (
    <Field label="Destination" hint={list.length ? "Where backups are stored, encrypted." : "No destinations yet: add one in Settings › Backups."}>
      <Select
        aria-label="Destination"
        value={value || null}
        onChange={onChange}
        placeholder={q.isPending ? "Loading…" : "Pick a destination…"}
        items={list.map((d) => ({
          value: d.id,
          label: d.name,
          description: `${d.kind === "local" ? String(d.config.path ?? "local directory") : d.kind === "s3" ? `${String(d.config.bucket ?? "")} · ${String(d.config.endpoint ?? "")}` : "bucket"} · ${bytes(d.usage.bytes)} in ${d.usage.count}`,
          badge: d.isDefault ? "default" : undefined,
          badgeTone: "accent" as const,
        }))}
        footer={
          <button type="button" className="w-full rounded-sm px-2 py-1.5 text-left text-xs text-fg-muted hover:bg-tint/[0.05] hover:text-fg" onClick={() => void router.navigate({ to: "/settings/backups", search: { new: "destination" } })}>
            Add a destination…
          </button>
        }
      />
    </Field>
  );
}

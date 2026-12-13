// A cron schedule: the expression, preset chips (ui.forms.cron.presets, named
// from the expression itself) and the next runs (ui.forms.cron.preview_count).
// The English description is the field's hint (SchemaForm), so it updates as
// you type and an error replaces it in place.
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useMemo, useState } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Input } from "@/ui/input";
import { explainCron, nextRuns } from "../cron";

const when = new Intl.DateTimeFormat(undefined, { weekday: "short", day: "numeric", month: "short", hour: "2-digit", minute: "2-digit", hourCycle: "h23", timeZone: "UTC" });

function until(ms: number): string {
  const m = Math.round(ms / 60_000);
  if (m < 60) return `in ${m}m`;
  const h = Math.floor(m / 60);
  if (h < 48) return `in ${h}h${m % 60 ? ` ${m % 60}m` : ""}`;
  return `in ${Math.round(h / 24)}d`;
}

/** Now, refreshed each minute: cron's resolution, so the next runs and "in 5m" stay right. */
function useMinute(): number {
  const [now, setNow] = useState(Date.now);
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), 60_000);
    return () => clearInterval(t);
  }, []);
  return now;
}

export function CronField({
  id,
  value,
  onChange,
  onBlur,
  disabled,
  invalid,
  placeholder,
}: {
  id: string;
  value: unknown;
  onChange: (v: string | undefined) => void;
  onBlur: () => void;
  disabled?: boolean;
  invalid?: boolean;
  placeholder?: string;
}) {
  const text = typeof value === "string" ? value : "";
  const presetsText = useSetting("ui.forms.cron.presets");
  const count = useSetting("ui.forms.cron.preview_count");
  const spring = useSpring("snappy");
  const presets = useMemo(
    () =>
      presetsText
        .split(",")
        .map((p) => p.trim())
        .flatMap((expr) => {
          const e = explainCron(expr);
          return e.ok ? [{ expr, label: e.text.replace(/ UTC$/, "") }] : [];
        }),
    [presetsText],
  );
  const explained = text ? explainCron(text) : null;
  const now = useMinute();
  const runs = explained?.ok && count > 0 ? nextRuns(explained.cron, new Date(now), count) : [];
  const norm = (s: string) => s.trim().replace(/\s+/g, " ");

  return (
    <div className="flex flex-col gap-2">
      <Input
        id={id}
        mono
        disabled={disabled}
        spellCheck={false}
        autoComplete="off"
        aria-invalid={invalid || undefined}
        placeholder={placeholder ?? "0 3 * * *"}
        value={text}
        onBlur={onBlur}
        onChange={(e) => onChange(e.target.value === "" ? undefined : e.target.value)}
      />
      <fieldset className="flex flex-wrap gap-1" aria-label="Presets">
        {presets.map((p) => {
          const on = norm(text) === norm(p.expr);
          return (
            <button
              key={p.expr}
              type="button"
              title={p.expr}
              disabled={disabled}
              aria-pressed={on}
              onClick={() => onChange(on ? undefined : p.expr)}
              className={cn(
                "h-6 rounded-full px-2 text-2xs font-medium transition-[background-color,color,scale,box-shadow] duration-150 ease-out active:scale-[0.96] k-ring",
                on ? "bg-accent/16 text-accent shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-accent)_40%,transparent)]" : "bg-surface-2 text-fg-muted shadow-[0_0_0_1px_var(--color-line)] hover:text-fg",
              )}
            >
              {p.label}
            </button>
          );
        })}
      </fieldset>
      <AnimatePresence initial={false}>
        {runs.length > 0 && (
          <motion.ol
            key="runs"
            aria-label="Next runs"
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0 }}
            transition={spring}
            className="overflow-hidden"
          >
            {runs.map((d, i) => (
              <li key={i} className="flex h-5 items-center gap-2 text-2xs">
                <span className={cn("size-1 rounded-full", i === 0 ? "bg-live" : "bg-fg-faint")} />
                <span className="font-mono text-fg-muted tabular" title={d.toString()}>
                  {when.format(d)} UTC
                </span>
                <span className="text-fg-subtle">{until(d.getTime() - now)}</span>
              </li>
            ))}
          </motion.ol>
        )}
      </AnimatePresence>
    </div>
  );
}

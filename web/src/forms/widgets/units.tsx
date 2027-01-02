// Size and speed controls: free-text unit fields ("512mb", "30s") and the
// sliders that pair with them. Sliders snap (sizes to ui.forms.bytes.snap,
// speeds to the ui.forms.rate.steps stops); the text field is never snapped,
// so an exact value is always one keystroke away. Alt while dragging = fine.
import { useMemo, useState, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { bytes } from "@/lib/format";
import { useSetting } from "@/settings/store";
import { Input } from "@/ui/input";
import { Slider } from "@/ui/slider";
import { formatBytes, formatDuration, parseBytes, parseDuration } from "../validate";

export type Common = { id: string; disabled?: boolean; onBlur: () => void; placeholder?: string; "aria-invalid"?: boolean; "aria-describedby"?: string };

export function Unit({ children }: { children: ReactNode }) {
  return (
    <span className="pointer-events-none absolute top-1/2 right-2.5 -translate-y-1/2 font-mono text-2xs text-fg-subtle">{children}</span>
  );
}

/** Durations ("30s") and sizes ("512mb"): free text, parsed on the fly; number schemas store ms or bytes. */
export function UnitText({
  kind,
  numeric,
  value,
  onChange,
  compact,
  suffix,
  zeroLabel,
  format,
  ...common
}: Common & {
  kind: "duration" | "bytes";
  numeric: boolean;
  value: unknown;
  onChange: (v: unknown) => void;
  /** Next to a slider: no exact-value readout inside the box (it moves to the tooltip). */
  compact?: boolean;
  /** A fixed unit shown at the end, e.g. "/s". */
  suffix?: string;
  /** 0 shows as an empty field with this placeholder ("Unlimited"); clearing the field stores 0. */
  zeroLabel?: string;
  /** How a number is shown, in place of the exact formatter. */
  format?: (n: number) => string;
}) {
  const fmt = format ?? (kind === "duration" ? formatDuration : formatBytes);
  const parse = kind === "duration" ? parseDuration : parseBytes;
  const shown = typeof value === "number" ? (zeroLabel && value === 0 ? "" : fmt(value)) : ((value as string) ?? "");
  const [text, setText] = useState(shown);
  // Follow outside changes (reset, defaults, the slider) without fighting the user's typing.
  const [last, setLast] = useState(shown);
  if (shown !== last) {
    setLast(shown);
    if (typeof value !== "string") setText(shown);
  }
  const parsed = parse(text);
  // Human units, and only when they tell the user something new: "3500mb" → "3.5gb", never "3.5gb" → "3.5gb".
  const human =
    parsed === null
      ? ""
      : kind === "duration"
        ? parsed >= 1000
          ? `${(parsed / 1000).toLocaleString()}s`
          : `${parsed}ms`
        : bytes(parsed, 2).replace(/(\.\d*?)0+(?=[a-z])/, "$1").replace(/\.(?=[a-z])/, "");
  const exact = text && human && human !== text.trim().toLowerCase().replace(/\s+/g, "") ? human : null;
  return (
    <div className="relative">
      <Input
        {...common}
        mono
        spellCheck={false}
        title={compact && exact ? exact : undefined}
        className={cn(compact ? (suffix ? "pr-7" : "pr-2.5") : exact && "pr-20")}
        placeholder={zeroLabel ?? common.placeholder ?? (kind === "duration" ? "30s" : "512mb")}
        value={text}
        onChange={(e) => {
          const t = e.target.value;
          setText(t);
          const p = parse(t);
          if (t === "") onChange(zeroLabel ? 0 : undefined);
          else if (numeric) onChange(p ?? t);
          else onChange(t);
        }}
      />
      {suffix ? <Unit>{suffix}</Unit> : !compact && exact && <Unit>{exact}</Unit>}
    </div>
  );
}

const MB = 1024 ** 2;

/** A slider's size in MB, or in GB when that is exact to two decimals ("1.5gb", "1034mb"). A typed value that isn't whole MB keeps its exact form, so nothing is rounded away while typing. */
export function mbOrGb(n: number): string {
  if (n % MB !== 0) return formatBytes(n);
  const g = +(n / 1024 ** 3).toFixed(2);
  return n >= 1024 ** 3 && parseBytes(`${g}gb`) === n ? `${g}gb` : `${n / MB}mb`;
}

/** Tracks Alt for fine control while a slider is used. */
function useFine() {
  const [fine, setFine] = useState(false);
  const track = (e: React.PointerEvent | React.KeyboardEvent) => e.altKey !== fine && setFine(e.altKey);
  const handlers = { onPointerDownCapture: track, onPointerMoveCapture: track, onKeyDownCapture: track, onKeyUpCapture: track };
  return [fine, handlers] as const;
}

/**
 * A bounded size (memory, disk): a slider that snaps to ui.forms.bytes.snap (hold Alt for fine control),
 * next to the text field for typing an exact value, which is never snapped.
 */
export function BytesSlider({
  title,
  min,
  max,
  value,
  readOnly,
  onChange,
  ...common
}: Common & { title: string; min: number; max: number; value: unknown; readOnly?: boolean; onChange: (v: unknown) => void }) {
  const snap = useSetting("ui.forms.bytes.snap");
  const [fine, handlers] = useFine();
  const snapping = snap > 0 && !fine;
  const cur = typeof value === "number" ? value : min;
  // Alt moves in whole MB, so a dragged value never lands on kb or bytes.
  const step = snapping ? snap : MB;
  const toSnap = (v: number) => Math.min(max, Math.max(min, Math.round(v / step) * step));
  return (
    <div className="flex items-center gap-3">
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- only reads the Alt key for fine control */}
      <div className="min-w-0 flex-1" {...handlers}>
        <Slider
          aria-label={title}
          // The thumb overhangs the track ends by half its width; the value is shown in the field instead.
          className="pl-[7px] [&>span:last-child]:hidden"
          value={Math.min(max, Math.max(min, cur))}
          min={min}
          max={max}
          step={step}
          onChange={(x) => !readOnly && onChange(toSnap(x))}
        />
      </div>
      <div className="w-24 shrink-0">
        <UnitText {...common} kind="bytes" numeric compact format={mbOrGb} value={value} onChange={onChange} />
      </div>
    </div>
  );
}

/** The ui.forms.rate.steps stops in bytes, ascending, 0 first. */
export function parseSteps(text: string): number[] {
  const out = text
    .split(",")
    .map((t) => parseBytes(t.trim()))
    .filter((n): n is number => n !== null);
  return [...new Set([0, ...out])].sort((a, b) => a - b);
}

/** Index of the stop nearest to v (log distance, so 3 MB/s sits between 2 and 5). */
export function nearestStep(steps: number[], v: number): number {
  if (v <= 0) return 0;
  let best = 1;
  for (let i = 1; i < steps.length; i++)
    if (Math.abs(Math.log(steps[i]!) - Math.log(v)) < Math.abs(Math.log(steps[best]!) - Math.log(v))) best = i;
  return Math.min(best, steps.length - 1);
}

/** A speed limit in bytes per second, 0 = unlimited: a slider over ui.forms.rate.steps plus an exact field. */
export function RateSlider({
  title,
  max,
  value,
  readOnly,
  onChange,
  ...common
}: Common & { title: string; max?: number; value: unknown; readOnly?: boolean; onChange: (v: unknown) => void }) {
  const stepsText = useSetting("ui.forms.rate.steps");
  const steps = useMemo(() => {
    const all = parseSteps(stepsText);
    return max === undefined ? all : all.filter((s) => s <= max);
  }, [stepsText, max]);
  const cur = typeof value === "number" ? value : 0;
  const idx = nearestStep(steps, cur);
  return (
    <div className="flex items-center gap-3">
      <div className="min-w-0 flex-1">
        <Slider
          aria-label={title}
          className="pl-[7px] [&>span:last-child]:hidden"
          value={idx}
          min={0}
          max={Math.max(1, steps.length - 1)}
          step={1}
          onChange={(i) => !readOnly && steps[i] !== undefined && steps[i] !== cur && onChange(steps[i])}
        />
      </div>
      <div className="w-28 shrink-0">
        <UnitText {...common} kind="bytes" numeric compact suffix="/s" zeroLabel="Unlimited" value={value ?? 0} onChange={onChange} />
      </div>
    </div>
  );
}

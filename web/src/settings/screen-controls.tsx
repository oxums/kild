// One control per setting kind for the Settings screen.
import { AnimatePresence, motion } from "motion/react";
import { useMemo, useRef, useState } from "react";
import { formatDuration } from "@/forms/validate";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { Input, Textarea } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Slider } from "@/ui/slider";
import { Switch } from "@/ui/switch";
import { Tip } from "@/ui/tooltip";
import { LimitControl } from "@/buildlimits/LimitControl";
import { AiWidget } from "./ai/controls";
import { HostsControl } from "./hosts/HostsControl";
import { formatTime, fromMs, nearestStop, numberIn, parseLadder, parseTime, snapPoints, spokenTime, timeBase, toMs, UNIT_MS, unitFor } from "./duration";
import { InstanceControl } from "./instance-control";
import { exactHuman, formatHuman, humanUnit, parseHuman } from "./number-format";
import { useSetting } from "./store";
import type { SettingDef } from "./types";

export type Change = (value: unknown, opts?: { debounce?: boolean }) => void;

const HEX = /^#[0-9a-f]{6}$/i;

/** scope: the raw ?scope= the screen edits at (the AI widgets list what resolves there). */
export function SettingControl({ def, value, onChange, id, scope }: { def: SettingDef; value: unknown; onChange: Change; id: string; scope?: string }) {
  if (def.widget?.startsWith("ai-")) return <AiWidget def={def} value={value} onChange={onChange} id={id} scope={scope} />;
  if (def.widget === "build-limit") return <LimitControl def={def} value={Number(value)} onChange={onChange} id={id} scope={scope} />;
  if (def.widget === "hosts") return <HostsControl def={def} value={value} onChange={onChange} id={id} />;
  if (def.widget === "textarea") return <NotesControl id={id} value={String(value ?? "")} onChange={onChange} />;
  if (def.widget === "node-listen") return <ListenControl id={id} value={String(value ?? "")} onChange={onChange} />;
  if (def.widget?.startsWith("instance:"))
    return <InstanceControl def={def} value={value} onChange={onChange} id={id} fallback={<TextControl id={id} value={String(value ?? "")} onChange={onChange} />} />;
  switch (def.kind) {
    case "bool":
      return <Switch id={id} aria-label={def.title} checked={!!value} onCheckedChange={(v) => onChange(v)} />;
    case "enum": {
      const opts = def.options ?? [];
      return opts.length <= 4 ? (
        <Segmented size="sm" aria-label={def.title} value={String(value)} onChange={(v) => onChange(v)} items={opts.map((o) => ({ value: o, label: o || "any" }))} />
      ) : (
        <Select aria-label={def.title} value={String(value)} onChange={(v) => onChange(v)} items={opts.map((o) => ({ value: o, label: o }))} />
      );
    }
    case "color":
      return <ColorControl id={id} def={def} value={String(value ?? "")} onChange={onChange} />;
    case "int":
    case "float":
    case "duration":
      if (def.zero || humanUnit(def.unit)) return <FriendlyNumberControl id={id} def={def} value={Number(value)} onChange={onChange} />;
      if (timeBase(def)) return <TimeControl id={id} def={def} value={Number(value)} onChange={onChange} />;
      return <NumberControl id={id} def={def} value={Number(value)} onChange={onChange} />;
    case "json":
      return (
        <JsonControl id={id} value={value} onChange={onChange} />
      );
    default:
      return <TextControl id={id} value={String(value ?? "")} onChange={onChange} secret={def.secret} />;
  }
}

function NumberControl({ def, value, onChange, id }: { def: SettingDef; value: number; onChange: Change; id: string }) {
  const [text, setText] = useState<string | null>(null);
  const ranged = def.min !== undefined && def.max !== undefined;
  const step = def.step ?? (def.kind === "float" ? 0.01 : 1);
  const commit = (t: string) => {
    setText(null);
    let n = Number(t);
    if (t.trim() === "" || !Number.isFinite(n)) return;
    if (def.kind !== "float") n = Math.round(n);
    if (def.min !== undefined) n = Math.max(def.min, n);
    if (def.max !== undefined) n = Math.min(def.max, n);
    if (n !== value) onChange(n);
  };
  return (
    <div className="flex w-full items-center gap-3">
      {ranged && (
        <Slider
          aria-label={def.title}
          className="flex-1 [&>span:last-child]:hidden"
          value={value}
          min={def.min!}
          max={def.max!}
          step={step}
          onChange={(v) => onChange(v, { debounce: true })}
        />
      )}
      <div className="relative shrink-0">
        <Input
          id={id}
          type="number"
          inputMode="decimal"
          min={def.min}
          max={def.max}
          step={step}
          className="h-7 min-w-[88px] text-right font-mono text-xs tabular"
          // Sized for the longest value the range allows plus the unit, so digits never slide under the unit.
          style={{
            width: `calc(${Math.max(String(def.max ?? 99999).length, String(def.min ?? 0).length, 4) + (step < 1 ? 3 : 0)}ch + ${def.unit ? `${def.unit.length * 0.85}ch + 22px` : "20px"})`,
            paddingRight: def.unit ? `calc(${def.unit.length * 0.85}ch + 12px)` : undefined,
          }}
          value={text ?? String(+value.toFixed(4))}
          onChange={(e) => setText(e.target.value)}
          onBlur={(e) => commit(e.target.value)}
          onKeyDown={(e) => e.key === "Enter" && commit(e.currentTarget.value)}
        />
        {def.unit && (
          <span className="pointer-events-none absolute top-1/2 right-2 -translate-y-1/2 font-mono text-[10px] text-fg-subtle">{def.unit}</span>
        )}
      </div>
      {def.kind === "duration" && value >= 1000 && (
        <span className="w-12 shrink-0 font-mono text-[10px] text-fg-subtle tabular">{formatDuration(value)}</span>
      )}
    </div>
  );
}

/** A time setting: milliseconds and a plain slider when its range is short (ui.forms.duration.ms_max), else DurationControl. */
function TimeControl({ def, value, onChange, id }: { def: SettingDef; value: number; onChange: Change; id: string }) {
  const msMax = useSetting("ui.forms.duration.ms_max");
  const base = timeBase(def)!;
  if (def.max !== undefined && def.max * base <= msMax) return <NumberControl id={id} def={def} value={value} onChange={onChange} />;
  return <DurationControl id={id} def={def} value={value} onChange={onChange} base={base} />;
}

/**
 * A time in the unit it reads best in ("30 s", "10 min", "1 d"; see ./duration). The
 * slider moves over human stops (ui.forms.duration.steps), so arrows and drags land on
 * 1, 2, 5, 10, 15, 30 s, 1 min… like macOS Energy Saver's sleep slider and Grafana's
 * refresh picker. The field takes a plain number in the shown unit or a suffix
 * ("90s", "5m", "1h 30m"), and ↑/↓ in it step through the same stops. Storage is
 * unchanged: ms for durations, the declared unit for ints.
 */
function DurationControl({ def, value, onChange, id, base }: { def: SettingDef; value: number; onChange: Change; id: string; base: number }) {
  const ladderText = useSetting("ui.forms.duration.steps");
  const spring = useSpring("bouncy");
  const cancelled = useRef(false);
  const [text, setText] = useState<string | null>(null);
  const ms = toMs(value, base);
  const unit = unitFor(ms, base);
  const ranged = def.min !== undefined && def.max !== undefined;
  const lo = ranged ? toMs(def.min!, base) : 0;
  const hi = ranged ? toMs(def.max!, base) : 0;
  const stops = useMemo(() => (ranged ? snapPoints(parseLadder(ladderText), lo, hi, base) : []), [ranged, ladderText, lo, hi, base]);
  const save = (nextMs: number, debounce?: boolean) => {
    let n = fromMs(nextMs, base, def.kind);
    if (def.min !== undefined) n = Math.max(def.min, n);
    if (def.max !== undefined) n = Math.min(def.max, n);
    if (n !== value) onChange(n, debounce ? { debounce: true } : undefined);
  };
  const commit = (t: string) => {
    setText(null);
    const next = parseTime(t, unit);
    if (next !== undefined) save(next); // unreadable: back to the stored value
  };
  const nudge = (dir: 1 | -1) => {
    if (!stops.length) return save(Math.max(0, ms + dir * UNIT_MS[unit]));
    const i = nearestStop(stops, ms);
    // Off a stop (a typed 40 s), the first press lands on the neighbouring stop in that direction.
    const j = stops[i] === ms || (dir > 0 ? stops[i]! < ms : stops[i]! > ms) ? i + dir : i;
    save(stops[Math.max(0, Math.min(stops.length - 1, j))]!);
  };
  // A typed suffix ("5m") speaks for itself: the unit label steps aside.
  const typedUnit = text !== null && /[a-z]/i.test(text);
  return (
    <div className="flex w-full items-center gap-3">
      {ranged && stops.length > 1 && (
        <Slider
          aria-label={def.title}
          className="flex-1 [&>span:last-child]:hidden"
          value={nearestStop(stops, ms)}
          min={0}
          max={stops.length - 1}
          step={1}
          valueText={(i) => spokenTime(stops[i] ?? ms, base)}
          onChange={(i) => stops[i] !== undefined && save(stops[i], true)}
        />
      )}
      {/* Always mounted: a Tip that unmounts on focus would remount the field and drop focus. */}
      <Tip content={`${spokenTime(ms, base)} · ${value.toLocaleString("en-US")} ${def.unit ?? "ms"}`}>
        <div className="relative shrink-0">
          <Input
            id={id}
            spellCheck={false}
            autoComplete="off"
            aria-label={def.title}
            // Fixed width: "1 d" and "86400 s" sit in the same box, so nothing beside it moves when the unit changes.
            className="h-7 w-28 pr-9 text-right font-mono text-xs tabular"
            placeholder="e.g. 5m"
            value={text ?? numberIn(ms, unit)}
            onFocus={(e) => e.currentTarget.select()}
            onChange={(e) => setText(e.target.value)}
            onBlur={(e) => {
              if (cancelled.current) cancelled.current = false;
              else commit(e.target.value);
            }}
            onKeyDown={(e) => {
              if (e.key === "Enter") commit(e.currentTarget.value);
              else if (e.key === "ArrowUp" || e.key === "ArrowDown") {
                e.preventDefault();
                setText(null);
                nudge(e.key === "ArrowUp" ? 1 : -1);
              } else if (e.key === "Escape") {
                cancelled.current = true;
                setText(null);
                e.currentTarget.blur();
              }
            }}
          />
          <span className="pointer-events-none absolute inset-y-0 right-2 flex w-6 items-center justify-end overflow-hidden font-mono text-[10px] text-fg-subtle">
            <AnimatePresence initial={false} mode="popLayout">
              {!typedUnit && (
                <motion.span
                  key={unit}
                  initial={{ opacity: 0, y: 8, filter: "blur(2px)" }}
                  animate={{ opacity: 1, y: 0, filter: "blur(0px)" }}
                  exit={{ opacity: 0, y: -8, filter: "blur(2px)" }}
                  transition={spring}
                >
                  {unit}
                </motion.span>
              )}
            </AnimatePresence>
          </span>
        </div>
      </Tip>
    </div>
  );
}

/**
 * A number shown the way people read it (16k tokens, 48 KB) with the exact value on
 * hover and while editing; suffixes can be typed back ("16k", "1.5m", "64kb"). When 0
 * means something (def.zero: "No limit", "Provider default"), a chip says so instead
 * of a slider parked at 0; pressing it opens the field to type a value.
 */
function FriendlyNumberControl({ def, value, onChange, id }: { def: SettingDef; value: number; onChange: Change; id: string }) {
  const unit = humanUnit(def.unit);
  const spring = useSpring("bouncy");
  const input = useRef<HTMLInputElement>(null);
  const cancelled = useRef(false);
  const [text, setText] = useState<string | null>(null);
  const [focused, setFocused] = useState(false);
  // The chip was turned off: the field shows, empty, until a value is typed.
  const [opening, setOpening] = useState(false);
  const isZero = !!def.zero && value === 0 && !opening;
  // A time ("No limit"-style durations) reads in its best unit, like DurationControl.
  const base = timeBase(def);
  const fmt = (n: number) => (base ? formatTime(toMs(n, base), base) : unit ? formatHuman(n, unit) : String(n));
  const parse = (t: string) => {
    if (unit) return parseHuman(t, unit);
    if (base) {
      const ms = parseTime(t, unitFor(toMs(value, base), base));
      return ms === undefined ? undefined : ms / base;
    }
    const n = Number(t);
    return t.trim() && Number.isFinite(n) ? n : undefined;
  };
  const commit = (t: string) => {
    setText(null);
    setOpening(false);
    let n = parse(t);
    if (n === undefined) return; // not a number: back to the stored value
    if (def.kind !== "float") n = Math.round(n);
    if (def.min !== undefined) n = Math.max(def.min, n);
    if (def.max !== undefined) n = Math.min(def.max, n);
    if (n !== value) onChange(n);
  };
  const shown = text ?? (focused ? (value === 0 && opening ? "" : base ? fmt(value) : String(value)) : value === 0 && def.zero ? "" : fmt(value));
  const exact = unit
    ? exactHuman(value, unit)
    : base
      ? `${spokenTime(toMs(value, base), base)} · ${value.toLocaleString("en-US")} ${def.unit ?? "ms"}`
      : `${value}${def.unit ? ` ${def.unit}` : ""}`;
  return (
    <div className="flex w-full items-center justify-end gap-2">
      {def.zero && (
        <Tip content={isZero ? `Set a value instead of “${def.zero}”` : `Use “${def.zero}” (0)`}>
          <button
            type="button"
            aria-pressed={isZero}
            onClick={() => {
              if (isZero) {
                setOpening(true);
                requestAnimationFrame(() => input.current?.focus());
              } else {
                setOpening(false);
                setText(null);
                if (value !== 0) onChange(0);
              }
            }}
            className={cn(
              "h-7 shrink-0 rounded-full px-2.5 text-xs font-medium whitespace-nowrap transition-[background-color,color,box-shadow,scale] duration-150 ease-out active:scale-95 k-ring",
              isZero ? "bg-accent/15 text-accent" : "text-fg-subtle shadow-[0_0_0_1px_var(--color-line)] hover:text-fg",
            )}
          >
            {def.zero}
          </button>
        </Tip>
      )}
      <AnimatePresence initial={false} mode="popLayout">
        {!isZero && (
          <motion.div key="field" className="relative shrink-0" initial={{ opacity: 0, scale: 0.9, filter: "blur(2px)" }} animate={{ opacity: 1, scale: 1, filter: "blur(0px)" }} exit={{ opacity: 0, scale: 0.9, filter: "blur(2px)" }} transition={spring}>
            <Tip content={focused ? undefined : exact}>
              <Input
                ref={input}
                id={id}
                inputMode="decimal"
                spellCheck={false}
                autoComplete="off"
                aria-label={def.title}
                placeholder={unit === "tokens" ? "e.g. 100k" : unit === "B" ? "e.g. 64 KB" : base ? "e.g. 5m" : undefined}
                className={cn("h-7 w-28 text-right font-mono text-xs tabular", unit === "tokens" && "pr-14")}
                value={shown}
                onFocus={() => setFocused(true)}
                onChange={(e) => setText(e.target.value)}
                onBlur={(e) => {
                  setFocused(false);
                  if (cancelled.current) cancelled.current = false;
                  else commit(e.target.value);
                }}
                onKeyDown={(e) => {
                  if (e.key === "Enter") commit(e.currentTarget.value);
                  if (e.key === "Escape") {
                    cancelled.current = true;
                    setText(null);
                    setOpening(false);
                    e.currentTarget.blur();
                  }
                }}
              />
            </Tip>
            {unit === "tokens" && <span className="pointer-events-none absolute top-1/2 right-2 -translate-y-1/2 font-mono text-[10px] text-fg-subtle">tokens</span>}
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

function ColorControl({ value, onChange, id, def }: { value: string; onChange: Change; id: string; def: SettingDef }) {
  const [text, setText] = useState<string | null>(null);
  const shown = text ?? value;
  const commit = () => {
    if (text === null) return;
    const v = text.startsWith("#") ? text : `#${text}`;
    setText(null);
    if (HEX.test(v) && v.toLowerCase() !== value.toLowerCase()) onChange(v.toLowerCase());
  };
  return (
    <div className="flex items-center gap-2">
      <svg aria-hidden width="44" height="16" viewBox="0 0 44 16" className="shrink-0">
        <path d="M1 12 C 7 12, 9 4, 15 6 S 24 13, 30 8 S 38 2, 43 4" fill="none" stroke={HEX.test(value) ? value : "currentColor"} strokeWidth="1.6" strokeLinecap="round" />
      </svg>
      <label
        className="relative size-7 shrink-0 cursor-pointer overflow-hidden rounded-full shadow-[0_0_0_1px_var(--color-line-strong),inset_0_0_0_2px_color-mix(in_oklab,var(--color-scrim)_25%,transparent)] transition-[scale] duration-150 ease-out active:scale-[0.92]"
        style={{ background: HEX.test(value) ? value : undefined }}
        title={`Pick ${def.title.toLowerCase()} colour`}
      >
        <input
          type="color"
          aria-label={`${def.title} colour`}
          value={HEX.test(value) ? value : "#000000"}
          onChange={(e) => onChange(e.target.value, { debounce: true })}
          className="absolute inset-0 cursor-pointer opacity-0"
        />
      </label>
      <Input
        id={id}
        mono
        spellCheck={false}
        maxLength={7}
        aria-invalid={(text !== null && !HEX.test(text.startsWith("#") ? text : `#${text}`)) || undefined}
        className="h-7 w-[84px] text-xs uppercase"
        value={shown}
        onChange={(e) => setText(e.target.value)}
        onBlur={commit}
        onKeyDown={(e) => e.key === "Enter" && commit()}
      />
    </div>
  );
}

/** Where nodes connect (widget "node-listen", cluster.listen): an address, or this server's Tailscale address alone. */
function ListenControl({ value, onChange, id }: { value: string; onChange: Change; id: string }) {
  const alone = value === "tailscale";
  const [before, setBefore] = useState(""); // what the switch goes back to
  if (!alone && value !== before) setBefore(value);
  return (
    <div className="flex flex-col items-end gap-2">
      {/* oxlint-disable-next-line jsx-a11y/label-has-associated-control -- the switch is inside */}
      <label className="flex items-center gap-2 text-xs text-fg-muted">
        Tailscale only
        <Switch aria-label="Tailscale only" checked={alone} onCheckedChange={(on) => onChange(on ? "tailscale" : before)} />
      </label>
      <TextControl id={id} value={alone ? "" : value} disabled={alone} onChange={onChange} />
    </div>
  );
}

function TextControl({ value, onChange, id, secret, disabled }: { value: string; onChange: Change; id: string; secret?: boolean; disabled?: boolean }) {
  const [text, setText] = useState<string | null>(null);
  const commit = () => {
    if (text !== null && text !== value) onChange(text);
    setText(null);
  };
  return (
    <Input
      id={id}
      type={secret ? "password" : "text"}
      disabled={disabled}
      className="h-7 w-56 text-xs"
      value={text ?? value}
      onChange={(e) => setText(e.target.value)}
      onBlur={commit}
      onKeyDown={(e) => e.key === "Enter" && commit()}
    />
  );
}

/** Several lines of text (widget "textarea", e.g. the assistant's notes): saved on blur or ⌘/Ctrl+Enter. */
function NotesControl({ value, onChange, id }: { value: string; onChange: Change; id: string }) {
  const [text, setText] = useState<string | null>(null);
  const commit = () => {
    if (text !== null && text !== value) onChange(text);
    setText(null);
  };
  return (
    <Textarea
      id={id}
      rows={4}
      className="w-72 text-xs"
      value={text ?? value}
      onChange={(e) => setText(e.target.value)}
      onBlur={commit}
      onKeyDown={(e) => (e.metaKey || e.ctrlKey) && e.key === "Enter" && commit()}
    />
  );
}

function JsonControl({ value, onChange, id }: { value: unknown; onChange: Change; id: string }) {
  const [text, setText] = useState<string | null>(null);
  const [bad, setBad] = useState(false);
  const commit = () => {
    if (text === null) return;
    try {
      onChange(JSON.parse(text));
      setText(null);
      setBad(false);
    } catch {
      setBad(true);
    }
  };
  return (
    <Textarea
      id={id}
      mono
      spellCheck={false}
      aria-invalid={bad || undefined}
      className="w-72 text-xs"
      value={text ?? JSON.stringify(value, null, 2)}
      onChange={(e) => setText(e.target.value)}
      onBlur={commit}
    />
  );
}

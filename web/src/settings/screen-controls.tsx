// One control per setting kind for the Settings screen.
import { AnimatePresence, motion } from "motion/react";
import { useRef, useState } from "react";
import { formatDuration } from "@/forms/validate";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { Input, Textarea } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Slider } from "@/ui/slider";
import { Switch } from "@/ui/switch";
import { Tip } from "@/ui/tooltip";
import { AiWidget } from "./ai/controls";
import { InstanceControl } from "./instance-control";
import { exactHuman, formatHuman, humanUnit, parseHuman } from "./number-format";
import type { SettingDef } from "./types";

export type Change = (value: unknown, opts?: { debounce?: boolean }) => void;

const HEX = /^#[0-9a-f]{6}$/i;

/** scope: the raw ?scope= the screen edits at (the AI widgets list what resolves there). */
export function SettingControl({ def, value, onChange, id, scope }: { def: SettingDef; value: unknown; onChange: Change; id: string; scope?: string }) {
  if (def.widget?.startsWith("ai-")) return <AiWidget def={def} value={value} onChange={onChange} id={id} scope={scope} />;
  if (def.widget === "textarea") return <NotesControl id={id} value={String(value ?? "")} onChange={onChange} />;
  if (def.widget?.startsWith("instance:"))
    return <InstanceControl def={def} value={value} onChange={onChange} id={id} fallback={<TextControl id={id} value={String(value ?? "")} onChange={onChange} />} />;
  switch (def.kind) {
    case "bool":
      return <Switch id={id} aria-label={def.title} checked={!!value} onCheckedChange={(v) => onChange(v)} />;
    case "enum": {
      const opts = def.options ?? [];
      return opts.length <= 4 ? (
        <Segmented size="sm" aria-label={def.title} value={String(value)} onChange={(v) => onChange(v)} items={opts.map((o) => ({ value: o, label: o }))} />
      ) : (
        <Select aria-label={def.title} value={String(value)} onChange={(v) => onChange(v)} items={opts.map((o) => ({ value: o, label: o }))} />
      );
    }
    case "color":
      return <ColorControl id={id} def={def} value={String(value ?? "")} onChange={onChange} />;
    case "int":
    case "float":
    case "duration":
      return def.zero || humanUnit(def.unit) ? (
        <FriendlyNumberControl id={id} def={def} value={Number(value)} onChange={onChange} />
      ) : (
        <NumberControl id={id} def={def} value={Number(value)} onChange={onChange} />
      );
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
  const fmt = (n: number) => (unit ? formatHuman(n, unit) : String(n));
  const parse = (t: string) => {
    if (unit) return parseHuman(t, unit);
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
  const shown = text ?? (focused ? (value === 0 && opening ? "" : String(value)) : value === 0 && def.zero ? "" : fmt(value));
  const exact = unit ? exactHuman(value, unit) : `${value}${def.unit ? ` ${def.unit}` : ""}`;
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
                placeholder={unit === "tokens" ? "e.g. 100k" : unit === "B" ? "e.g. 64 KB" : undefined}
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

function TextControl({ value, onChange, id, secret }: { value: string; onChange: Change; id: string; secret?: boolean }) {
  const [text, setText] = useState<string | null>(null);
  const commit = () => {
    if (text !== null && text !== value) onChange(text);
    setText(null);
  };
  return (
    <Input
      id={id}
      type={secret ? "password" : "text"}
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

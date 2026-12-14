// One control per setting kind for the Settings screen.
import { useState } from "react";
import { formatDuration } from "@/forms/validate";
import { Input, Textarea } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Slider } from "@/ui/slider";
import { Switch } from "@/ui/switch";
import type { SettingDef } from "./types";

export type Change = (value: unknown, opts?: { debounce?: boolean }) => void;

const HEX = /^#[0-9a-f]{6}$/i;

export function SettingControl({ def, value, onChange, id }: { def: SettingDef; value: unknown; onChange: Change; id: string }) {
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

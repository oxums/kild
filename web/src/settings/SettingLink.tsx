// A setting key you can click (docs/18-ui-design.md "Setting links"): the key
// in mono, a tooltip with its title, current value and description, a click
// that opens /settings#<key> with the row lit up, and a context menu with Open,
// Copy key, Copy link and Reset (VS Code's setting gear menu: "Reset Setting",
// "Copy Setting ID", "Copy Setting URL"). SettingText finds keys in any text
// (server errors, hints, doctor fixes) by matching the loaded setting
// definitions, never by guessing from the shape alone.
import { Link } from "@tanstack/react-router";
import { Copy, Link2, RotateCcw, SlidersHorizontal } from "lucide-react";
import { type ReactNode, useEffect, useRef } from "react";
import { writeClipboard } from "@/lib/clipboard";
import { cn } from "@/lib/cn";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { formatTime, timeBase, toMs } from "./duration";
import { findSettingKeys, settingPath, type ScopeRef } from "./links";
import { formatHuman, humanUnit } from "./number-format";
import { resetSetting } from "./screen-write";
import { allDefs, ensureAllDefs, sourceOf, useAllDefs, useResolvedSetting, useSettingDef } from "./store";
import type { SettingDef } from "./types";

// Not panel/ops' copy: toasts render SettingText, and this file stays free of the panel's imports.
async function copy(text: string, what: string) {
  try {
    await writeClipboard(text);
    toast({ title: `Copied ${what}`, tone: "success", duration: 1600 });
  } catch {
    toast({ title: `Couldn't copy ${what}`, description: "The browser blocked clipboard access. Select the text and copy it instead.", tone: "danger" });
  }
}

export function formatSettingValue(def: SettingDef, v: unknown): string {
  if (def.secret) return v === "set" ? "set" : "not set";
  if (v === undefined || v === null || v === "") return "empty";
  if (typeof v === "boolean") return v ? "on" : "off";
  const base = timeBase(def);
  if (base && typeof v === "number") return formatTime(toMs(v, base), base);
  const unit = humanUnit(def.unit);
  if (unit === "B" && typeof v === "number") return formatHuman(v, unit);
  if (typeof v === "object") return JSON.stringify(v);
  return def.unit ? `${String(v)} ${def.unit}` : String(v);
}

export function SettingLink({ k, scope, className }: { k: string; scope?: string; className?: string }) {
  const def = useSettingDef(k);
  const r = useResolvedSetting(k);
  const value = r?.value !== undefined ? r.value : def?.default;
  const source = sourceOf(r);
  const href = settingPath(k, scope);
  const link = useRef<HTMLAnchorElement>(null);
  const overridden = r?.source === "override" && r.ref && !r.locked ? (r.ref as ScopeRef) : undefined;
  const menu = useContextMenu(() => [
    { kind: "item", label: "Open setting", icon: SlidersHorizontal, onSelect: () => link.current?.click() }, // the same way, so that a question with the link in it goes too
    { kind: "separator" },
    { kind: "item", label: "Copy key", icon: Copy, onSelect: () => void copy(k, "key") },
    { kind: "item", label: "Copy link", icon: Link2, onSelect: () => void copy(location.origin + href, "link") },
    { kind: "separator" },
    {
      kind: "item",
      label: "Reset to default…",
      icon: RotateCcw,
      danger: true,
      disabled: r?.locked ? `Set by ${r.locked}` : overridden ? false : "Already the default",
      onSelect: () => void resetWithConfirm(def, k, overridden!),
    },
  ]);
  return (
    <Tip
      content={
        <span className="flex max-w-64 flex-col gap-0.5 py-0.5">
          <span className="font-medium">{def?.title ?? k}</span>
          {def && (
            <span className="text-fg-muted">
              {formatSettingValue(def, value)} <span className="text-fg-subtle">· {r?.locked ? "locked" : source}</span>
            </span>
          )}
          {def?.description && <span className="line-clamp-3 text-fg-subtle">{def.description}</span>}
        </span>
      }
    >
      <Link
        ref={link}
        to="/settings"
        search={scope ? { scope } : {}}
        hash={k}
        onContextMenu={(e) => {
          e.stopPropagation();
          menu(e);
        }}
        className={cn(
          "rounded-[4px] bg-tint/[0.06] px-1 font-mono text-[0.92em] text-fg underline decoration-fg-faint decoration-dotted underline-offset-2 transition-[background-color,color,text-decoration-color] duration-150 hover:bg-accent/15 hover:text-accent hover:decoration-accent k-ring",
          className,
        )}
      >
        {k}
      </Link>
    </Tip>
  );
}

async function resetWithConfirm(def: SettingDef | undefined, key: string, ref: ScopeRef) {
  const where = ref.scope === "user" ? "your override" : ref.id ? `the ${ref.scope} override` : "the instance-wide value";
  const ok = await confirm({
    title: `Reset “${def?.title ?? key}”?`,
    body: `This removes ${where}; the value inherited from the next layer applies at once.`,
    confirmLabel: "Reset",
    danger: true,
  });
  if (ok) await resetSetting(key, ref);
}

/** Plain text with every known setting key as a SettingLink and every `command` in backticks as code that one click selects. Pass `defs` from useAllDefs() in render, so keys become links when defs load. */
export function linkifySettings(text: string, opts: { scope?: string } = {}, defs = allDefs()): ReactNode {
  const known = (k: string) => defs.some((d) => d.key === k);
  const parts = text.split(/`([^`\n]+)`/).flatMap((s, i): (string | { key: string } | { code: string })[] => (i % 2 && !known(s) ? [{ code: s }] : findSettingKeys(s, known)));
  if (parts.length === 1 && typeof parts[0] === "string") return parts[0];
  return parts.map((p, i) =>
    typeof p === "string" ? (
      p
    ) : "code" in p ? (
      <code key={i} className="rounded-[4px] bg-tint/[0.06] px-1 font-mono text-[0.92em] text-fg select-all">
        {p.code}
      </code>
    ) : (
      <SettingLink key={i} k={p.key} scope={opts.scope} />
    ),
  );
}

/**
 * Text that may name settings. Loads every setting definition once (admins see
 * server settings too) and re-renders when they arrive, so a key in a server
 * error is a link even on a page that never opened Settings.
 */
export function SettingText({ text, scope }: { text: string | null | undefined; scope?: string }) {
  const defs = useAllDefs(); // re-renders when they arrive
  const maybe = !!text && /[a-z0-9_]\.[a-z0-9_]/.test(text);
  useEffect(() => {
    if (maybe) void ensureAllDefs();
  }, [maybe]);
  if (!text) return null;
  return <>{linkifySettings(text, { scope }, defs)}</>;
}

/** ReactNode props (hints, bodies, toasts) that are often plain strings: linkify strings, pass the rest through. */
export function settingNode(n: ReactNode): ReactNode {
  return typeof n === "string" ? <SettingText text={n} /> : n;
}

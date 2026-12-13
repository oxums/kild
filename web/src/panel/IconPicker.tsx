// Notion-style icon picker (docs/18-ui-design.md "Icon picker",
// docs/ui/icon-picker-reference.png): tabs Emoji / Icons / Logos / Upload with
// Remove on the right, a filter box with random and skin-tone buttons, a Recent
// row, grouped results and a category bar along the bottom.
//
// Colour row (Icon.color): curated presets (ui.canvas.brand.presets), "Auto"
// and a custom colour well (native <input type=color>, the platform picker, as
// Apple's HIG colour wells do). On the Icons tab it tints every glyph live, on
// the Emoji tab it is the service's brand (wire) colour. One radio group, one
// tab stop, arrow keys move (WAI-ARIA APG radio group), each swatch named in a
// tooltip so colour is never the only cue (Atlassian colour-picker swatches).
// Picking a colour recolours the current icon at once when it is of the open
// tab's kind; otherwise it applies to the next icon picked.
import { Popover } from "@base-ui/react/popover";
import {
  Apple,
  Clock,
  Flag,
  Hand,
  Leaf,
  Lightbulb,
  Plane,
  Shapes,
  Shuffle,
  Smile,
  Sparkles,
  Volleyball,
  type LucideIcon,
} from "lucide-react";
import { motion } from "motion/react";
import { useEffect, useId, useRef, useState, type ReactElement } from "react";
import type { Icon } from "@/api/types";
import { parsePresets } from "@/canvas/brand";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { getSetting, useSetting } from "@/settings/store";
import { IconButton } from "@/ui/button";
import { DropdownMenu } from "@/ui/dropdown";
import { SearchInput } from "@/ui/input";
import { Skeleton } from "@/ui/skeleton";
import { rovingKeys } from "@/ui/roving";
import { Tabs } from "@/ui/tabs";
import { Tip } from "@/ui/tooltip";
import { loadedEmojiList, loadEmojiList, preloadTwemoji, SKIN_TONES, TONE_KEY, withTone, type EmojiGroup } from "./emoji";
import { useLucideMap } from "./lucide";
import { focusOnMount } from "./ops";
import { emojiIcon, Twemoji } from "./Twemoji";

type Tab = "emoji" | "lucide" | "svgl" | "upload";

export function IconPicker({
  value,
  onChange,
  children,
  open,
  onOpenChange,
  side = "bottom",
  align = "start",
}: {
  value?: Icon;
  /** null = Remove. */
  onChange: (icon: Icon | null) => void;
  /** The trigger (the icon itself). */
  children: ReactElement;
  open?: boolean;
  onOpenChange?: (open: boolean) => void;
  side?: "top" | "bottom" | "left" | "right";
  align?: "start" | "center" | "end";
}) {
  const [innerOpen, setInnerOpen] = useState(false);
  const isOpen = open ?? innerOpen;
  const setOpen = (o: boolean) => {
    setInnerOpen(o);
    onOpenChange?.(o);
  };
  return (
    <Popover.Root open={isOpen} onOpenChange={(o) => setOpen(o)}>
      <Popover.Trigger render={children} onMouseEnter={() => {
          loadEmojiList().catch(() => {});
          preloadTwemoji();
        }} />
      <Popover.Portal>
        <Popover.Positioner side={side} align={align} sideOffset={8} collisionPadding={12} className="z-50">
          <Popover.Popup
            className={cn(
              "w-[352px] origin-(--transform-origin) overflow-hidden rounded-lg bg-overlay shadow-float outline-none backdrop-blur-xl",
              "transition-[opacity,scale] duration-[calc(180ms*var(--k-dur,1))] ease-out",
              "data-starting-style:scale-[0.96] data-starting-style:opacity-0 data-ending-style:scale-[0.98] data-ending-style:opacity-0 data-ending-style:duration-[calc(120ms*var(--k-dur,1))]",
            )}
          >
            <PickerBody
              value={value}
              onPick={(icon, keepOpen) => {
                if (icon && !keepOpen) remember(icon);
                onChange(icon);
                if (!keepOpen) setOpen(false);
              }}
            />
          </Popover.Popup>
        </Popover.Positioner>
      </Popover.Portal>
    </Popover.Root>
  );
}

// ---------------------------------------------------------------- recent

const RECENT_KEY = "kild.icons.recent";

function readRecent(): Icon[] {
  try {
    const v = JSON.parse(localStorage.getItem(RECENT_KEY) ?? "[]") as Icon[];
    return Array.isArray(v) ? v : [];
  } catch {
    return [];
  }
}

function remember({ kind, value }: Icon) {
  const icon: Icon = { kind, value }; // recents are glyphs; the colour belongs to the service
  const max = getSetting("ui.icons.recent");
  const next = [icon, ...readRecent().filter((r) => r.kind !== icon.kind || r.value !== icon.value)].slice(0, max);
  localStorage.setItem(RECENT_KEY, JSON.stringify(next));
}

// ---------------------------------------------------------------- body

const toneNames = ["Default", "Light", "Medium-light", "Medium", "Medium-dark", "Dark"];

/** `icon` with colour `c` (none: the icon's own colour). */
function withColor(icon: Icon, c: string | undefined): Icon {
  const { color: _drop, ...plain } = icon;
  return c ? { ...plain, color: c } : plain;
}

function PickerBody({ value, onPick }: { value?: Icon; onPick: (icon: Icon | null, keepOpen?: boolean) => void }) {
  const [tab, setTab] = useState<Tab>(value?.kind === "lucide" ? "lucide" : "emoji");
  const [color, setColor] = useState(value?.color);
  const pick = (icon: Icon | null) => onPick(icon && withColor(icon, color));
  const recolor = (c: string | undefined, commit: boolean) => {
    setColor(c);
    if (commit && value?.value && value.kind === tab && value.color?.toLowerCase() !== c?.toLowerCase()) onPick(withColor(value, c), true);
  };
  const [q, setQ] = useState("");
  const [tone, setTone] = useState(() => Number(localStorage.getItem(TONE_KEY) ?? 0) || 0);
  const randomRef = useRef<() => void>(() => {});
  const pickFirstRef = useRef<() => void>(() => {});

  return (
    <div className="flex flex-col">
      <div className="flex items-center justify-between px-3 pt-1.5">
        <Tabs<Tab>
          aria-label="Icon source"
          value={tab}
          onChange={(t) => {
            setTab(t);
            setQ("");
          }}
          className="shadow-none"
          items={[
            { value: "emoji", label: "Emoji" },
            { value: "lucide", label: "Icons" },
            { value: "svgl", label: "Logos", disabled: "Arrives in P1" },
            { value: "upload", label: "Upload", disabled: "Arrives in P1" },
          ]}
        />
        <button
          type="button"
          onClick={() => pick(null)}
          disabled={!value?.value}
          className="h-8 rounded-xs px-1 text-[13px] text-fg-subtle transition-colors duration-150 hover:text-fg disabled:opacity-40"
        >
          Remove
        </button>
      </div>
      <div className="flex items-center gap-1.5 px-3 pt-2 pb-1">
        <SearchInput
          ref={focusOnMount}
          value={q}
          onChange={setQ}
          placeholder="Filter…"
          className="flex-1"
          onKeyDown={(e) => {
            if (e.key === "Enter") {
              e.preventDefault();
              pickFirstRef.current();
            }
          }}
        />
        <IconButton label="Random" icon={Shuffle} variant="outline" onClick={() => randomRef.current()} />
        {tab === "emoji" && (
          <DropdownMenu
            align="end"
            trigger={
              <button
                type="button"
                aria-label="Skin tone"
                className="grid size-8 place-items-center rounded-sm text-base shadow-[0_0_0_1px_var(--color-line-strong)] transition-[scale,background-color] duration-150 ease-out hover:bg-white/[0.04] active:scale-[0.94]"
              >
                <Twemoji e={toneHand(tone)} size={18} />
              </button>
            }
            entries={toneNames.map((n, i) => ({
              kind: "item" as const,
              label: n,
              icon: emojiIcon(toneHand(i)),
              checked: i === tone,
              onSelect: () => {
                setTone(i);
                localStorage.setItem(TONE_KEY, String(i));
              },
            }))}
          />
        )}
      </div>
      <ColourRow
        value={color}
        onChange={recolor}
        groupLabel={tab === "lucide" ? "Icon colour" : "Brand colour"}
        autoHint={tab === "lucide" ? "Auto: the default glyph colour" : "Auto: taken from the emoji"}
        hint={tab === "lucide" ? "Tints the icon and its wires" : "Colours this service's wires"}
      />
      {tab === "emoji" ? (
        <EmojiGrid q={q} tone={tone} value={value} onPick={pick} randomRef={randomRef} pickFirstRef={pickFirstRef} />
      ) : (
        <LucideGrid q={q} value={value} color={color} onPick={pick} randomRef={randomRef} pickFirstRef={pickFirstRef} />
      )}
    </div>
  );
}

const toneHand = (i: number) => withTone("✋", SKIN_TONES[i] ?? "");

// ---------------------------------------------------------------- shared grid parts

const cell =
  "grid size-8 place-items-center rounded-sm outline-none transition-[background-color,scale] duration-[calc(120ms*var(--k-dur,1))] ease-out " +
  "hover:bg-white/[0.07] focus-visible:bg-white/[0.07] focus-visible:ring-2 focus-visible:ring-accent/60 active:scale-[0.88]";

interface Section {
  id: string;
  label: string;
  icon: LucideIcon;
  items: { key: string; title: string; icon: Icon }[];
}

function useScrollSpy(sections: Section[]) {
  const scroller = useRef<HTMLDivElement>(null);
  const [active, setActive] = useState(sections[0]?.id ?? "");
  const onScroll = () => {
    const el = scroller.current;
    if (!el) return;
    const top = el.scrollTop + 8;
    let cur = sections[0]?.id ?? "";
    for (const s of sections) {
      const h = el.querySelector<HTMLElement>(`[data-section="${s.id}"]`);
      if (h && h.offsetTop - el.offsetTop <= top) cur = s.id;
    }
    setActive(cur);
  };
  const jump = (id: string) => {
    const el = scroller.current;
    const h = el?.querySelector<HTMLElement>(`[data-section="${id}"]`);
    if (el && h) el.scrollTo({ top: h.offsetTop - el.offsetTop, behavior: "smooth" });
    setActive(id);
  };
  return { scroller, active, onScroll, jump };
}

function Grid({
  sections,
  value,
  onPick,
  render,
  empty,
  loading,
  footer,
}: {
  sections: Section[];
  value?: Icon;
  onPick: (icon: Icon) => void;
  render: (icon: Icon) => ReactElement;
  empty: string;
  loading?: boolean;
  footer?: ReactElement;
}) {
  const { scroller, active, onScroll, jump } = useScrollSpy(sections);
  const visible = sections.filter((s) => s.items.length);
  return (
    <>
      <div ref={scroller} onScroll={onScroll} className="relative h-[264px] overflow-y-auto px-2.5 pb-2" style={{ scrollbarGutter: "stable" }}>
        {loading ? (
          <div className="grid grid-cols-9 gap-0.5 pt-6">
            {Array.from({ length: 54 }, (_, i) => (
              <Skeleton key={i} className="m-1 size-6 rounded-sm" />
            ))}
          </div>
        ) : visible.length === 0 ? (
          <div className="grid h-full place-items-center text-xs text-fg-subtle">{empty}</div>
        ) : (
          visible.map((s) => (
            <section key={s.id} data-section={s.id}>
              <h5 className="sticky top-0 z-10 bg-overlay px-0.5 pt-2 pb-1 text-2xs font-medium text-fg-subtle backdrop-blur-md">
                {s.label}
              </h5>
              <div className="grid grid-cols-9 gap-0.5">
                {s.items.map((it) => (
                  <button
                    key={it.key}
                    type="button"
                    title={it.title}
                    aria-label={it.title}
                    onClick={() => onPick(it.icon)}
                    className={cn(cell, value?.kind === it.icon.kind && value.value === it.icon.value && "bg-white/[0.1]")}
                  >
                    {render(it.icon)}
                  </button>
                ))}
              </div>
            </section>
          ))
        )}
        {footer}
      </div>
      <nav aria-label="Categories" className="flex items-center justify-start gap-0.5 border-t border-line px-2 py-1.5">
        {sections.map((s) => (
          <IconButton
            key={s.id}
            label={s.label}
            icon={s.icon}
            size="icon-sm"
            disabled={!s.items.length}
            onClick={() => jump(s.id)}
            className={cn(active === s.id && "bg-white/[0.08] text-fg")}
          />
        ))}
      </nav>
    </>
  );
}

const emojiIcons: Record<string, LucideIcon> = {
  smileys: Smile,
  people: Hand,
  nature: Leaf,
  food: Apple,
  activity: Volleyball,
  travel: Plane,
  objects: Lightbulb,
  symbols: Shapes,
  flags: Flag,
};

type Refs = { randomRef: { current: () => void }; pickFirstRef: { current: () => void } };

function EmojiGrid({ q, tone, value, onPick, randomRef, pickFirstRef }: { q: string; tone: number; value?: Icon; onPick: (i: Icon) => void } & Refs) {
  const [groups, setGroups] = useState<EmojiGroup[] | null>(loadedEmojiList);
  useEffect(() => {
    let alive = true;
    loadEmojiList().then(
      (g) => alive && setGroups(g),
      () => alive && setGroups([]),
    );
    return () => {
      alive = false;
    };
  }, []);
  useSetting("ui.icons.recent");
  const needle = q.trim().toLowerCase();
  const recent = readRecent().filter((r) => r.kind === "emoji");
  const sections: Section[] = [
    {
      id: "recent",
      label: "Recent",
      icon: Clock,
      items: needle ? [] : recent.map((r) => ({ key: `r${r.value}`, title: r.value, icon: r })),
    },
    ...(groups ?? []).map((g) => ({
      id: g.id,
      label: g.label,
      icon: emojiIcons[g.id] ?? Smile,
      items: g.items
        .filter((it) => !needle || it.name.toLowerCase().includes(needle) || it.words.includes(needle))
        .map((it) => {
          const e = it.tone ? withTone(it.e, SKIN_TONES[tone] ?? "") : it.e;
          return { key: it.e, title: it.name, icon: { kind: "emoji" as const, value: e } };
        }),
    })),
  ];
  const all = sections.slice(1).flatMap((s) => s.items);
  useEffect(() => {
    randomRef.current = () => {
      const it = all[Math.floor(Math.random() * all.length)];
      if (it) onPick(it.icon);
    };
    pickFirstRef.current = () => {
      if (all[0] && needle) onPick(all[0].icon);
    };
  });
  return (
    <Grid
      sections={sections}
      value={value}
      onPick={onPick}
      loading={!groups}
      empty={`No emoji match “${q}”`}
      render={(i) => <Twemoji e={i.value} size={22} />}
    />
  );
}

// Icons a deployment platform needs most, shown first.
const SUGGESTED = [
  "Server", "Database", "Globe", "Cloud", "Box", "Boxes", "Container", "Cpu", "HardDrive", "Network", "Router", "Workflow",
  "Zap", "Rocket", "Bot", "Brain", "Code", "Terminal", "Braces", "FileCode", "GitBranch", "Github", "Webhook", "Plug",
  "Mail", "MessageSquare", "Bell", "Calendar", "Clock", "Timer", "Lock", "Key", "Shield", "ShieldCheck", "User", "Users",
  "ShoppingCart", "CreditCard", "Wallet", "ChartLine", "ChartBar", "Activity", "Gauge", "Search", "Image", "Video", "Music", "Camera",
  "Layers", "Layout", "LayoutDashboard", "Monitor", "Smartphone", "Gamepad2", "Sparkles", "Star", "Heart", "Flame", "Leaf", "Coffee",
];

function words(name: string) {
  return name.replace(/([a-z])([A-Z0-9])/g, "$1 $2").toLowerCase();
}

function LucideGrid({ q, value, color, onPick, randomRef, pickFirstRef }: { q: string; value?: Icon; color?: string; onPick: (i: Icon) => void } & Refs) {
  const map = useLucideMap();
  const page = useSetting("ui.icons.page");
  const [limit, setLimit] = useState(page);
  const sentinel = useRef<HTMLDivElement>(null);
  const needle = q.trim().toLowerCase();
  const names = map ? Object.keys(map) : [];
  const matches = needle ? names.filter((n) => words(n).includes(needle) || n.toLowerCase().includes(needle.replace(/\s+/g, ""))) : names;
  const recent = readRecent().filter((r) => r.kind === "lucide" && map?.[r.value]);
  const toItem = (n: string) => ({ key: n, title: words(n), icon: { kind: "lucide" as const, value: n } });
  const sections: Section[] = [
    { id: "recent", label: "Recent", icon: Clock, items: needle ? [] : recent.map((r) => toItem(r.value)) },
    { id: "suggested", label: "Suggested", icon: Sparkles, items: needle ? [] : SUGGESTED.filter((n) => map?.[n]).map(toItem) },
    { id: "all", label: needle ? `${matches.length} matches` : "All icons", icon: Shapes, items: matches.slice(0, limit).map(toItem) },
  ];

  useEffect(() => {
    const el = sentinel.current;
    if (!el) return;
    const io = new IntersectionObserver((es) => es.some((e) => e.isIntersecting) && setLimit((l) => l + page), { rootMargin: "200px" });
    io.observe(el);
    return () => io.disconnect();
  }, [page, map]);

  useEffect(() => {
    randomRef.current = () => {
      const n = matches[Math.floor(Math.random() * matches.length)];
      if (n) onPick({ kind: "lucide", value: n });
    };
    pickFirstRef.current = () => {
      if (matches[0] && needle) onPick({ kind: "lucide", value: matches[0] });
    };
  });
  return (
    <Grid
      sections={sections}
      value={value}
      onPick={onPick}
      loading={!map}
      empty={`No icons match “${q}”`}
      render={(i) => {
        const C = map?.[i.value];
        return C ? (
          <C size={18} strokeWidth={1.8} className="text-fg-muted transition-[color] duration-[calc(160ms*var(--k-dur,1))] ease-out" style={color ? { color } : undefined} />
        ) : (
          <span />
        );
      }}
      footer={matches.length > limit ? <div ref={sentinel} className="h-8" /> : undefined}
    />
  );
}

// ---------------------------------------------------------------- colour row

/** "#abc" → "#aabbcc" (the colour input only takes #rrggbb). */
const hex6 = (c: string) => (/^#[0-9a-f]{3}$/i.test(c) ? `#${[...c.slice(1)].map((d) => d + d).join("")}` : c.slice(0, 7)).toLowerCase();

const swatchBtn =
  "relative grid size-[18px] shrink-0 place-items-center rounded-full outline-none transition-[scale] duration-[calc(140ms*var(--k-dur,1))] ease-out " +
  "hover:scale-110 active:scale-[0.85] focus-visible:ring-2 focus-visible:ring-accent/60 focus-visible:ring-offset-2 focus-visible:ring-offset-overlay";

function ColourRow({
  value,
  onChange,
  groupLabel,
  hint,
  autoHint,
}: {
  value?: string;
  /** commit=false: live preview only (dragging in the colour well). */
  onChange: (c: string | undefined, commit: boolean) => void;
  groupLabel: string;
  hint: string;
  autoHint: string;
}) {
  const id = useId();
  const spring = useSpring("bouncy");
  const presets = parsePresets(useSetting("ui.canvas.brand.presets"));
  const cur = value?.toLowerCase();
  const custom = !!cur && !presets.some((p) => p.color.toLowerCase() === cur);
  const items = [{ value: "auto", name: "Auto", color: "" }, ...presets.map((p) => ({ value: p.color.toLowerCase(), name: p.name, color: p.color }))];
  const selected = cur && !custom ? cur : cur ? "custom" : "auto";
  const ring = (key: string) =>
    selected === key && (
      <motion.span
        layoutId={`colour-ring-${id}`}
        transition={spring}
        aria-hidden
        className="pointer-events-none absolute -inset-[3px] rounded-full shadow-[0_0_0_1.5px_var(--color-fg)]"
      />
    );
  return (
    <div className="flex items-center px-2 pb-1">
      <div
        role="radiogroup"
        aria-label={groupLabel}
        title={hint}
        tabIndex={-1}
        onKeyDown={(e) => rovingKeys(e, items, selected, (v) => onChange(v === "auto" ? undefined : items.find((i) => i.value === v)?.color, true))}
        className="flex min-w-0 flex-1 items-center gap-[5px] overflow-x-auto p-[6px] [scrollbar-width:none]"
      >
        {items.map((it) => (
          <Tip key={it.value} content={it.value === "auto" ? autoHint : it.name} side="bottom">
            <button
              type="button"
              // a button with role=radio is the APG radio-group pattern
              // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role
              role="radio"
              aria-checked={selected === it.value}
              aria-label={it.name}
              tabIndex={selected === it.value || (selected === "custom" && it.value === "auto") ? 0 : -1}
              onClick={() => onChange(it.color || undefined, true)}
              className={cn(swatchBtn, !it.color && "shadow-[inset_0_0_0_1.5px_var(--color-line-strong)]")}
              style={it.color ? { background: it.color } : undefined}
            >
              {!it.color && <span aria-hidden className="h-[1.5px] w-3 rotate-[-45deg] rounded-full bg-fg-faint" />}
              {ring(it.value)}
            </button>
          </Tip>
        ))}
        <span aria-hidden className="mx-0.5 h-3.5 w-px shrink-0 bg-line-strong" />
        <Tip content={custom ? `Custom ${cur}` : "Custom colour…"} side="bottom">
          <label
            className={cn(swatchBtn, "cursor-pointer focus-within:ring-2 focus-within:ring-accent/60 focus-within:ring-offset-2 focus-within:ring-offset-overlay")}
            style={{ background: custom ? cur : "conic-gradient(from 90deg, #ff6b6b, #ffc94d, #4ade80, #4cc2ff, #a78bfa, #f472b6, #ff6b6b)" }}
          >
            <input
              type="color"
              aria-label="Custom colour"
              value={hex6(cur ?? "#6e8bff")}
              onChange={(e) => onChange(e.target.value, false)}
              // The native "change" fires once the platform picker closes: stage then, not on every drag step.
              ref={(el) => {
                if (!el) return;
                const commit = () => onChange(el.value, true);
                el.addEventListener("change", commit);
                return () => el.removeEventListener("change", commit);
              }}
              className="absolute inset-0 size-full cursor-pointer opacity-0"
            />
            {ring("custom")}
          </label>
        </Tip>
      </div>
    </div>
  );
}

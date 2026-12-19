// Notion-style icon picker (docs/18-ui-design.md "Icon picker",
// docs/ui/icon-picker-reference.png): tabs Emoji / Icons / Logos with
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
  AppWindow,
  Bitcoin,
  Bot,
  ChartLine,
  Clapperboard,
  Clock,
  Cloud,
  Code,
  CreditCard,
  Cpu,
  Database,
  FileText,
  Flag,
  Globe,
  Hand,
  KeyRound,
  Layers,
  Leaf,
  Library,
  Lightbulb,
  MessageSquare,
  Music,
  Palette,
  Plane,
  Shapes,
  Shuffle,
  Smile,
  Sparkles,
  Users,
  Volleyball,
  Wrench,
  type LucideIcon,
} from "lucide-react";
import { useVirtualizer } from "@tanstack/react-virtual";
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
import { loadedEmojiList, loadEmojiList, preloadTwemoji, SKIN_TONES, TONE_KEY, twemojiSrc, withTone, type EmojiGroup } from "./emoji";
import { LucideGlyph, useSvglLogo } from "@/canvas/NodeIcon";
import { loadLucidePack, loadSvglList, lucideSvg, preloadSvgl, useLucidePack, useSvglList } from "./icons";
import { focusOnMount } from "./ops";
import { emojiIcon, Twemoji } from "./Twemoji";

type Tab = "emoji" | "lucide" | "svgl";

export function IconPicker({
  value,
  onChange,
  children,
  open,
  onOpenChange,
  side = "bottom",
  align = "start",
  nativeButton = true,
  color,
  onColor,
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
  /** false when the trigger isn't a <button> (an anchor the picker only hangs from). */
  nativeButton?: boolean;
  /** With onColor, the colour row shows and sets this owner's colour (a group's) instead of the icon's. */
  color?: string;
  onColor?: (c: string | undefined) => void;
}) {
  const [innerOpen, setInnerOpen] = useState(false);
  const isOpen = open ?? innerOpen;
  const setOpen = (o: boolean) => {
    setInnerOpen(o);
    onOpenChange?.(o);
  };
  return (
    <Popover.Root open={isOpen} onOpenChange={(o) => setOpen(o)}>
      <Popover.Trigger render={children} nativeButton={nativeButton} onMouseEnter={prewarm} onFocus={prewarm} />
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
              ownColor={onColor && color}
              onColor={onColor}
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

/**
 * Hover or focus on the trigger: fetch the lists and packs, and expand the emoji the
 * first screen shows (Recent + the first group's first rows) while the browser is
 * idle, so the picker opens filled.
 */
function prewarm() {
  void loadLucidePack().catch(() => {});
  void loadSvglList().catch(() => {});
  preloadTwemoji();
  void loadEmojiList()
    .then((groups) => {
      const first = [...readRecent().filter((r) => r.kind === "emoji").map((r) => r.value), ...(groups[0]?.items.slice(0, COLS * 8).map((it) => it.e) ?? [])];
      const run = () => first.forEach((e) => void twemojiSrc(e));
      if (typeof requestIdleCallback === "function") requestIdleCallback(run, { timeout: 300 });
      else setTimeout(run, 0);
    })
    .catch(() => {});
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

function PickerBody({
  value,
  onPick,
  ownColor,
  onColor,
}: {
  value?: Icon;
  onPick: (icon: Icon | null, keepOpen?: boolean) => void;
  ownColor?: string;
  onColor?: (c: string | undefined) => void;
}) {
  const [tab, setTab] = useState<Tab>(value?.kind === "lucide" || value?.kind === "svgl" ? value.kind : "emoji");
  const [color, setColor] = useState(onColor ? ownColor : value?.color);
  const pick = (icon: Icon | null) => onPick(icon && withColor(icon, color));
  const recolor = (c: string | undefined, commit: boolean) => {
    setColor(c);
    if (onColor) return void (commit && c?.toLowerCase() !== ownColor?.toLowerCase() && onColor(c));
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
            { value: "svgl", label: "Logos" },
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
                className="grid size-8 place-items-center rounded-sm text-base shadow-[0_0_0_1px_var(--color-line-strong)] transition-[scale,background-color] duration-150 ease-out hover:bg-tint/[0.04] active:scale-[0.94]"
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
      ) : tab === "svgl" ? (
        <LogoGrid q={q} value={value} onPick={pick} randomRef={randomRef} pickFirstRef={pickFirstRef} />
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
  "hover:bg-tint/[0.07] focus-visible:bg-tint/[0.07] focus-visible:ring-2 focus-visible:ring-accent/60 active:scale-[0.88]";

interface Section {
  id: string;
  label: string;
  icon: LucideIcon;
  items: { key: string; title: string; icon: Icon }[];
}

const COLS = 9;
const ROW_H = 34; // a 32px cell + the 2px gap
const HEAD_H = 26;

type Row = { kind: "head"; section: number } | { kind: "items"; section: number; from: number };

/**
 * The picker grid, virtualised by row (@tanstack/react-virtual, as the log view): only the
 * rows on screen exist, so an emoji is expanded and a logo decoded only when it scrolls in.
 * Every row has a fixed height, so nothing shifts; the current section's title stays pinned
 * above the rows like a sticky header, and the category bar jumps to a section.
 */
function Grid({
  sections,
  value,
  onPick,
  render,
  empty,
  loading,
}: {
  sections: Section[];
  value?: Icon;
  onPick: (icon: Icon) => void;
  render: (icon: Icon) => ReactElement;
  empty: string;
  loading?: boolean;
}) {
  "use no memo"; // @tanstack/react-virtual returns a mutable instance the React Compiler must not memoise
  const scroller = useRef<HTMLDivElement>(null);
  const rows: Row[] = [];
  const headAt: Record<string, number> = {};
  sections.forEach((s, si) => {
    if (!s.items.length) return;
    headAt[s.id] = rows.length;
    rows.push({ kind: "head", section: si });
    for (let i = 0; i < s.items.length; i += COLS) rows.push({ kind: "items", section: si, from: i });
  });
  // oxlint-disable-next-line react/incompatible-library -- the component opts out of the compiler ("use no memo" above)
  const v = useVirtualizer({
    count: rows.length,
    getScrollElement: () => scroller.current,
    estimateSize: (i) => (rows[i]!.kind === "head" ? HEAD_H : ROW_H),
    overscan: 4,
  });
  const first = v.getVirtualItems().find((it) => it.end > (scroller.current?.scrollTop ?? 0) + 1);
  const current = first ? rows[first.index] : rows[0];
  const active = current ? sections[current.section]!.id : sections[0]?.id;
  // A section changed shape (a filter): back to the top, the old offset means nothing now.
  const shape = sections.map((s) => `${s.id}:${s.items.length}`).join(",");
  useEffect(() => {
    scroller.current?.scrollTo({ top: 0 });
  }, [shape]);
  return (
    <>
      <div className="relative h-[264px]">
        <div ref={scroller} className="h-full overflow-y-auto px-2.5 pb-2" style={{ scrollbarGutter: "stable" }}>
          {loading ? (
            <div className="grid grid-cols-9 gap-0.5 pt-6">
              {Array.from({ length: 54 }, (_, i) => (
                <Skeleton key={i} className="m-1 size-6 rounded-sm" />
              ))}
            </div>
          ) : rows.length === 0 ? (
            <div className="grid h-full place-items-center text-xs text-fg-subtle">{empty}</div>
          ) : (
            <div className="relative w-full" style={{ height: v.getTotalSize() }}>
              {v.getVirtualItems().map((vi) => {
                const row = rows[vi.index]!;
                const s = sections[row.section]!;
                return (
                  <div key={vi.key} className="absolute inset-x-0" style={{ top: vi.start, height: vi.size }}>
                    {row.kind === "head" ? (
                      <h5 className="px-0.5 pt-2 pb-1 text-2xs font-medium text-fg-subtle">{s.label}</h5>
                    ) : (
                      <div className="grid grid-cols-9 gap-0.5">
                        {s.items.slice(row.from, row.from + COLS).map((it) => (
                          <button
                            key={it.key}
                            type="button"
                            title={it.title}
                            aria-label={it.title}
                            onClick={() => onPick(it.icon)}
                            className={cn(cell, value?.kind === it.icon.kind && value.value.toLowerCase() === it.icon.value.toLowerCase() && "bg-tint/[0.1]")}
                          >
                            {render(it.icon)}
                          </button>
                        ))}
                      </div>
                    )}
                  </div>
                );
              })}
            </div>
          )}
        </div>
        {!loading && current && first && first.start < (scroller.current?.scrollTop ?? 0) - 1 && (
          <h5 aria-hidden className="pointer-events-none absolute inset-x-2.5 top-0 z-10 bg-overlay px-0.5 pt-2 pb-1 text-2xs font-medium text-fg-subtle backdrop-blur-md">
            {sections[current.section]!.label}
          </h5>
        )}
      </div>
      <nav aria-label="Categories" className="flex items-center justify-start gap-0.5 overflow-x-auto border-t border-line px-2 py-1.5 [scrollbar-width:none]">
        {sections.map((s) => (
          <IconButton
            key={s.id}
            label={s.label}
            icon={s.icon}
            size="icon-sm"
            disabled={!s.items.length}
            onClick={() => {
              if (headAt[s.id] !== undefined) v.scrollToIndex(headAt[s.id]!, { align: "start", behavior: "smooth" });
            }}
            className={cn("shrink-0", active === s.id && "bg-tint/[0.08] text-fg")}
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

// Icons a deployment platform needs most, shown first (Lucide names).
const SUGGESTED = [
  "server", "database", "globe", "cloud", "box", "boxes", "container", "cpu", "hard-drive", "network", "router", "workflow",
  "zap", "rocket", "bot", "brain", "code", "terminal", "braces", "file-code", "git-branch", "github", "webhook", "plug",
  "mail", "message-square", "bell", "calendar", "clock", "timer", "lock", "key", "shield", "shield-check", "user", "users",
  "shopping-cart", "credit-card", "wallet", "chart-line", "chart-bar", "activity", "gauge", "search", "image", "video", "music", "camera",
  "layers", "layout", "layout-dashboard", "monitor", "smartphone", "gamepad-2", "sparkles", "star", "heart", "flame", "leaf", "coffee",
];

const words = (name: string) => name.replace(/-/g, " ");

function LucideGrid({ q, value, color, onPick, randomRef, pickFirstRef }: { q: string; value?: Icon; color?: string; onPick: (i: Icon) => void } & Refs) {
  const pack = useLucidePack();
  const needle = q.trim().toLowerCase();
  const names = pack?.names ?? [];
  const matches = needle && pack ? names.filter((_, i) => pack.words[i]!.includes(needle)) : names;
  // store-read-ok: lucideSvg reads only the pack, and these run again when it changes
  const recent = pack ? readRecent().filter((r) => r.kind === "lucide" && lucideSvg(r.value)) : [];
  const toItem = (n: string) => ({ key: n, title: words(n), icon: { kind: "lucide" as const, value: n } });
  const sections: Section[] = [
    { id: "recent", label: "Recent", icon: Clock, items: needle ? [] : recent.map((r) => ({ ...toItem(r.value), key: `r${r.value}` })) },
    { id: "suggested", label: "Suggested", icon: Sparkles, items: needle || !pack ? [] : SUGGESTED.filter((n) => lucideSvg(n)).map(toItem) }, // store-read-ok: as above
    { id: "all", label: needle ? `${matches.length} matches` : "All icons", icon: Shapes, items: matches.map(toItem) },
  ];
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
      loading={!pack}
      empty={`No icons match “${q}”`}
      render={(i) => <LucideGlyph name={i.value} size={18} strokeWidth={1.8} className="text-fg-muted transition-[color] duration-[calc(160ms*var(--k-dur,1))] ease-out" style={color ? { color } : undefined} />}
    />
  );
}

// Category bar icons for SVGL's categories (others get Shapes).
const logoIcons: Record<string, LucideIcon> = {
  AI: Bot,
  Database: Database,
  Framework: Layers,
  Hosting: Cloud,
  Devtool: Wrench,
  Language: Code,
  Library: Library,
  Software: AppWindow,
  Social: Users,
  Payment: CreditCard,
  Analytics: ChartLine,
  Authentication: KeyRound,
  Design: Palette,
  Browser: Globe,
  CMS: FileText,
  Crypto: Bitcoin,
  Hardware: Cpu,
  Music: Music,
  Entertainment: Clapperboard,
  Communications: MessageSquare,
};

function LogoCell({ slug, title }: { slug: string; title: string }) {
  const src = useSvglLogo(slug);
  return (
    <span className="grid size-[22px] place-items-center">
      {src ? <img src={src} alt="" width={20} height={20} draggable={false} decoding="async" className="k-emoji-in max-h-full max-w-full object-contain" /> : src === null ? <span className="text-2xs text-fg-subtle">{title[0]}</span> : <span className="size-4 rounded-full bg-fg/[0.08]" />}
    </span>
  );
}

function LogoGrid({ q, value, onPick, randomRef, pickFirstRef }: { q: string; value?: Icon; onPick: (i: Icon) => void } & Refs) {
  const list = useSvglList();
  useEffect(() => {
    preloadSvgl().catch(() => {});
  }, []);
  const needle = q.trim().toLowerCase();
  const logos = list?.logos.filter((l) => !needle || l.title.toLowerCase().includes(needle) || l.slug.includes(needle) || l.categories.some((c) => c.toLowerCase().includes(needle))) ?? [];
  const toItem = (l: { slug: string; title: string }) => ({ key: l.slug, title: l.title, icon: { kind: "svgl" as const, value: l.slug } });
  const recent = list ? readRecent().filter((r) => r.kind === "svgl" && list.bySlug.has(r.value.toLowerCase())) : [];
  // Each logo once, under its first category, categories in SVGL's order of size.
  const byCat = new Map<string, typeof logos>();
  for (const l of logos) {
    const c = l.categories[0] ?? "Other";
    byCat.set(c, [...(byCat.get(c) ?? []), l]);
  }
  const cats = [...byCat.keys()].toSorted((a, b) => byCat.get(b)!.length - byCat.get(a)!.length);
  const sections: Section[] = [
    { id: "recent", label: "Recent", icon: Clock, items: needle ? [] : recent.map((r) => ({ ...toItem({ slug: r.value, title: list?.bySlug.get(r.value.toLowerCase())?.title ?? r.value }), key: `r${r.value}` })) },
    ...cats.map((c) => ({ id: `c-${c}`, label: c, icon: logoIcons[c] ?? Shapes, items: byCat.get(c)!.map(toItem) })),
  ];
  useEffect(() => {
    randomRef.current = () => {
      const l = logos[Math.floor(Math.random() * logos.length)];
      if (l) onPick({ kind: "svgl", value: l.slug });
    };
    pickFirstRef.current = () => {
      if (logos[0] && needle) onPick({ kind: "svgl", value: logos[0].slug });
    };
  });
  return (
    <Grid
      sections={sections}
      value={value}
      onPick={onPick}
      loading={!list}
      empty={`No logos match “${q}”`}
      render={(i) => <LogoCell slug={i.value} title={list?.bySlug.get(i.value.toLowerCase())?.title ?? i.value} />}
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
        className="pointer-events-none absolute inset-0 rounded-full shadow-[0_0_0_2px_var(--color-fg),inset_0_0_0_1px_color-mix(in_oklab,var(--color-scrim)_45%,transparent)]"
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

// The theme picker: appearance (system, dark, light, high contrast), a
// Chrome-like row of colour seeds that tint the Kild palette, and live mini
// previews of the named palettes of the appearance on screen. While Kild
// matches the system, or a link points at the other appearance's setting, a
// button in the heading turns the list over. It is the Appearance card in
// Settings and the "Theme…" dialog (theme.picker).
//
// Patterns: GitHub's theme settings (with "Match system" you pick a day and a
// night theme, https://docs.github.com/en/get-started/accessibility/managing-your-theme-settings),
// Chrome's Customize panel (one row of colour seeds and a custom colour,
// https://blog.google/products/chrome/new-ways-to-customize-chrome-on-your-desktop/),
// and Zed/VS Code theme lists that preview before you commit. The cards are
// a listbox (WAI-ARIA APG): arrows move focus without switching the whole
// app on every key press; Enter, Space or a click applies.
import { Check, Contrast, Monitor, Moon, Pipette, Sun } from "lucide-react";
import { motion } from "motion/react";
import { useEffect, useId, useRef, useState, type CSSProperties, type KeyboardEvent } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { copyText } from "@/panel/CopyButton";
import { AutoHeight, Swap } from "@/ui/swap";
import { previewSetting, writeSetting } from "@/settings/screen-write";
import { useSetting } from "@/settings/store";
import { setOverlay, useOverlay } from "@/shell/overlays";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Segmented } from "@/ui/segmented";
import { SwapLabel } from "@/ui/swap-label";
import { Tip } from "@/ui/tooltip";
import { applyColor, applyPalette, paletteForSystem, setThemeMode } from "./actions";
import { KILD, PALETTES, SEEDS, seedOf, type PaletteInfo, type PaletteKind, type Seed } from "./palettes";
import { useTheme, withoutReveal, type ThemeMode } from "./theme";

const MODES = [
  { value: "system", label: "System", icon: Monitor, title: "Match the system's appearance" },
  { value: "dark", label: "Dark", icon: Moon },
  { value: "light", label: "Light", icon: Sun },
  { value: "hc", label: "High contrast", icon: Contrast },
] satisfies { value: ThemeMode; label: string; icon: typeof Monitor; title?: string }[];

/** Arrow keys move focus among a group's [data-pick] items by position (a wrapping grid); Home/End jump. */
function moveFocus(e: KeyboardEvent<HTMLElement>) {
  const items = [...e.currentTarget.querySelectorAll<HTMLElement>("[data-pick]")];
  const i = items.indexOf(document.activeElement as HTMLElement);
  if (i < 0) return;
  let next: HTMLElement | undefined;
  if (e.key === "ArrowRight") next = items[(i + 1) % items.length];
  else if (e.key === "ArrowLeft") next = items[(i - 1 + items.length) % items.length];
  else if (e.key === "Home") next = items[0];
  else if (e.key === "End") next = items.at(-1);
  else if (e.key === "ArrowDown" || e.key === "ArrowUp") {
    const at = items[i]!.getBoundingClientRect();
    const down = e.key === "ArrowDown";
    const row = items.filter((el) => {
      const r = el.getBoundingClientRect();
      return down ? r.top > at.bottom - 2 : r.bottom < at.top + 2;
    });
    const nearestTop = down ? Math.min(...row.map((el) => el.getBoundingClientRect().top)) : Math.max(...row.map((el) => el.getBoundingClientRect().top));
    next = row
      .filter((el) => el.getBoundingClientRect().top === nearestTop)
      .sort((a, b) => Math.abs(a.getBoundingClientRect().left - at.left) - Math.abs(b.getBoundingClientRect().left - at.left))[0];
  }
  if (!next) return;
  e.preventDefault();
  next.focus();
}

/** The roving tab stop: the selected item, else the first. */
const tabStop = (selected: boolean, first: boolean, anySelected: boolean) => (selected || (!anySelected && first) ? 0 : -1);

const otherKind = (k: PaletteKind): PaletteKind => (k === "dark" ? "light" : "dark");

/** Pure: the list a link or a search hit asks for. Both or neither: the one of the appearance on screen. */
export function linkedKind(focus?: ReadonlySet<string>): PaletteKind | null {
  const dark = !!focus?.has("ui.theme.dark");
  return dark === !!focus?.has("ui.theme.light") ? null : dark ? "dark" : "light";
}

export function ThemePicker({ compact = false, focus }: { compact?: boolean; focus?: ReadonlySet<string> }) {
  const mode = useSetting("ui.theme.mode");
  const kind = useTheme();
  // The list turned over by hand or by a link; it goes back once the appearance changes.
  const linked = linkedKind(focus);
  const [turned, setTurned] = useState<PaletteKind | null>(linked);
  const [last, setLast] = useState({ linked, kind });
  if (last.linked !== linked || last.kind !== kind) {
    setLast({ linked, kind });
    setTurned(last.linked === linked ? null : linked);
  }
  const shown = turned ?? (kind === "hc" ? null : kind);
  const setMode = (m: ThemeMode) => {
    // Any other mode changes the appearance, which turns the list back then: not before, or it would turn twice.
    if (m === kind) setTurned(null);
    void setThemeMode(m);
  };
  return (
    <div className={cn("flex flex-col gap-4", compact ? "py-1" : "px-4 py-4")}>
      <section data-setting="ui.theme.mode" className="flex flex-wrap items-center justify-between gap-2">
        <Label>Appearance</Label>
        <Segmented size="sm" aria-label="Appearance" value={mode} onChange={setMode} items={MODES} />
      </section>
      <SeedRow />
      {/* The space above belongs to the list: without one there is none. */}
      <div className="-mt-4">
        <AutoHeight>
          <Swap k={shown ? "themes" : "none"}>
            {shown && (
              <section data-setting={`ui.theme.${shown}`} className="flex flex-col gap-2 pt-4">
                <div className="flex h-6 items-center justify-between gap-2">
                  <Label hint={mode === "system" && shown !== kind ? `For a ${shown} system` : undefined}>{LISTS[shown]}</Label>
                  {(mode === "system" || shown !== kind || (linked && linked !== kind)) && (
                    <Button size="xs" variant="ghost" className="px-1" aria-label={`Show ${LISTS[otherKind(shown)].toLowerCase()}`} onClick={() => setTurned(otherKind(shown) === kind ? null : otherKind(shown))}>
                      <SwapLabel active={otherKind(shown)} align="justify-items-end" items={{ dark: <><Moon aria-hidden />{LISTS.dark}</>, light: <><Sun aria-hidden />{LISTS.light}</> }} />
                    </Button>
                  )}
                </div>
                <Swap k={shown}>
                  <PaletteList kind={shown} />
                </Swap>
              </section>
            )}
          </Swap>
        </AutoHeight>
      </div>
    </div>
  );
}

function Label({ children, hint }: { children: string; hint?: string }) {
  return (
    <div className="flex min-w-0 items-baseline gap-2 whitespace-nowrap">
      <h3 className="text-xs font-medium text-fg">{children}</h3>
      {hint && <span className="truncate text-2xs text-fg-subtle">{hint}</span>}
    </div>
  );
}

// ------------------------------------------------------------------ colours

function seedStyle(seed: Seed | null): CSSProperties {
  // Two tones, like Chrome's swatches: the tinted surface and the accent.
  if (!seed) return { background: "linear-gradient(135deg, #d4d4d8 0 50%, #52525b 50% 100%)" };
  const c = (k: number) => (k * seed.c).toFixed(3);
  return { background: `linear-gradient(135deg, oklch(0.86 ${c(0.07)} ${seed.h}) 0 50%, oklch(0.58 ${c(0.13)} ${seed.h}) 50% 100%)` };
}

function SeedRow() {
  const id = useId();
  const color = useSetting("ui.theme.color");
  const custom = useSetting("ui.theme.custom_color");
  const kind = useTheme();
  const dark = useSetting("ui.theme.dark");
  const light = useSetting("ui.theme.light");
  // A named palette on screen means no colour is in use (one or the other).
  const showing = kind === "hc" || (kind === "dark" ? dark : light) === KILD;
  const picker = useRef<HTMLInputElement>(null);
  const spring = useSpring("bouncy");

  // The native picker fires input while dragging (shown live) and change once it closes (saved).
  useEffect(() => {
    const el = picker.current;
    if (!el) return;
    const save = () => void writeSetting("ui.theme.custom_color", el.value).then(() => applyColor("custom"));
    el.addEventListener("change", save);
    return () => el.removeEventListener("change", save);
  }, []);

  const items = [...SEEDS.map((s) => ({ id: s.id as string, label: s.label, seed: seedOf(s.id, custom) })), { id: "custom", label: "Custom", seed: seedOf("custom", custom) }];
  const anySelected = showing && items.some((s) => s.id === color);
  // The browser opens its colour popup at the input, so move the (invisible) input onto the Custom swatch first.
  const openPicker = () => {
    const el = picker.current;
    const at = el?.parentElement?.querySelector<HTMLElement>('[data-pick="custom"]')?.getBoundingClientRect();
    if (!el) return;
    if (at) Object.assign(el.style, { left: `${at.left}px`, top: `${at.top}px`, width: `${at.width}px`, height: `${at.height}px` });
    el.click();
  };
  const choose = (s: string) => {
    if (s === "custom") openPicker();
    if (s !== "custom" || color === "custom") applyColor(s);
  };
  return (
    <section data-setting="ui.theme.color" className="flex flex-col gap-2">
      <Label hint={kind === "hc" ? "High contrast keeps its own colours" : "Tints the Kild theme, dark and light"}>Colour</Label>
      {/* a listbox of swatches (APG listbox): a native select cannot show previews */}
      {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role */}
      <div role="listbox" aria-label="Theme colour" aria-orientation="horizontal" tabIndex={-1} onKeyDown={moveFocus} className="flex flex-wrap gap-2">
        {items.map((s, i) => {
          const selected = showing && color === s.id;
          return (
            <Tip key={s.id} content={s.id === "custom" ? `Custom: ${custom}` : s.label}>
              <button
                type="button"
                // a listbox of swatches (APG listbox): a native select cannot show previews
                // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role
                role="option"
                aria-selected={selected}
                aria-label={s.label}
                data-pick={s.id}
                tabIndex={tabStop(selected, i === 0, anySelected)}
                onClick={() => choose(s.id)}
                onContextMenu={(e) =>
                  openContextMenu(e, [
                    { kind: "item", label: "Apply", icon: Check, disabled: selected ? "This colour is in use" : false, onSelect: () => applyColor(s.id) },
                    ...(s.id === "custom" ? [{ kind: "item" as const, label: "Choose colour…", icon: Pipette, onSelect: openPicker }] : []),
                    { kind: "separator" },
                    { kind: "item", label: s.id === "custom" ? "Copy colour" : "Copy name", onSelect: () => void copyText(s.id === "custom" ? custom : s.label, s.id === "custom" ? "Colour" : "Name") },
                  ])
                }
                className="group relative grid size-7 place-items-center rounded-full outline-none focus-visible:ring-2 focus-visible:ring-focus focus-visible:ring-offset-2 focus-visible:ring-offset-surface"
              >
                {selected && (
                  <motion.span
                    layoutId={`${id}-ring`}
                    transition={spring}
                    className="pointer-events-none absolute -inset-[3px] rounded-full shadow-[0_0_0_2px_var(--color-fg)]"
                  />
                )}
                <span
                  className="size-full rounded-full shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-tint)_18%,transparent)] transition-transform duration-[calc(160ms*var(--k-dur,1))] ease-out group-hover:scale-110 group-active:scale-95"
                  style={s.id === "custom" ? { background: `conic-gradient(from 0deg, #f26b6b, #f5c451, #5ed37f, #5ec8d8, #4d94f5, #a372f6, #e879a6, #f26b6b)` } : seedStyle(s.seed)}
                />
                {s.id === "custom" && (
                  <span className="absolute size-3.5 rounded-full shadow-[0_0_0_2px_var(--color-surface)]" style={{ background: custom }} aria-hidden />
                )}
              </button>
            </Tip>
          );
        })}
      </div>
      {/* Off-screen, not display:none: some browsers won't open a hidden colour input. */}
      <input
        ref={picker}
        type="color"
        tabIndex={-1}
        aria-hidden
        value={custom}
        onChange={(e) => {
          const v = e.target.value;
          withoutReveal(() => {
            previewSetting("ui.theme.custom_color", v);
            if (color !== "custom") previewSetting("ui.theme.color", "custom");
          });
        }}
        className="pointer-events-none fixed top-0 left-0 size-px opacity-0"
      />
    </section>
  );
}

// ------------------------------------------------------------------ palettes

const LISTS = { dark: "Dark themes", light: "Light themes" } as const;

function PaletteList({ kind }: { kind: PaletteKind }) {
  const id = useId();
  const value = useSetting(kind === "dark" ? "ui.theme.dark" : "ui.theme.light");
  const color = useSetting("ui.theme.color");
  const custom = useSetting("ui.theme.custom_color");
  const seed = seedOf(color, custom);
  const list = PALETTES.filter((p) => p.kind === kind);
  const anySelected = list.some((p) => p.id === value);
  return (
    // a listbox of swatches (APG listbox): a native select cannot show previews
    // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role
    <div role="listbox" aria-label={LISTS[kind]} tabIndex={-1} onKeyDown={moveFocus} className="grid grid-cols-[repeat(auto-fill,minmax(112px,1fr))] gap-2">
      {list.map((p, i) => (
        <PaletteCard key={p.id} p={p} selected={value === p.id} tab={tabStop(value === p.id, i === 0, anySelected)} seed={p.id === KILD ? seed : null} ring={`${id}-ring`} />
      ))}
    </div>
  );
}

function PaletteCard({ p, selected, tab, seed, ring }: { p: PaletteInfo; selected: boolean; tab: number; seed: Seed | null; ring: string }) {
  const spring = useSpring("bouncy");
  // Matching the system, the heading already says when the other list is used: no toast on top.
  const system = useSetting("ui.theme.mode") === "system";
  const apply = () => (system ? paletteForSystem : applyPalette)(p.kind, p.id);
  const menu = useContextMenu(() => [
    { kind: "item", label: "Apply", icon: Check, onSelect: apply },
    ...(system ? [] : [{ kind: "item" as const, label: `Use when the system is ${p.kind}`, icon: Monitor, onSelect: () => paletteForSystem(p.kind, p.id) }]),
    { kind: "separator" },
    { kind: "item", label: "Copy name", onSelect: () => void copyText(p.label, "Name") },
  ]);
  return (
    <Tip content={system ? p.credit : `${p.credit}. Right-click to use it for Match system.`} side="bottom">
      <button
        type="button"
        // a listbox of swatches (APG listbox): a native select cannot show previews
        // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role
        role="option"
        aria-selected={selected}
        aria-label={`${p.label}, ${p.kind} theme`}
        data-pick=""
        tabIndex={tab}
        onClick={apply}
        onContextMenu={menu}
        className="group relative flex flex-col gap-1.5 rounded-md p-1 text-left outline-none focus-visible:ring-2 focus-visible:ring-focus"
      >
        {selected && (
          <motion.span layoutId={ring} transition={spring} className="pointer-events-none absolute inset-0 rounded-md shadow-[0_0_0_2px_var(--color-accent)]" />
        )}
        <span
          data-theme-preview={p.kind}
          data-palette-preview={p.id === KILD ? undefined : p.id}
          data-seed={seed ? "" : undefined}
          style={seed ? ({ "--k-seed-h": seed.h, "--k-seed-c": seed.c } as CSSProperties) : undefined}
          className={cn(
            "relative flex h-[58px] flex-col justify-end overflow-hidden rounded-sm bg-bg p-1.5 shadow-[0_0_0_1px_var(--color-line)]",
            "transition-[translate,box-shadow] duration-[calc(200ms*var(--k-dur,1))] ease-out group-hover:-translate-y-0.5 group-hover:shadow-[0_0_0_1px_var(--color-line),0_6px_14px_-8px_#0008] group-active:translate-y-0",
          )}
          aria-hidden
        >
          <span className="flex flex-col gap-1 rounded-[5px] bg-surface px-1.5 py-1.5 shadow-[0_0_0_1px_var(--color-line)]">
            <span className="flex items-center gap-1">
              <span className="size-1.5 shrink-0 rounded-full bg-live" />
              <span className="h-1 w-8 rounded-full bg-fg" />
            </span>
            <span className="flex items-center justify-between gap-1">
              <span className="h-1 w-10 rounded-full bg-fg-muted" />
              <span className="h-2 w-4 rounded-full bg-accent" />
            </span>
          </span>
        </span>
        <span className="flex items-center gap-1 px-0.5 text-2xs text-fg-muted group-aria-selected:text-fg">
          <span className="truncate">{p.label}</span>
        </span>
      </button>
    </Tip>
  );
}

/** "Theme…" from the command palette: the same picker in a dialog. */
export function ThemeDialog() {
  const open = useOverlay() === "theme";
  return (
    <Dialog open={open} onOpenChange={(o) => setOverlay(o ? "theme" : null)} title="Theme" description="Pick an appearance, a colour or a palette. Right-click a theme for more." size="lg">
      <ThemePicker compact />
    </Dialog>
  );
}

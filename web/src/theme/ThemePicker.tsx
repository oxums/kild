// The Appearance group's picker on the Settings screen: one tile per theme,
// each a tiny window painted with that theme's own tokens (macOS's
// Appearance pane), the current one ringed. Same setting as the palette and
// the canvas menu.
import { motion } from "motion/react";
import { useMemo } from "react";
import { useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { setThemeMode } from "./actions";
import { tokensIn } from "./colors";
import { THEME_LABELS, type ThemeMode, type ThemeName } from "./theme";

const TOKENS = ["--color-bg", "--color-surface", "--color-surface-3", "--color-line-strong", "--color-fg", "--color-fg-subtle", "--color-accent", "--color-live", "--color-note-yellow"];

function Mini({ t }: { t: Record<string, string> }) {
  return (
    <svg viewBox="0 0 120 76" className="block size-full" aria-hidden>
      <rect width="120" height="76" fill={t["--color-bg"]} />
      <rect x="8" y="8" width="104" height="60" rx="6" fill={t["--color-surface"]} stroke={t["--color-line-strong"]} />
      <rect x="16" y="16" width="38" height="6" rx="3" fill={t["--color-fg"]} />
      <rect x="16" y="27" width="56" height="4" rx="2" fill={t["--color-fg-subtle"]} />
      <circle cx="19" cy="40" r="3" fill={t["--color-live"]} />
      <rect x="26" y="38" width="30" height="4" rx="2" fill={t["--color-fg-subtle"]} />
      <rect x="16" y="50" width="34" height="10" rx="5" fill={t["--color-accent"]} />
      <rect x="78" y="34" width="26" height="26" rx="2" fill={t["--color-note-yellow"]} />
    </svg>
  );
}

export function ThemePicker() {
  const mode = useSetting("ui.theme.mode") as ThemeMode;
  const spring = useSpring("snappy");
  const palettes = useMemo(() => Object.fromEntries((["dark", "light", "hc"] as ThemeName[]).map((n) => [n, tokensIn(n, TOKENS)])) as Record<ThemeName, Record<string, string>>, []);
  const tiles: ThemeMode[] = ["system", "dark", "light", "hc"];
  return (
    <div role="radiogroup" aria-label="Theme" className="grid grid-cols-4 gap-3">
      {tiles.map((m) => (
        <button
          key={m}
          type="button"
          // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a picture tile; a native radio can't hold the preview
          role="radio"
          aria-checked={mode === m}
          onClick={() => void setThemeMode(m)}
          className="group flex flex-col items-center gap-1.5 rounded-md p-1 text-xs text-fg-muted outline-none k-ring transition-[scale] duration-150 active:scale-[0.97] aria-checked:text-fg"
        >
          <span className="relative block aspect-[120/76] w-full overflow-hidden rounded-[8px] shadow-[0_0_0_1px_var(--color-line)]">
            {m === "system" ? (
              <>
                <Mini t={palettes.light} />
                <span className="absolute inset-0 [clip-path:polygon(100%_0,100%_100%,0_100%)]">
                  <Mini t={palettes.dark} />
                </span>
              </>
            ) : (
              <Mini t={palettes[m]} />
            )}
            {mode === m && <motion.span layoutId="k-theme-ring" className="absolute inset-0 rounded-[8px] shadow-[inset_0_0_0_2px_var(--color-accent)]" transition={spring} />}
          </span>
          {THEME_LABELS[m]}
        </button>
      ))}
    </div>
  );
}

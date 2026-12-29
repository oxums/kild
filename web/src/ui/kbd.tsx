// Keyboard shortcut hints. "mod" is ⌘ on Apple platforms and Ctrl elsewhere;
// Apple glyphs follow the HIG menu convention (⌃⌥⇧⌘ order, no separators).
import { cn } from "@/lib/cn";

export const isMac =
  typeof navigator !== "undefined" && /mac|iphone|ipad|ipod/i.test(navigator.platform || navigator.userAgent);

const mac: Record<string, string> = {
  mod: "⌘", cmd: "⌘", meta: "⌘", ctrl: "⌃", control: "⌃", alt: "⌥", option: "⌥", shift: "⇧",
  enter: "↩", return: "↩", backspace: "⌫", delete: "⌦", esc: "⎋", escape: "⎋", tab: "⇥", space: "Space",
  up: "↑", down: "↓", left: "←", right: "→", arrowup: "↑", arrowdown: "↓", arrowleft: "←", arrowright: "→",
};
const other: Record<string, string> = {
  mod: "Ctrl", cmd: "Ctrl", meta: "Win", ctrl: "Ctrl", control: "Ctrl", alt: "Alt", option: "Alt", shift: "Shift",
  enter: "Enter", return: "Enter", backspace: "Backspace", delete: "Del", esc: "Esc", escape: "Esc", tab: "Tab",
  space: "Space", up: "↑", down: "↓", left: "←", right: "→", arrowup: "↑", arrowdown: "↓", arrowleft: "←", arrowright: "→",
};
// Apple's modifier order is Control, Option, Shift, Command; Windows/Linux write Ctrl+Alt+Shift+Key.
const order = isMac
  ? ["ctrl", "control", "alt", "option", "shift", "mod", "cmd", "meta"]
  : ["mod", "cmd", "ctrl", "control", "meta", "alt", "option", "shift"];

export function keyLabel(k: string): string {
  const l = k.toLowerCase();
  const m = (isMac ? mac : other)[l];
  if (m) return m;
  return k.length === 1 ? k.toUpperCase() : k[0]!.toUpperCase() + k.slice(1);
}

function sorted(keys: string[]) {
  const rank = (k: string) => {
    const i = order.indexOf(k.toLowerCase());
    return i < 0 ? order.length : i;
  };
  return [...keys].sort((a, b) => rank(a) - rank(b));
}

/** "⌘⇧K" on macOS, "Ctrl+Shift+K" elsewhere. */
export function formatKeys(keys: string[]): string {
  return sorted(keys).map(keyLabel).join(isMac ? "" : "+");
}

/** One modifier pressed twice (["alt", "alt"]), or two plain keys in turn (["g", "c"]). */
const plainKey = (k: string) => !order.includes(k.toLowerCase());
const twice = (keys: string[]) => keys.length === 2 && keys[0] === keys[1] && !plainKey(keys[0]!);
const inTurn = (keys: string[]) => keys.length === 2 && keys.every(plainKey);

/** Every way to press one shortcut, or several: "G then C or Alt+1". */
export function Keys({ of, className }: { of: string[][]; className?: string }) {
  return (
    <span className={cn("inline-flex shrink-0 items-center gap-1 text-2xs whitespace-nowrap text-fg-subtle", className)}>
      {of.map((keys, i) => (
        <span key={keys.join("+")} className="inline-flex items-center gap-1">
          {i > 0 && <span className="px-0.5">or</span>}
          {twice(keys) ? (
            <>
              <Kbd keys={[keys[0]!]} /> twice
            </>
          ) : inTurn(keys) ? (
            <>
              <Kbd keys={[keys[0]!]} /> then <Kbd keys={[keys[1]!]} />
            </>
          ) : (
            <Kbd keys={keys} />
          )}
        </span>
      ))}
    </span>
  );
}

export function Kbd({ keys, className }: { keys: string[]; className?: string }) {
  return (
    <kbd
      aria-label={formatKeys(keys)}
      className={cn(
        "inline-flex shrink-0 items-center gap-0.5 font-sans text-2xs tracking-wide text-fg-subtle tabular",
        className,
      )}
    >
      {sorted(keys).map((k, i) => (
        <span
          key={i}
          aria-hidden
          className="inline-flex h-4 min-w-4 items-center justify-center rounded-[4px] bg-tint/[0.06] px-1 leading-none"
        >
          {keyLabel(k)}
        </span>
      ))}
    </kbd>
  );
}

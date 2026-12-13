// One emoji drawn as Twemoji, never the OS emoji font. The box is reserved at
// `size` from the first frame (no layout shift): a neutral dot holds it while
// the emoji's pack loads, then the dot fades out as the emoji fades in
// (ui.emoji.fade_in, ease-out from 0.92 scale, compositor-only per
// .claude/skills/animate). An emoji already expanded draws at once.
// Twemoji has none (newer than the pack, or offline): the native glyph. Both
// draw at 90% of the box, as the glyph always did.
import { useEffect, useState, useSyncExternalStore, type ComponentType } from "react";
import { cn } from "@/lib/cn";
import { useSetting } from "@/settings/store";
import { preloadTwemoji, subscribeTwemoji, twemojiReady, twemojiSrc } from "./emoji";

export function Twemoji({ e, size = 20, className, label }: { e: string; size?: number; className?: string; /** Accessible name; omitted = decorative. */ label?: string }) {
  const src = useSyncExternalStore(subscribeTwemoji, () => twemojiReady(e));
  // only an emoji that had to wait animates in; a cached one is just there
  const [waited] = useState(() => twemojiReady(e) === undefined);
  const fade = useSetting("ui.emoji.fade_in");
  useEffect(() => {
    if (src !== undefined) return;
    void twemojiSrc(e);
    preloadTwemoji();
  }, [e, src]);
  const box = { width: size, height: size };
  const a11y = label ? { role: "img", "aria-label": label } : { "aria-hidden": true };
  if (src === null)
    return (
      <span {...a11y} className={cn("grid shrink-0 place-items-center leading-none select-none", className)} style={{ ...box, fontSize: size * 0.9 }}>
        {e}
      </span>
    );
  const anim = waited && fade > 0 ? { animationDuration: `calc(${fade}ms * var(--k-dur, 1))` } : undefined;
  return (
    <span {...a11y} className={cn("relative grid shrink-0 place-items-center select-none", className)} style={box}>
      {waited && (
        <span
          aria-hidden
          className="col-start-1 row-start-1 rounded-full bg-fg/[0.08] transition-opacity ease-out"
          style={{ width: size * 0.72, height: size * 0.72, opacity: src ? 0 : 1, transitionDuration: `calc(${fade}ms * var(--k-dur, 1))` }}
        />
      )}
      {src && (
        <img
          src={src}
          alt={e}
          width={Math.round(size * 0.9)}
          height={Math.round(size * 0.9)}
          draggable={false}
          decoding="async"
          className={cn("col-start-1 row-start-1", anim && "k-emoji-in")}
          style={anim}
        />
      )}
    </span>
  );
}

const icons = new Map<string, ComponentType<{ size?: number }>>();
/** A menu-row icon (MenuEntry.icon) that draws this emoji. */
export function emojiIcon(e: string): ComponentType<{ size?: number }> {
  let C = icons.get(e);
  if (!C) {
    const Icon = ({ size = 14 }: { size?: number }) => <Twemoji e={e} size={size + 2} />;
    Icon.displayName = `Emoji(${e})`;
    icons.set(e, Icon);
    C = Icon;
  }
  return C;
}

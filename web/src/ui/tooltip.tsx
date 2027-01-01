// Tooltips with a delay group: the first one waits ui.feedback.tooltip_delay,
// then neighbours open instantly (and without animation) for
// ui.feedback.tooltip_skip — the macOS / Radix "skip delay" pattern.
import { Tooltip } from "@base-ui/react/tooltip";
import { useRef, useState, type ReactElement, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { useSetting } from "@/settings/store";
import { Keys } from "./kbd";

export function TooltipProvider({ children }: { children: ReactNode }) {
  const delay = useSetting("ui.feedback.tooltip_delay");
  const skip = useSetting("ui.feedback.tooltip_skip");
  return (
    <Tooltip.Provider delay={delay} closeDelay={0} timeout={skip}>
      {children}
    </Tooltip.Provider>
  );
}

export const tipPopupClass =
  "z-50 flex max-w-72 origin-(--transform-origin) items-center gap-2 rounded-sm bg-surface-3 px-2 py-1 text-xs leading-4 text-fg shadow-pop " +
  "transition-[opacity,transform,scale] duration-[calc(150ms*var(--k-dur,1))] ease-out " +
  "data-starting-style:scale-95 data-starting-style:opacity-0 data-ending-style:opacity-0 data-ending-style:duration-[calc(100ms*var(--k-dur,1))] " +
  "data-instant:transition-none";

/** Esc closes the dialog or menu around a tip too, not only the tip: a dialog opened from the keyboard shows one at once. */
const escToo = (_: boolean, d: Tooltip.Root.ChangeEventDetails) => d.reason === "escape-key" && d.allowPropagation();

export function Tip({
  content,
  shortcut,
  side = "top",
  disabled,
  children,
}: {
  content: ReactNode;
  /** One shortcut, or every one the action has. */
  shortcut?: string[] | string[][];
  side?: "top" | "bottom" | "left" | "right";
  disabled?: boolean;
  children: ReactElement;
}) {
  const keys = typeof shortcut?.[0] === "string" ? [shortcut as string[]] : (shortcut as string[][] | undefined);
  if (disabled || (content == null && !keys?.length)) return children;
  return (
    <Tooltip.Root onOpenChange={escToo}>
      <Tooltip.Trigger render={children} />
      <Tooltip.Portal>
        <Tooltip.Positioner side={side} sideOffset={6} collisionPadding={8} className="z-50">
          <Tooltip.Popup className={tipPopupClass}>
            {content}
            {!!keys?.length && <Keys of={keys} className="-mr-0.5" />}
          </Tooltip.Popup>
        </Tooltip.Positioner>
      </Tooltip.Portal>
    </Tooltip.Root>
  );
}

/** A few words; the whole sentence on hover, and for screen readers. */
export function Say({ children, more, className }: { children: ReactNode; more: string; className?: string }) {
  return (
    <Tip content={more}>
      <span className={cn("min-w-0 truncate", className)}>
        {children}
        <span className="sr-only">. {more}</span>
      </span>
    </Tip>
  );
}

/**
 * Text cut off with an ellipsis (or a line clamp) that shows itself whole on
 * hover — only when it is actually cut off. For errors and messages in rows:
 * the full text is one hover away, selectable, and the row never grows.
 */
export function Truncated({ as: Tag = "span", className, children }: { as?: "span" | "p" | "div"; className?: string; children: ReactNode }) {
  const ref = useRef<HTMLElement>(null);
  const [open, setOpen] = useState(false);
  const cut = () => !!ref.current && (ref.current.scrollWidth > ref.current.clientWidth || ref.current.scrollHeight > ref.current.clientHeight);
  return (
    <Tooltip.Root open={open} onOpenChange={(o, d) => (escToo(o, d), setOpen(o && cut()))}>
      <Tooltip.Trigger
        ref={(el: HTMLElement | null) => {
          ref.current = el;
        }}
        render={<Tag className={cn("truncate", className)} />}>
        {children}
      </Tooltip.Trigger>
      <Tooltip.Portal>
        <Tooltip.Positioner side="bottom" align="start" sideOffset={6} collisionPadding={8} className="z-50">
          <Tooltip.Popup className={cn(tipPopupClass, "block max-w-[min(32rem,90vw)] select-text break-words whitespace-pre-wrap")}>{children}</Tooltip.Popup>
        </Tooltip.Positioner>
      </Tooltip.Portal>
    </Tooltip.Root>
  );
}

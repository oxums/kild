// Tooltips with a delay group: the first one waits ui.feedback.tooltip_delay,
// then neighbours open instantly (and without animation) for
// ui.feedback.tooltip_skip — the macOS / Radix "skip delay" pattern.
import { Tooltip } from "@base-ui/react/tooltip";
import type { ReactElement, ReactNode } from "react";
import { useSetting } from "@/settings/store";
import { Kbd } from "./kbd";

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

export function Tip({
  content,
  shortcut,
  side = "top",
  disabled,
  children,
}: {
  content: ReactNode;
  shortcut?: string[];
  side?: "top" | "bottom" | "left" | "right";
  disabled?: boolean;
  children: ReactElement;
}) {
  if (disabled || (content == null && !shortcut)) return children;
  return (
    <Tooltip.Root>
      <Tooltip.Trigger render={children} />
      <Tooltip.Portal>
        <Tooltip.Positioner side={side} sideOffset={6} collisionPadding={8} className="z-50">
          <Tooltip.Popup className={tipPopupClass}>
            {content}
            {shortcut && <Kbd keys={shortcut} className="-mr-0.5" />}
          </Tooltip.Popup>
        </Tooltip.Positioner>
      </Tooltip.Portal>
    </Tooltip.Root>
  );
}

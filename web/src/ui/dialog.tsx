// Modal dialog and side sheet on Base UI Dialog (focus trap, Escape, scroll
// lock, return focus). Enter/exit are CSS transitions on Base UI's
// data-starting/ending-style, so they stay interruptible. data-modal: shortcuts
// that lead elsewhere wait until it is closed (shell/hotkeys.ts).
import { Dialog as Base } from "@base-ui/react/dialog";
import { X } from "lucide-react";
import { useRef, useState, type ReactNode, type RefObject } from "react";
import { cn } from "@/lib/cn";
import { IconButton } from "./button";
import { focusHome } from "./context-menu";
import "./ui.css";

const backdrop =
  "fixed inset-0 z-50 bg-scrim/45 backdrop-blur-[2px] transition-opacity duration-[calc(200ms*var(--k-dur,1))] ease-out data-starting-style:opacity-0 data-ending-style:opacity-0";

const sizes = { sm: "w-[min(400px,calc(100vw-32px))]", md: "w-[min(520px,calc(100vw-32px))]", lg: "w-[min(760px,calc(100vw-32px))]" };

interface Common {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  title: ReactNode;
  description?: ReactNode;
  children?: ReactNode;
  footer?: ReactNode;
  className?: string;
  initialFocus?: RefObject<HTMLElement | null>;
}

/**
 * Where the keyboard goes when the dialog closes: back where it was. Base UI looks only once the dialog is there, when
 * a field with autoFocus has it already, and that field is gone when the dialog closes.
 */
function useReturnFocus(open: boolean) {
  const [was, setWas] = useState(false);
  const [from, setFrom] = useState<Element | null>(null);
  if (open !== was) {
    setWas(open);
    if (open) setFrom(document.activeElement);
  }
  const ref = useRef<HTMLDivElement>(null);
  const finalFocus = () => {
    const now = document.activeElement;
    if (now && now !== document.body && !ref.current?.contains(now)) return false; // it is elsewhere already, perhaps in the next dialog
    return focusHome(from) ?? true; // it may have come from the palette, which is gone
  };
  return { ref, finalFocus };
}

function Header({ title, description }: { title: ReactNode; description?: ReactNode }) {
  return (
    <div className="flex items-start gap-3 px-5 pt-4">
      <div className="min-w-0 flex-1">
        <Base.Title className="font-display text-base leading-6 text-fg">{title}</Base.Title>
        {description && <Base.Description className="mt-0.5 text-[13px] text-pretty text-fg-muted">{description}</Base.Description>}
      </div>
      <Base.Close render={<IconButton label="Close" shortcut={["esc"]} icon={X} size="icon-sm" className="-mt-0.5 -mr-2" />} />
    </div>
  );
}

export function Dialog({ open, onOpenChange, title, description, children, footer, size = "md", className, initialFocus }: Common & { size?: "sm" | "md" | "lg" }) {
  const returning = useReturnFocus(open);
  return (
    <Base.Root open={open} onOpenChange={(o) => onOpenChange(o)}>
      <Base.Portal>
        <Base.Backdrop className={backdrop} />
        <Base.Popup
          data-modal
          initialFocus={initialFocus}
          {...returning}
          className={cn(
            "fixed top-[min(18vh,160px)] left-1/2 z-50 flex max-h-[calc(100vh-min(18vh,160px)-32px)] -translate-x-1/2 flex-col overflow-hidden rounded-lg bg-surface shadow-float outline-none k-no-ring",
            "transition-[opacity,scale,translate] duration-[calc(260ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.3,0.64,1)]",
            "data-starting-style:translate-y-1 data-starting-style:scale-[0.96] data-starting-style:opacity-0",
            "data-ending-style:scale-[0.98] data-ending-style:opacity-0 data-ending-style:duration-[calc(150ms*var(--k-dur,1))] data-ending-style:ease-out",
            sizes[size],
            className,
          )}
        >
          <Header title={title} description={description} />
          {children && <div className="min-h-0 overflow-y-auto px-5 pt-3 pb-4 text-[13px]">{children}</div>}
          {footer && <div className="relative flex flex-wrap items-center justify-end gap-2 border-t border-line bg-canvas/60 px-5 py-3">{footer}</div>}
          {!children && !footer && <div className="h-4" />}
        </Base.Popup>
      </Base.Portal>
    </Base.Root>
  );
}

export function Sheet({ open, onOpenChange, side = "right", title, description, children, footer, className, initialFocus }: Common & { side?: "right" | "bottom" }) {
  const returning = useReturnFocus(open);
  return (
    <Base.Root open={open} onOpenChange={(o) => onOpenChange(o)}>
      <Base.Portal>
        <Base.Backdrop className={backdrop} />
        <Base.Popup
          data-modal
          initialFocus={initialFocus}
          {...returning}
          className={cn(
            "k-no-ring fixed z-50 flex flex-col overflow-hidden bg-surface shadow-float outline-none",
            "transition-[translate,opacity] duration-[calc(420ms*var(--k-dur,1))] ease-drawer data-ending-style:duration-[calc(240ms*var(--k-dur,1))]",
            side === "right"
              ? "top-2 right-2 bottom-2 w-[min(560px,calc(100vw-16px))] rounded-lg data-starting-style:translate-x-[calc(100%+16px)] data-ending-style:translate-x-[calc(100%+16px)]"
              : "inset-x-2 bottom-2 max-h-[85vh] rounded-lg data-starting-style:translate-y-[calc(100%+16px)] data-ending-style:translate-y-[calc(100%+16px)]",
            className,
          )}
        >
          <Header title={title} description={description} />
          {/* A bar that sticks to the bottom must not hide the field that has the focus (WCAG 2.2, 2.4.11). */}
          <div className="min-h-0 flex-1 overflow-y-auto px-5 pt-3 pb-4 text-[13px] has-[[data-bottom-bar]]:scroll-pb-16">{children}</div>
          {footer && <div className="flex flex-wrap items-center justify-end gap-2 border-t border-line bg-canvas/60 px-5 py-3">{footer}</div>}
        </Base.Popup>
      </Base.Portal>
    </Base.Root>
  );
}

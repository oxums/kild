// Buttons. Press feedback is scale(0.97) (Emil Kowalski). An async onClick
// keeps the button busy; the fill spinner appears only after
// ui.feedback.spinner_delay and overlays the label, which stays in the layout
// (invisible) so the width never changes.
import { cva, type VariantProps } from "class-variance-authority";
import type { LucideIcon } from "lucide-react";
import { useEffect, useRef, useState, type ButtonHTMLAttributes, type MouseEvent, type Ref } from "react";
import { cn } from "@/lib/cn";
import { getSetting } from "@/settings/store";
import { SpinnerFill } from "./spinners";
import { Tip } from "./tooltip";

export const buttonVariants = cva(
  "relative inline-flex shrink-0 cursor-pointer select-none items-center justify-center gap-1.5 whitespace-nowrap font-medium outline-none " +
    "transition-[background-color,color,box-shadow,scale,opacity] duration-[calc(160ms*var(--k-dur,1))] ease-out " +
    "active:not-disabled:not-aria-busy:scale-[0.97] disabled:cursor-not-allowed disabled:opacity-45 aria-busy:cursor-progress " +
    "k-ring",
  {
    variants: {
      variant: {
        primary: "bg-fg text-bg shadow-[0_1px_0_#fff3_inset] hover:not-disabled:bg-tint",
        secondary: "bg-surface-3 text-fg shadow-[0_1px_0_#ffffff0d_inset,0_0_0_1px_var(--color-line)] hover:not-disabled:bg-[color-mix(in_oklab,var(--color-surface-3),white_6%)]",
        ghost: "bg-transparent text-fg-muted hover:not-disabled:bg-tint/[0.06] hover:not-disabled:text-fg aria-expanded:bg-tint/[0.06] aria-expanded:text-fg",
        danger: "bg-[color-mix(in_oklab,var(--color-danger),black_18%)] text-on-accent shadow-[0_1px_0_#fff3_inset] hover:not-disabled:bg-[color-mix(in_oklab,var(--color-danger),black_10%)]",
        outline: "bg-transparent text-fg shadow-[0_0_0_1px_var(--color-line-strong)] hover:not-disabled:bg-tint/[0.04]",
      },
      size: {
        xs: "h-6 rounded-xs px-2 text-xs [&_svg]:size-3.5",
        sm: "h-7 rounded-sm px-2.5 text-[13px] [&_svg]:size-3.5",
        md: "h-8 rounded-sm px-3 text-[13px] [&_svg]:size-4",
        lg: "h-9 rounded-md px-4 text-sm [&_svg]:size-4",
        icon: "size-8 rounded-sm [&_svg]:size-4",
        "icon-sm": "size-7 rounded-xs [&_svg]:size-3.5",
      },
    },
    defaultVariants: { variant: "secondary", size: "md" },
  },
);

export type ButtonProps = Omit<ButtonHTMLAttributes<HTMLButtonElement>, "onClick"> &
  VariantProps<typeof buttonVariants> & {
    icon?: LucideIcon;
    iconRight?: LucideIcon;
    /** Forces the busy state (spinner shows immediately). */
    pending?: boolean;
    /** Return a promise to keep the button busy until it settles. */
    onClick?: (e: MouseEvent<HTMLButtonElement>) => void | Promise<unknown>;
    ref?: Ref<HTMLButtonElement>;
  };

/** Busy state for an async action: `busy` at once, `spinning` only after ui.feedback.spinner_delay. */
export function useBusy() {
  const [busy, setBusy] = useState(false);
  const [spinning, setSpinning] = useState(false);
  const timer = useRef<ReturnType<typeof setTimeout>>(undefined);
  const alive = useRef(true);
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
      clearTimeout(timer.current);
    };
  }, []);
  const track = (p: Promise<unknown>) => {
    setBusy(true);
    clearTimeout(timer.current);
    timer.current = setTimeout(() => alive.current && setSpinning(true), getSetting("ui.feedback.spinner_delay"));
    const done = () => {
      clearTimeout(timer.current);
      if (!alive.current) return;
      setBusy(false);
      setSpinning(false);
    };
    p.then(done, done);
    return p;
  };
  return { busy, spinning, track };
}

export function Button({
  variant,
  size,
  icon: Icon,
  iconRight: IconRight,
  pending,
  onClick,
  className,
  children,
  disabled,
  type = "button",
  ...rest
}: ButtonProps) {
  const { busy, spinning, track } = useBusy();
  const isBusy = !!pending || busy;
  const showSpinner = !!pending || spinning;
  const handle = (e: MouseEvent<HTMLButtonElement>) => {
    if (isBusy) return e.preventDefault();
    const r = onClick?.(e);
    if (r && typeof (r as Promise<unknown>).then === "function") void track(r as Promise<unknown>).catch(() => {});
  };
  return (
    <button
      type={type}
      {...rest}
      disabled={disabled}
      aria-busy={isBusy || undefined}
      onClick={handle}
      className={cn(buttonVariants({ variant, size }), className)}
    >
      <span
        className={cn(
          "inline-flex items-center justify-center gap-[inherit] transition-[opacity,filter,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out",
          showSpinner && "scale-95 opacity-0 blur-[2px]",
        )}
      >
        {Icon && <Icon aria-hidden strokeWidth={1.9} />}
        {children}
        {IconRight && <IconRight aria-hidden strokeWidth={1.9} />}
      </span>
      <span
        aria-hidden
        className={cn(
          "pointer-events-none absolute inset-0 grid place-items-center transition-[opacity,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out",
          showSpinner ? "scale-100 opacity-100" : "scale-75 opacity-0",
        )}
      >
        {showSpinner && <SpinnerFill size={size === "xs" || size === "icon-sm" ? 12 : 14} />}
      </span>
    </button>
  );
}

export function IconButton({
  label,
  shortcut,
  tipSide,
  size = "icon",
  variant = "ghost",
  ...rest
}: Omit<ButtonProps, "children" | "iconRight"> & {
  label: string;
  shortcut?: string[] | string[][];
  tipSide?: "top" | "bottom" | "left" | "right";
}) {
  return (
    <Tip content={label} shortcut={shortcut} side={tipSide}>
      <Button aria-label={label} size={size} variant={variant} {...rest} />
    </Tip>
  );
}

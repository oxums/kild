import { Popover } from "@base-ui/react/popover";
import { Search, X } from "lucide-react";
import { createContext, use, useEffect, useRef, useState, type InputHTMLAttributes, type PointerEvent, type ReactNode, type Ref, type TextareaHTMLAttributes } from "react";
import { cn } from "@/lib/cn";
import { settingNode } from "@/settings/SettingLink";
import { getSetting } from "@/settings/store";
import { Kbd } from "./kbd";
import { tipPopupClass } from "./tooltip";
import "./ui.css";

const field =
  "k-no-ring w-full min-w-0 rounded-sm bg-surface-2 text-[13px] text-fg shadow-[0_0_0_1px_var(--color-line)] outline-none placeholder:text-fg-subtle " +
  "transition-[box-shadow,background-color] duration-[calc(140ms*var(--k-dur,1))] ease-out " +
  // Not while it has the focus or an error: a hover rule is stronger than either, and would hide their rings.
  "hover:not-disabled:not-focus-visible:not-aria-invalid:shadow-[0_0_0_1px_var(--color-line-strong)] " +
  "focus-visible:bg-surface-3 focus-visible:shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-accent)_70%,transparent),0_0_0_3px_color-mix(in_oklab,var(--color-accent)_22%,transparent)] focus-visible:outline-none " +
  "aria-invalid:shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-danger)_70%,transparent)] aria-invalid:focus-visible:shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-danger)_70%,transparent),0_0_0_3px_color-mix(in_oklab,var(--color-danger)_22%,transparent)] disabled:opacity-50";

export type InputProps = InputHTMLAttributes<HTMLInputElement> & { ref?: Ref<HTMLInputElement>; mono?: boolean };

export function Input({ className, mono, ...rest }: InputProps) {
  return <input {...rest} className={cn(field, "h-8 px-2.5", mono && "font-mono text-xs", className)} />;
}

export function Textarea({
  className,
  mono,
  ...rest
}: TextareaHTMLAttributes<HTMLTextAreaElement> & { ref?: Ref<HTMLTextAreaElement>; mono?: boolean }) {
  return (
    <textarea
      {...rest}
      className={cn(field, "field-sizing-content min-h-16 resize-y px-2.5 py-1.5 leading-5", mono && "font-mono text-xs", className)}
    />
  );
}

/**
 * Where fields put their hint: "line" under the control (the default), or
 * "tip": behind the title, shown on click and closed soon after the pointer left both
 * (dense forms like a service's Settings tab).
 */
export const HintMode = createContext<"line" | "tip">("line");

/** A field's title; in HintMode "tip" with a hint, a button that shows the hint in a popover. */
export function FieldTitle({ label, hint, htmlFor, className }: { label: ReactNode; hint?: ReactNode; htmlFor?: string; className?: string }) {
  const tip = use(HintMode) === "tip" && hint != null && hint !== "";
  const [open, setOpen] = useState(false);
  // The pointer needs a moment from the title to the tip, which can have a link.
  const leaving = useRef<ReturnType<typeof setTimeout>>(undefined);
  const stay = () => clearTimeout(leaving.current);
  const leave = (e: PointerEvent) => {
    if (e.pointerType !== "mouse") return;
    stay();
    leaving.current = setTimeout(() => setOpen(false), getSetting("ui.feedback.hint_close_delay"));
  };
  useEffect(() => stay, []);
  if (!tip)
    return (
      <label htmlFor={htmlFor} className={className}>
        {label}
      </label>
    );
  return (
    <>
      {htmlFor && (
        <>
          <label htmlFor={htmlFor} className="sr-only">
            {label}
          </label>
          {/* For the control's aria-describedby: the title itself is skipped by keyboard and screen readers. */}
          <span id={`${htmlFor}-hint`} hidden>
            {hint}
          </span>
        </>
      )}
      <Popover.Root open={open} onOpenChange={setOpen}>
        <Popover.Trigger
          aria-hidden={htmlFor ? true : undefined}
          tabIndex={htmlFor ? -1 : undefined}
          onPointerEnter={stay}
          onPointerLeave={leave}
          className={cn(
            "k-ring -mx-1 self-start rounded-xs px-1 text-left underline decoration-fg-faint decoration-dotted underline-offset-[3px] transition-colors duration-150 hover:decoration-fg-subtle data-popup-open:decoration-fg-subtle",
            className,
          )}
        >
          {label}
        </Popover.Trigger>
        <Popover.Portal>
          <Popover.Positioner side="top" align="start" sideOffset={6} collisionPadding={8} className="z-50">
            <Popover.Popup initialFocus={false} onPointerEnter={stay} onPointerLeave={leave} className={cn(tipPopupClass, "block max-w-80 text-pretty")}>
              {settingNode(hint)}
            </Popover.Popup>
          </Popover.Positioner>
        </Popover.Portal>
      </Popover.Root>
    </>
  );
}

/** Label + control + hint/error. The message line is always reserved so an error never shifts the layout. */
export function Field({
  label,
  hint,
  error,
  children,
  htmlFor,
  className,
}: {
  /** Omit only when the control has its own aria-label. */
  label?: ReactNode;
  hint?: ReactNode;
  error?: ReactNode;
  children: ReactNode;
  htmlFor?: string;
  className?: string;
}) {
  // In tip mode the hint lives behind the title; only an error takes a line.
  const tipped = use(HintMode) === "tip" && !!label;
  return (
    <div className={cn("flex flex-col gap-1.5", className)}>
      {label && <FieldTitle label={label} hint={hint} htmlFor={htmlFor} className="text-xs font-medium text-fg-muted" />}
      {children}
      {tipped ? (
        error != null && error !== false && (
          <span role="alert" className="text-2xs leading-4 text-pretty text-danger">
            {settingNode(error)}
          </span>
        )
      ) : (
      /* Hint and error share one grid cell: the line is as tall as the longer of the two, so both wrap whole and swapping them never moves anything. */
      <div className="grid min-h-4 text-2xs leading-4 text-pretty">
        <span
          aria-hidden={error ? true : undefined}
          className={cn(
            "col-start-1 row-start-1 text-fg-subtle transition-[opacity,translate] duration-[calc(160ms*var(--k-dur,1))] ease-out",
            error && "pointer-events-none -translate-y-0.5 opacity-0",
          )}
        >
          {settingNode(hint)}
        </span>
        <span
          role={error ? "alert" : undefined}
          className={cn(
            "col-start-1 row-start-1 text-danger transition-[opacity,translate] duration-[calc(160ms*var(--k-dur,1))] ease-out",
            !error && "pointer-events-none translate-y-0.5 opacity-0", // it lies over the hint, which may have a link
          )}
        >
          {settingNode(error)}
        </span>
      </div>
      )}
    </div>
  );
}

/** A search field with a magnifier, a clear button and an optional shortcut hint. Escape clears. */
export function SearchInput({
  value,
  onChange,
  shortcut,
  className,
  ref: outer,
  ...rest
}: Omit<InputProps, "value" | "onChange"> & {
  value: string;
  onChange: (v: string) => void;
  shortcut?: string[];
}) {
  const ref = useRef<HTMLInputElement>(null);
  return (
    <div className={cn("group/search relative", className)}>
      <Search aria-hidden size={14} className="pointer-events-none absolute top-1/2 left-2.5 -translate-y-1/2 text-fg-subtle" />
      <Input
        ref={(el) => {
          ref.current = el; // the clear button refocuses it; a caller's ref gets it too
          if (typeof outer === "function") outer(el);
          else if (outer) outer.current = el;
        }}
        type="search"
        {...rest}
        value={value}
        onChange={(e) => onChange(e.target.value)}
        onKeyDown={(e) => {
          if (e.key === "Escape" && value) {
            e.stopPropagation();
            onChange("");
          }
          rest.onKeyDown?.(e);
        }}
        className="pr-14 pl-8 [&::-webkit-search-cancel-button]:hidden"
      />
      <div className="absolute top-1/2 right-1.5 flex -translate-y-1/2 items-center">
        <button
          type="button"
          tabIndex={-1}
          aria-label="Clear"
          onClick={() => {
            onChange("");
            ref.current?.focus();
          }}
          className={cn(
            "grid size-5 place-items-center rounded-full text-fg-subtle transition-[opacity,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:bg-tint/10 hover:text-fg active:scale-90",
            value ? "scale-100 opacity-100" : "pointer-events-none scale-75 opacity-0",
          )}
        >
          <X size={12} />
        </button>
        {shortcut && (
          <Kbd
            keys={shortcut}
            className={cn("pointer-events-none absolute right-0 transition-opacity duration-[calc(140ms*var(--k-dur,1))]", value && "opacity-0")}
          />
        )}
      </div>
    </div>
  );
}

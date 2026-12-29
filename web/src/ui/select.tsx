// Select on Base UI: the popup lines the chosen item up over the trigger like
// a macOS pop-up button, typeahead and keyboard come from Base UI.
import { Select as Base } from "@base-ui/react/select";
import { Check, ChevronDown, ChevronsUpDown } from "lucide-react";
import type { ReactNode } from "react";
import { cn } from "@/lib/cn";
import { useSetting } from "@/settings/store";
import "./ui.css";

export interface SelectItem<T extends string> {
  value: T;
  label: string;
  icon?: ReactNode;
  hint?: string;
  /** A second line; any item with one makes the select "rich" (two-line rows and trigger, like a macOS pop-up with subtitles). */
  description?: string;
  badge?: string;
  badgeTone?: "accent" | "warn" | "neutral";
  /** Trailing content of the description line, e.g. a Docs link. Clicks on it don't select the row. */
  extra?: ReactNode;
  /** Shown but not selectable. Say why in description: it is shown whole then, on as many lines as it takes. */
  disabled?: boolean;
}

const tones = {
  accent: "bg-accent/14 text-accent",
  warn: "bg-warning/15 text-warning",
  neutral: "bg-tint/[0.07] text-fg-muted",
};

function Badge({ it }: { it: SelectItem<string> }) {
  if (!it.badge) return null;
  return <span className={cn("shrink-0 rounded-full px-1.5 text-2xs leading-4 font-medium", tones[it.badgeTone ?? "neutral"])}>{it.badge}</span>;
}

/** Stops a click inside a row (a link) from selecting it. */
const keep = { onPointerDown: stop, onPointerUp: stop, onMouseUp: stop, onClick: stop } as const;
function stop(e: { stopPropagation: () => void }) {
  e.stopPropagation();
}

export function Select<T extends string>({
  value,
  onChange,
  items,
  placeholder = "Select…",
  className,
  footer,
  disabled,
  variant = "field",
  oneLine,
  "aria-label": ariaLabel,
}: {
  value: T | null | undefined;
  onChange: (v: T) => void;
  items: SelectItem<T>[];
  placeholder?: string;
  className?: string;
  footer?: ReactNode;
  disabled?: boolean;
  /** field: a boxed control for forms. bare: no box of its own, for selects that sit inside a pill or toolbar. */
  variant?: "field" | "bare";
  /** Descriptions and icons only in the menu: the field keeps the height of every other one. */
  oneLine?: boolean;
  "aria-label"?: string;
}) {
  const density = useSetting("ui.menu.density");
  const cur = items.find((i) => i.value === value);
  const rich = items.some((i) => i.description);
  // Descriptions always show in the menu; only a boxed field has room for one under its value.
  const stacked = rich && variant === "field" && !oneLine;
  return (
    <Base.Root value={value ?? null} onValueChange={(v) => v != null && onChange(v as T)} disabled={disabled}>
      <Base.Trigger
        aria-label={ariaLabel}
        className={cn(
          "inline-flex min-w-32 items-center gap-2 text-left text-fg outline-none select-none",
          "transition-[box-shadow,background-color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out active:scale-[0.98]",
          "k-ring data-disabled:opacity-45",
          stacked && "h-auto min-h-11 w-full py-1.5",
          variant === "field"
            ? "h-8 rounded-sm bg-surface-2 pr-2 pl-2.5 text-[13px] shadow-[0_0_0_1px_var(--color-line)] hover:shadow-[0_0_0_1px_var(--color-line-strong)] data-popup-open:bg-surface-3"
            : "h-full rounded-lg pr-3 pl-3 text-sm hover:bg-tint/[0.04] data-popup-open:bg-tint/[0.06]",
          className,
        )}
      >
        {cur?.icon && !oneLine && <span className="grid size-4 shrink-0 place-items-center text-fg-muted">{cur.icon}</span>}
        {stacked ? (
          <span className="flex min-w-0 flex-1 flex-col">
            <span className="flex items-center gap-1.5">
              <Base.Value className={cn("min-w-0 truncate", !cur && "text-fg-subtle")}>{() => cur?.label ?? placeholder}</Base.Value>
              {cur && <Badge it={cur} />}
            </span>
            {cur?.description && <span className="truncate text-2xs leading-4 text-fg-subtle">{cur.description}</span>}
          </span>
        ) : (
          <span className="flex min-w-0 flex-1 items-center gap-1.5">
            <Base.Value className={cn("min-w-0 truncate", !cur && "text-fg-subtle")}>{() => cur?.label ?? placeholder}</Base.Value>
            {cur && oneLine && <Badge it={cur} />}
          </span>
        )}
        <Base.Icon
          className={cn(
            "shrink-0 text-fg-subtle",
            variant === "bare" && "transition-transform duration-[calc(220ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.4,0.64,1)] in-data-popup-open:rotate-180",
          )}
        >
          {variant === "field" ? <ChevronsUpDown size={13} /> : <ChevronDown size={16} />}
        </Base.Icon>
      </Base.Trigger>
      <Base.Portal>
        <Base.Positioner sideOffset={4} collisionPadding={8} className="z-[60] outline-none">
          <Base.Popup
            className={cn(
              "k-no-ring flex max-h-(--available-height) min-w-(--anchor-width) origin-(--transform-origin) flex-col overflow-hidden rounded-md border border-line bg-overlay p-1 text-fg shadow-pop backdrop-blur-xl outline-none",
              "transition-[opacity,scale] duration-[calc(180ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.3,0.64,1)]",
              "data-starting-style:scale-95 data-starting-style:opacity-0 data-ending-style:opacity-0 data-ending-style:duration-[calc(100ms*var(--k-dur,1))]",
              "data-[side=none]:data-starting-style:scale-100",
              // rich rows truncate their subtitle, so the popup needs a definite width: the trigger's, at least 20rem
              rich && "w-[max(var(--anchor-width),20rem)] max-w-[calc(100vw-2rem)]",
            )}
          >
            <Base.List className="min-h-0 overflow-y-auto overscroll-contain">
              {items.map((it) => (
                <Base.Item
                  key={it.value}
                  value={it.value}
                  disabled={it.disabled}
                  className={cn(
                    "group flex cursor-default items-center gap-2 rounded-sm pr-2 pl-1.5 text-[13px] outline-none select-none",
                    rich ? "py-1" : density === "comfortable" ? "h-[30px]" : "h-[26px]",
                    "data-highlighted:bg-tint/[0.08] data-selected:bg-accent/[0.14] data-selected:data-highlighted:bg-accent/[0.22]",
                    // A disabled row's description is its reason: that stays readable.
                    it.description ? "data-disabled:items-start data-disabled:*:first:mt-px data-disabled:*:first:opacity-45" : "data-disabled:opacity-45",
                  )}
                >
                  {/* One slot: the check takes the icon's place on the selected row (as in context menus). */}
                  <span className="relative grid size-4 shrink-0 place-items-center text-accent">
                    {it.icon && (
                      <span className="grid place-items-center text-fg-muted transition-[opacity,scale] duration-[calc(180ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.3,0.64,1)] group-data-selected:scale-50 group-data-selected:opacity-0">
                        {it.icon}
                      </span>
                    )}
                    <Check
                      size={13}
                      strokeWidth={2.4}
                      aria-hidden
                      className="absolute scale-50 opacity-0 transition-[opacity,scale] duration-[calc(180ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.3,0.64,1)] group-data-selected:scale-100 group-data-selected:opacity-100"
                    />
                  </span>
                  {rich ? (
                    <span className="flex min-w-0 flex-1 flex-col">
                      <span className={cn("flex items-center gap-1.5", it.disabled && it.description && "opacity-45")}>
                        <Base.ItemText className="min-w-0 truncate" title={it.label}>{it.label}</Base.ItemText>
                        <Badge it={it} />
                        {it.extra && (
                          <span {...keep} className="ml-auto shrink-0 text-2xs opacity-0 transition-opacity duration-150 group-data-highlighted:opacity-100">
                            {it.extra}
                          </span>
                        )}
                      </span>
                      {it.description && (
                        <span className={cn("text-2xs leading-4 text-fg-subtle", it.disabled ? "text-pretty break-words" : "truncate")} title={it.disabled ? undefined : it.description}>
                          {it.description}
                        </span>
                      )}
                    </span>
                  ) : (
                    <span className="flex min-w-0 flex-1 items-center gap-1.5">
                      <Base.ItemText className="min-w-0 truncate">{it.label}</Base.ItemText>
                      <Badge it={it} />
                    </span>
                  )}
                  {it.hint && <span className="ml-3 shrink-0 font-mono text-2xs text-fg-subtle">{it.hint}</span>}
                </Base.Item>
              ))}
            </Base.List>
            {footer && <div className="mt-1 border-t border-line px-1 pt-1">{footer}</div>}
          </Base.Popup>
        </Base.Positioner>
      </Base.Portal>
    </Base.Root>
  );
}

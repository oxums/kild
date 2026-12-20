// A text field with suggestions (WAI-ARIA combobox, list autocomplete): free text is always
// allowed; the suggestions are filtered as you type, Up/Down moves, Enter picks, Esc closes.
// The popup looks and springs like Select's and floats over the page, so nothing shifts.
import { Autocomplete as Base } from "@base-ui/react/autocomplete";
import { cn } from "@/lib/cn";
import { useSetting } from "@/settings/store";
import { Input } from "./input";

type InputProps = Omit<React.ComponentProps<typeof Input>, "value" | "onChange" | "defaultValue">;

/** `label`: what a suggestion shows, when the item is longer (e.g. the whole query a term completes). */
export function AutocompleteInput({
  value,
  onChange,
  items,
  label,
  ...input
}: InputProps & { value: string; onChange(v: string): void; items: readonly string[]; label?(item: string): string }) {
  const density = useSetting("ui.menu.density");
  return (
    <Base.Root items={items} value={value} onValueChange={(v) => onChange(v)} openOnInputClick>
      <Base.Input render={<Input autoComplete="off" spellCheck={false} {...input} />} />
      <Base.Portal>
        <Base.Positioner sideOffset={4} collisionPadding={8} className="z-[60] outline-none">
          <Base.Popup
            className={cn(
              "k-no-ring flex max-h-(--available-height) min-w-(--anchor-width) origin-(--transform-origin) flex-col overflow-hidden rounded-md border border-line bg-overlay p-1 text-fg shadow-pop backdrop-blur-xl outline-none",
              "transition-[opacity,scale] duration-[calc(180ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.3,0.64,1)]",
              "data-starting-style:scale-95 data-starting-style:opacity-0 data-ending-style:opacity-0 data-ending-style:duration-[calc(100ms*var(--k-dur,1))]",
              // Nothing matches what is typed: no empty box.
              "not-has-[[role=option]]:hidden",
            )}
          >
            <Base.List className="min-h-0 overflow-y-auto overscroll-contain">
              {(item: string) => (
                <Base.Item
                  key={item}
                  value={item}
                  className={cn(
                    "flex cursor-default items-center rounded-sm px-2 font-mono text-xs outline-none select-none data-highlighted:bg-tint/[0.08]",
                    density === "comfortable" ? "h-[30px]" : "h-[26px]",
                  )}
                >
                  {label ? label(item) : item}
                </Base.Item>
              )}
            </Base.List>
          </Base.Popup>
        </Base.Positioner>
      </Base.Portal>
    </Base.Root>
  );
}

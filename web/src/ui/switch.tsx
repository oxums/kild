import { Switch as Base } from "@base-ui/react/switch";
import { cn } from "@/lib/cn";
import "./ui.css";

/** iOS-style switch; the thumb stretches while pressed, like Apple's. */
export function Switch({
  checked,
  onCheckedChange,
  disabled,
  className,
  ...rest
}: {
  checked: boolean;
  onCheckedChange: (v: boolean) => void;
  disabled?: boolean;
  className?: string;
  id?: string;
  "aria-label"?: string;
  "aria-describedby"?: string;
}) {
  return (
    <Base.Root
      {...rest}
      checked={checked}
      onCheckedChange={(v) => onCheckedChange(v)}
      disabled={disabled}
      className={cn(
        "group relative inline-flex h-[18px] w-[30px] shrink-0 items-center rounded-full bg-surface-3 p-0.5 shadow-[inset_0_0_0_1px_var(--color-line)] outline-none",
        "transition-[background-color] duration-[calc(200ms*var(--k-dur,1))] ease-out data-checked:bg-live data-disabled:opacity-45",
        "k-ring",
        className,
      )}
    >
      <Base.Thumb
        className={cn(
          "block h-3.5 w-3.5 rounded-full bg-white shadow-[0_1px_2px_#0006]",
          "transition-[translate,width] duration-[calc(260ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.36,0.64,1)]",
          "group-active:not-group-data-disabled:w-[18px] data-checked:translate-x-3 group-active:data-checked:translate-x-2",
        )}
      />
    </Base.Root>
  );
}

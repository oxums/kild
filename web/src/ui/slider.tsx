import { Slider as Base } from "@base-ui/react/slider";
import { cn } from "@/lib/cn";
import "./ui.css";

function fmt(v: number, step: number) {
  const d = step < 1 ? Math.min(3, String(step).split(".")[1]?.length ?? 0) : 0;
  return v.toFixed(d);
}

export function Slider({
  value,
  onChange,
  min,
  max,
  step = 1,
  unit,
  className,
  onCommit,
  valueText,
  "aria-label": ariaLabel,
}: {
  value: number;
  onChange: (v: number) => void;
  min: number;
  max: number;
  step?: number;
  unit?: string;
  className?: string;
  /** Fires once when the drag ends (save here to avoid a request per pixel). */
  onCommit?: (v: number) => void;
  /** What a screen reader says for a value (e.g. "5 minutes" when the slider moves over stop indexes). */
  valueText?: (v: number) => string;
  "aria-label"?: string;
}) {
  return (
    <Base.Root
      value={value}
      min={min}
      max={max}
      step={step}
      onValueChange={(v) => onChange(v as number)}
      onValueCommitted={(v) => onCommit?.(v as number)}
      className={cn("flex w-full items-center gap-3", className)}
    >
      <Base.Control className="group flex h-5 flex-1 touch-none items-center">
        <Base.Track className="relative h-1 w-full rounded-full bg-surface-3 transition-[height] duration-[calc(160ms*var(--k-dur,1))] ease-out group-hover:h-1.5">
          <Base.Indicator className="rounded-full bg-accent" />
          <Base.Thumb
            aria-label={ariaLabel}
            getAriaValueText={valueText ? (_, v) => valueText(v) : undefined}
            className={cn(
              "size-3.5 rounded-full bg-white shadow-[0_1px_3px_#0008,0_0_0_0.5px_#0003] outline-none",
              "transition-[scale,box-shadow] duration-[calc(200ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.36,0.64,1)]",
              "hover:scale-110 active:scale-125 data-dragging:scale-125 k-ring",
            )}
          />
        </Base.Track>
      </Base.Control>
      <span className="min-w-12 text-right font-mono text-2xs text-fg-muted tabular">
        {fmt(value, step)}
        {unit && <span className="text-fg-subtle"> {unit}</span>}
      </span>
    </Base.Root>
  );
}

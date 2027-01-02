// A component instance's logo (Settings › AI rows, Add provider, the component
// page): its own icon when it has one, else its component's from the catalog.
// InstanceLogoPicker makes it the trigger of the shared IconPicker, like a
// service's icon in its panel.
import type { ComponentProps } from "react";
import type { Icon } from "@/api/types";
import { NodeIcon } from "@/canvas/NodeIcon";
import { iconOf } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { IconPicker } from "@/panel/IconPicker";
import { Tip } from "@/ui/tooltip";

const SPARKLES: Icon = { kind: "lucide", value: "sparkles" };

interface LogoProps {
  /** The catalog's icon: a Lucide name or "svgl:<slug>". */
  icon?: string;
  /** The instance's own icon; wins over icon. */
  custom?: Icon;
  name: string;
  size?: number;
  /** Shown when neither is set. */
  fallback?: Icon;
  /** Without the plate behind it. */
  plain?: boolean;
}

export function InstanceLogo({ icon, custom, name, size = 28, fallback = SPARKLES, plain }: LogoProps) {
  const shown = custom?.kind ? custom : (iconOf(icon) ?? fallback);
  if (plain) return <NodeIcon icon={shown} name={name} size={size} />;
  return (
    <span className="grid shrink-0 place-items-center rounded-[8px] bg-surface-2 text-fg-muted shadow-[0_0_0_1px_var(--color-line)]" style={{ width: size, height: size }}>
      <NodeIcon icon={shown} name={name} size={Math.round(size * 0.6)} />
    </span>
  );
}

/** The logo as a button opening the icon picker. onChange(null): back to the catalog's icon. disabled: just the logo. */
export function InstanceLogoPicker({
  custom,
  onChange,
  open,
  onOpenChange,
  disabled,
  ...logo
}: Omit<LogoProps, "custom"> & { custom?: Icon; onChange(icon: Icon | null): void; open?: boolean; onOpenChange?(open: boolean): void; disabled?: boolean }) {
  if (disabled) return <InstanceLogo {...logo} custom={custom} />;
  return (
    <IconPicker value={custom?.kind ? custom : undefined} onChange={onChange} open={open} onOpenChange={onOpenChange}>
      <LogoButton aria-label={`Change the icon of ${logo.name}`}>
        <InstanceLogo {...logo} custom={custom} />
      </LogoButton>
    </IconPicker>
  );
}

// The picker's trigger props (ref, handlers, aria) reach the <button> through the spread, as IconButton does.
function LogoButton({ className, ...rest }: ComponentProps<"button">) {
  return (
    <Tip content="Change icon">
      <button
        type="button"
        {...rest}
        className={cn(
          // Spring press (overshooting ease out), quicker on the way down; scale only, so nothing around it moves.
          "shrink-0 rounded-[8px] transition-[scale,filter] duration-[calc(320ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.56,0.64,1)] hover:brightness-110 active:scale-[0.9] active:duration-[calc(90ms*var(--k-dur,1))] data-popup-open:scale-[0.95] k-ring",
          className,
        )}
      />
    </Tip>
  );
}

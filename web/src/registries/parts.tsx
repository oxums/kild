import { CircleCheck, CircleX, Package, TriangleAlert, type LucideProps } from "lucide-react";
import { createElement, type ReactNode } from "react";
import { brandIcon } from "@/canvas/NodeIcon";
import { cn } from "@/lib/cn";
import { settingNode } from "@/settings/SettingLink";
import { BRANDS, type Tone } from "./logic";

/** The registry's logo; a parcel for one Kild does not know. */
export const RegistryIcon = ({ preset, ...p }: { preset: string | undefined } & LucideProps) => createElement(preset && BRANDS[preset] ? brandIcon(BRANDS[preset]) : Package, p);

export const TONES: Record<Tone, string> = { ok: "text-live", bad: "text-danger", warn: "text-warning", none: "text-fg-subtle" };
export const ToneIcon = ({ tone, ...p }: { tone: Tone } & LucideProps) => createElement(tone === "ok" ? CircleCheck : tone === "bad" ? CircleX : TriangleAlert, p);

/** What a registry said, as a callout. */
export function Verdict({ tone, title, children, action }: { tone: Exclude<Tone, "none">; title: string; children?: ReactNode; action?: ReactNode }) {
  return (
    <div role={tone === "ok" ? "status" : "alert"} className={cn("flex gap-2.5 rounded-md px-3 py-2.5 text-xs text-pretty", { ok: "bg-live/8", bad: "bg-danger/8", warn: "bg-warning/8" }[tone])}>
      <ToneIcon tone={tone} size={15} strokeWidth={2} aria-hidden className={cn("mt-px shrink-0", TONES[tone])} />
      <div className="flex min-w-0 flex-1 flex-col items-start gap-1">
        <span className="text-[13px] leading-[18px] font-medium break-words text-fg">{title}</span>
        {children && <span className="leading-[17px] break-words text-fg-muted select-text">{typeof children === "string" ? settingNode(children) : children}</span>}
        {action}
      </div>
    </div>
  );
}

// The support tier of a component (D99): official (built into Kild or signed with
// its release key), verified (signed by a key this instance trusts), community
// (unsigned, allowed by component.packages.allow_unsigned) or experimental
// (declared so by its author). The tooltip says what the tier promises and where
// the component comes from.
import { BadgeCheck, FlaskConical, ShieldCheck, Users } from "lucide-react";
import { cn } from "@/lib/cn";
import { Tip } from "@/ui/tooltip";
import type { PackageRef, Tier, TierInfo } from "./api";

// shortcut: mirrors component.Tiers (core/component/tier.go); GET /v1/component-packages serves the same list.
export const tiers: TierInfo[] = [
  { tier: "official", title: "Official", promise: "Made by Kild: tested in CI against the conformance suite for its kind, supported with each release." },
  { tier: "verified", title: "Verified", promise: "Signed by a publisher whose key this instance trusts. The publisher supports it; Kild checks its contracts when it loads." },
  { tier: "community", title: "Community", promise: "Loaded without a trusted signature because unsigned packages are allowed. Nobody vouched for it." },
  { tier: "experimental", title: "Experimental", promise: "Declared experimental by its author: may change or break between versions." },
];

const look: Record<Tier, { icon: typeof BadgeCheck; cls: string }> = {
  official: { icon: BadgeCheck, cls: "bg-accent/12 text-accent" },
  verified: { icon: ShieldCheck, cls: "bg-live/12 text-live" },
  community: { icon: Users, cls: "bg-tint/[0.06] text-fg-muted" },
  experimental: { icon: FlaskConical, cls: "bg-warning/12 text-warning" },
};

function origin(pkg?: PackageRef | null): string {
  if (!pkg) return "Built into Kild.";
  if (pkg.index) return `Installed from the index ${pkg.index}, ${pkg.signer ? `signed by ${pkg.publisher || "its publisher"} (key ${pkg.keyId})` : "unsigned"}.`;
  const who = pkg.signer === "official" ? "signed with Kild's release key" : pkg.signer === "trusted" ? `signed by ${pkg.publisher || "a trusted publisher"} (key ${pkg.keyId})` : "unsigned";
  return `From the drop-in package ${pkg.file}, ${who}.`;
}

export function TierBadge({ tier, pkg, from, compact, className }: { tier?: Tier | string; pkg?: PackageRef | null; /** Where it comes from, when it is not installed. */ from?: string; compact?: boolean; className?: string }) {
  const info = tiers.find((t) => t.tier === tier);
  if (!info) return null;
  const { icon: Icon, cls } = look[info.tier];
  return (
    <Tip
      content={
        <span className="flex max-w-72 flex-col gap-1">
          <span className="font-medium">{info.title} tier</span>
          <span>{info.promise}</span>
          <span className="text-fg-subtle">{from ?? origin(pkg)}</span>
        </span>
      }
    >
      <span
        className={cn("pointer-events-auto inline-flex h-5 shrink-0 items-center gap-1 rounded-full px-1.5 text-[10.5px] font-medium", cls, className)}
        aria-label={`${info.title} tier`}
      >
        <Icon size={11} strokeWidth={2.2} aria-hidden />
        {!compact && info.title}
      </span>
    </Tip>
  );
}

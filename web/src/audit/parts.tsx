// Small pieces of the audit screen: the action pill (coloured by family, red
// for destructive verbs), the actor (avatar, token or system mark) and the
// shared now-ticker.
import { Bot, KeyRound, Layers } from "lucide-react";
import { useEffect, useState } from "react";
import { cn } from "@/lib/cn";
import { actionTone, familyOf, type AuditEntry, type FamilyTone, AUDIT_UI } from "./logic";

const TONE: Record<FamilyTone, string> = {
  accent: "bg-accent/14 text-accent",
  live: "bg-live/14 text-live",
  warning: "bg-warning/15 text-warning",
  danger: "bg-danger/15 text-danger",
  building: "bg-building/15 text-building",
  queued: "bg-queued/15 text-queued",
  staged: "bg-staged/15 text-staged",
  neutral: "bg-tint/[0.07] text-fg-muted",
};

/** member.role_changed as a pill: the family bold, the verb lighter. */
export function ActionPill({ action, className }: { action: string; className?: string }) {
  const fam = familyOf(action);
  const rest = action.slice(fam.length);
  return (
    <span className={cn("inline-flex h-5 max-w-full min-w-0 items-center rounded-full px-2 font-mono text-[11px] leading-none", TONE[actionTone(action)], className)} title={action}>
      <span className="font-semibold">{fam}</span>
      <span className="truncate opacity-80">{rest}</span>
    </span>
  );
}

const hue = (s: string) => [...s].reduce((h, c) => (h * 31 + c.charCodeAt(0)) % 360, 7);

/** A round mark: initials for people, a key for tokens, layers for who came through the main instance, a bot for the system. */
export function Avatar({ e, size = 20 }: { e: Pick<AuditEntry, "actorKind" | "actorId" | "actorName">; size?: number }) {
  const base = "grid shrink-0 place-items-center rounded-full font-semibold";
  if (e.actorKind === "system")
    return (
      <span className={cn(base, "bg-surface-3 text-fg-subtle")} style={{ width: size, height: size }} aria-label="System">
        <Bot size={size * 0.6} strokeWidth={2} />
      </span>
    );
  const id = e.actorId ?? e.actorName ?? "?";
  const label = (e.actorName ?? id).replace(/^usr_/, "");
  return (
    <span className="relative shrink-0" style={{ width: size, height: size }}>
      <span className={cn(base, "size-full text-on-accent")} style={{ background: `oklch(0.55 0.13 ${hue(id)})`, fontSize: size * 0.45 }} aria-hidden>
        {label.slice(0, 1).toUpperCase()}
      </span>
      {(e.actorKind === "token" || e.actorKind === "main") && (
        <span className="absolute -right-1 -bottom-1 grid size-3 place-items-center rounded-full bg-surface-3 text-fg shadow-[0_0_0_1.5px_var(--color-surface)]" aria-label={e.actorKind === "main" ? "through the main instance" : "via an API token"}>
          {e.actorKind === "main" ? <Layers size={7} strokeWidth={2.5} /> : <KeyRound size={7} strokeWidth={2.5} />}
        </span>
      )}
    </span>
  );
}

export const actorLabel = (e: Pick<AuditEntry, "actorKind" | "actorName" | "actorId">) => (e.actorKind === "system" ? "Kild" : e.actorName || e.actorId || "Unknown");

/** Now, refreshed every AUDIT_UI.tick, for relative times without impure renders. */
export function useNow(): number {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), AUDIT_UI.tick);
    return () => clearInterval(t);
  }, []);
  return now;
}

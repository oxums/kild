// Small pieces shared by the team screens: avatars, sections and cards in the
// Settings look, role selects with one-line explanations, springy row lists
// and the quota meter.
import type { LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { hueOf, initials, ROLE_INFO, roleLabel, type MeterTone } from "./logic";

export const card = "overflow-hidden rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]";

/** headless: the tab already names it, so only the actions show (the title stays for screen readers). */
export function Section({ title, icon: Icon, blurb, action, headless, children }: { title: string; icon: LucideIcon; blurb?: ReactNode; action?: ReactNode; headless?: boolean; children: ReactNode }) {
  return (
    <section className="mb-10" aria-label={headless ? title : undefined}>
      {(!headless || action) && <header className="mb-2 flex min-h-7 items-center gap-2.5">
        {!headless && (
          <>
            <span className="grid size-6 place-items-center rounded-[7px] bg-surface-3 text-fg">
              <Icon size={13} strokeWidth={2} />
            </span>
            <h2 className="text-[15px] font-medium">{title}</h2>
          </>
        )}
        <span className="flex-1" />
        {action}
      </header>}
      {blurb && <p className="mb-3 text-xs text-pretty text-fg-subtle">{blurb}</p>}
      {children}
    </section>
  );
}

export function Avatar({ name, email, url, size = 28, dim }: { name: string; email: string; url?: string; size?: number; dim?: boolean }) {
  const hue = hueOf(email || name);
  return (
    <span
      aria-hidden
      className={cn("relative grid shrink-0 place-items-center overflow-hidden rounded-full font-medium text-on-accent/90 select-none", dim && "opacity-50 grayscale")}
      style={{ width: size, height: size, fontSize: size * 0.38, background: `linear-gradient(135deg, oklch(0.55 0.12 ${hue}), oklch(0.42 0.1 ${(hue + 40) % 360}))` }}
    >
      {initials(name, email)}
      {url && <img src={url} alt="" className="absolute inset-0 size-full object-cover" loading="lazy" referrerPolicy="no-referrer" />}
    </span>
  );
}

/** Name over email; fixed two-line height so rows never jump. */
export function Person({ name, email, url, dim, badge }: { name: string; email: string; url?: string; dim?: boolean; badge?: ReactNode }) {
  return (
    <div className="flex min-w-0 items-center gap-2.5">
      <Avatar name={name} email={email} url={url} dim={dim} />
      <div className="min-w-0">
        <div className="flex items-center gap-1.5 text-[13px] leading-[18px] text-fg">
          <span className="truncate">{name || email.split("@")[0]}</span>
          {badge}
        </div>
        <div className="truncate text-2xs leading-4 text-fg-subtle">{email}</div>
      </div>
    </div>
  );
}

export function Chip({ children, tone = "neutral", className }: { children: ReactNode; tone?: "neutral" | "accent" | "warn" | "danger" | "live"; className?: string }) {
  const tones = { neutral: "bg-tint/[0.07] text-fg-muted", accent: "bg-accent/14 text-accent", warn: "bg-warning/15 text-warning", danger: "bg-crashed/15 text-crashed", live: "bg-live/14 text-live" };
  return <span className={cn("inline-flex h-4 shrink-0 items-center rounded-full px-1.5 text-[10px] leading-4 font-medium whitespace-nowrap", tones[tone], className)}>{children}</span>;
}

export function RoleSelect({ roles, value, onChange, disabled, className, label = "Role" }: { roles: readonly string[]; value: string; onChange(r: string): void; disabled?: boolean; className?: string; label?: string }) {
  return (
    <Select
      value={value}
      onChange={onChange}
      disabled={disabled}
      aria-label={label}
      className={cn("w-32", className)}
      items={roles.map((r) => ({ value: r, label: roleLabel(r), description: ROLE_INFO[r]?.blurb }))}
    />
  );
}

/** Stagger only the first reveal; rows added later just slide in. */
export function useFirstReveal() {
  const first = useRef(true);
  useEffect(() => {
    const t = setTimeout(() => (first.current = false), 600);
    return () => clearTimeout(t);
  }, []);
  return first;
}

/** A springy list of rows inside a card: stagger on first reveal, slide in when added, collapse when removed. */
export function Rows<T>({ items, keyOf, children, stagger: staggerProp }: { items: T[]; keyOf(t: T): string; children(t: T): ReactNode; stagger?: number }) {
  const staggerSetting = useSetting("ui.team.list_stagger");
  const stagger = staggerProp ?? staggerSetting;
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const first = useFirstReveal();
  return (
    <AnimatePresence initial={true}>
      {items.map((t, i) => (
        <motion.div
          key={keyOf(t)}
          layout="position"
          initial={{ opacity: 0, y: reduce ? 0 : 6 }}
          animate={{ opacity: 1, y: 0, transition: { ...spring, delay: first.current ? (i * stagger) / 1000 : 0 } }}
          exit={{ opacity: 0, height: 0, transition: { duration: 0.18 } }}
          className={cn("overflow-hidden border-line", i > 0 && "border-t")}
        >
          {children(t)}
        </motion.div>
      ))}
    </AnimatePresence>
  );
}

export function SkeletonRows({ n = 3, height = 52 }: { n?: number; height?: number }) {
  return (
    <>
      {Array.from({ length: n }, (_, i) => (
        <div key={i} className={cn("flex items-center gap-3 px-4", i > 0 && "border-t border-line")} style={{ minHeight: height }}>
          <Skeleton className="size-7 rounded-full" />
          <span className="flex flex-1 flex-col gap-1">
            <Skeleton className="h-4 w-40" />
            <Skeleton className="h-3 w-28" />
          </span>
          <Skeleton className="h-7 w-32" />
        </div>
      ))}
    </>
  );
}

const meterFill: Record<MeterTone, string> = { ok: "bg-live", warn: "bg-warning", over: "bg-crashed", unlimited: "bg-tint/15" };

/** A used/limit bar: the fill springs to its width (scaleX, so it never reflows). Colour is backed by text, never alone (WCAG 1.4.1). */
export function MeterBar({ fill, tone, label, className }: { fill: number; tone: MeterTone; label: string; className?: string }) {
  const spring = useSpring("gentle");
  return (
    // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- <meter> can't spring its fill or be styled consistently across browsers
    <div role="meter" aria-label={label} aria-valuemin={0} aria-valuemax={100} aria-valuenow={Math.round(fill * 100)} className={cn("h-1.5 overflow-hidden rounded-full bg-surface-3", className)}>
      <motion.div
        className={cn("h-full w-full origin-left rounded-full transition-colors duration-300", meterFill[tone])}
        initial={{ scaleX: 0 }}
        animate={{ scaleX: tone === "unlimited" ? 1 : fill }}
        transition={spring}
        style={tone === "unlimited" ? { backgroundImage: "repeating-linear-gradient(135deg, transparent 0 4px, color-mix(in oklab, var(--color-tint) 6%, transparent) 4px 8px)" } : undefined}
      />
    </div>
  );
}

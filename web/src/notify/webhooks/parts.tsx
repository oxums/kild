// Small pieces of the webhooks screen: highlighted JSON, the delivery status
// chip, health dots, the format badge and the copy button. Status is always
// glyph + colour + text (WCAG 1.4.1), never colour alone.
import { Check, CircleAlert, CircleCheck, CircleDashed, Clock, Copy, RotateCw } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { memo, useEffect, useRef, useState, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { countdown, formatBadge, STATUS_LABEL, tokenize, type Tok } from "./logic";
import type { DeliveryStatus, EffectiveFormat, Format, WebhookRecent } from "./types";

// ---------------------------------------------------------------- clock

/** A clock for countdowns and relative times; ticks every `every` ms while mounted. */
export function useNow(every = 1000): number {
  const [now, setNow] = useState(Date.now);
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), every);
    return () => clearInterval(t);
  }, [every]);
  return now;
}

// ---------------------------------------------------------------- JSON

const tokClass: Record<Tok["t"], string> = {
  key: "text-cpu",
  str: "text-net-in",
  num: "text-net-out",
  bool: "text-ram",
  null: "text-fg-subtle",
  punct: "text-fg-subtle",
  text: "text-fg-muted",
};

/** JSON (or any text) in mono with token colours. Long bodies scroll inside a capped box. */
export const Code = memo(function Code({ text, json = true, className, maxH = "max-h-72" }: { text: string; json?: boolean; className?: string; maxH?: string }) {
  return (
    <pre className={cn("overflow-auto rounded-sm bg-canvas px-3 py-2 font-mono text-[11.5px] leading-[1.55] whitespace-pre-wrap break-all shadow-[inset_0_0_0_1px_var(--color-line)] select-text", maxH, className)}>
      {json
        ? tokenize(text).map((t, i) => (
            <span key={i} className={tokClass[t.t]}>
              {t.v}
            </span>
          ))
        : <span className="text-fg-muted">{text || "(empty)"}</span>}
    </pre>
  );
});

/** Copy with a check that pops in place (the button never changes size). */
export function CopyButton({ text, label, className }: { text: string | (() => string); label: string; className?: string }) {
  const [done, setDone] = useState(false);
  const t = useRef<ReturnType<typeof setTimeout>>(undefined);
  useEffect(() => () => clearTimeout(t.current), []);
  return (
    <Tip content={done ? "Copied" : label}>
      <button
        type="button"
        aria-label={label}
        onClick={(e) => {
          e.stopPropagation();
          const copied = () => {
            setDone(true);
            clearTimeout(t.current);
            t.current = setTimeout(() => setDone(false), 1400);
          };
          const refused = () => toast({ title: "Couldn't copy it", description: "The browser blocked clipboard access. Allow it for this site, or select the text and press Ctrl+C.", tone: "danger" });
          void navigator.clipboard.writeText(typeof text === "function" ? text() : text).then(copied, refused);
        }}
        className={cn(
          "relative grid size-6 shrink-0 place-items-center rounded-xs text-fg-subtle outline-none k-ring hover:bg-tint/[0.06] hover:text-fg active:scale-[0.94]",
          "transition-[background-color,color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out",
          className,
        )}
      >
        <Copy size={12.5} strokeWidth={2} className={cn("transition-[opacity,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out", done ? "scale-50 opacity-0" : "scale-100 opacity-100")} />
        <Check
          size={13}
          strokeWidth={2.4}
          className={cn("absolute text-live transition-[opacity,scale] duration-[calc(220ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.56,0.64,1)]", done ? "scale-100 opacity-100" : "scale-50 opacity-0")}
        />
      </button>
    </Tip>
  );
}

// ---------------------------------------------------------------- status

const statusMeta: Record<DeliveryStatus, { icon: typeof Check; cls: string }> = {
  pending: { icon: CircleDashed, cls: "bg-tint/[0.06] text-fg-muted" },
  retrying: { icon: RotateCw, cls: "bg-restarting/14 text-restarting" },
  succeeded: { icon: CircleCheck, cls: "bg-live/12 text-live" },
  failed: { icon: CircleAlert, cls: "bg-danger/14 text-danger" },
};

/**
 * The status chip. Retrying shows the countdown to the next attempt; the chip
 * is fixed-width per status (tabular digits), so a ticking countdown never
 * moves the row. A status change crossfades with a small blur.
 */
export function StatusChip({ status, nextAttemptAt, className }: { status: DeliveryStatus; nextAttemptAt?: string; className?: string }) {
  const reduce = useReduce();
  const { icon: Icon, cls } = statusMeta[status];
  const ticking = (status === "retrying" || status === "pending") && !!nextAttemptAt;
  return (
    <span className={cn("relative inline-flex h-5 w-[118px] shrink-0 items-center overflow-hidden rounded-full text-2xs font-medium", className)}>
      <AnimatePresence initial={false} mode="popLayout">
        <motion.span
          key={status}
          initial={reduce ? { opacity: 0 } : { opacity: 0, scale: 0.9, filter: "blur(2px)" }}
          animate={{ opacity: 1, scale: 1, filter: "blur(0px)" }}
          exit={reduce ? { opacity: 0 } : { opacity: 0, scale: 0.9, filter: "blur(2px)" }}
          transition={{ duration: 0.18, ease: [0.23, 1, 0.32, 1] }}
          className={cn("inline-flex h-5 items-center gap-1 rounded-full pr-2 pl-1.5", cls)}
        >
          <Icon aria-hidden size={11} strokeWidth={2.3} className={cn(status === "retrying" && "animate-[spin_2.4s_linear_infinite] motion-reduce:animate-none")} />
          {STATUS_LABEL[status]}
          {ticking && <Countdown at={nextAttemptAt} short className="font-mono font-normal tabular-nums opacity-80" />}
        </motion.span>
      </AnimatePresence>
    </span>
  );
}

/** A live countdown to `at` ("in 2m 05s"); only this text re-renders each second. */
export function Countdown({ at, short, className }: { at: string | undefined; short?: boolean; className?: string }) {
  const now = useNow(1000);
  const left = countdown(at, now);
  if (!left) return null;
  return <span className={className}>{short ? left.replace(/^in /, "") : left}</span>;
}

// ---------------------------------------------------------------- health dots

/**
 * The latest outcomes, oldest left. Success is a filled green pill, failure a
 * taller red bar with a gap (shape + colour). Empty slots keep the strip's
 * width fixed, so a new delivery shifts nothing. Each dot opens its delivery.
 */
export function HealthDots({ dots, slots, onOpen }: { dots: WebhookRecent[]; slots: number; onOpen: (deliveryId: string) => void }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const pad = Math.max(0, slots - dots.length);
  return (
    // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a strip of animated buttons
    <div role="list" aria-label={`Last ${dots.length} deliveries`} className="flex h-5 items-center gap-[3px]">
      {Array.from({ length: pad }, (_, i) => (
        <span key={`e${i}`} aria-hidden className="h-2 w-[5px] rounded-full bg-tint/[0.06]" />
      ))}
      <AnimatePresence initial={false}>
        {dots.map((d) => (
          <Tip key={d.deliveryId} content={`${d.ok ? "Delivered" : "Failed"}${d.statusCode ? ` · ${d.statusCode}` : ""} · ${new Date(d.at).toLocaleString()}`}>
            <motion.button
              type="button"
              // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- each dot is a button in the strip
              role="listitem"
              aria-label={`${d.ok ? "Delivered" : "Failed"} ${d.statusCode ?? ""} at ${new Date(d.at).toLocaleString()}`}
              onClick={(e) => {
                e.stopPropagation();
                onOpen(d.deliveryId);
              }}
              initial={reduce ? { opacity: 0 } : { opacity: 0, scale: 0.4 }}
              animate={{ opacity: 1, scale: 1 }}
              transition={spring}
              className={cn(
                "w-[5px] rounded-full outline-none k-ring transition-[scale,filter] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:scale-y-[1.3] hover:brightness-125",
                d.ok ? "h-2 bg-live/80" : "h-3.5 bg-danger",
              )}
            />
          </Tip>
        ))}
      </AnimatePresence>
    </div>
  );
}

// ---------------------------------------------------------------- badges

const formatTone: Record<EffectiveFormat, string> = {
  standard: "bg-tint/[0.06] text-fg-muted",
  slack: "bg-[#4a154b]/60 text-[#ecb22e]",
  discord: "bg-[#5865f2]/18 text-[#a5b0ff]",
};

/** "auto → Slack", animated when the detection changes while typing. */
export function FormatBadge({ format, effective, className }: { format: Format; effective: EffectiveFormat; className?: string }) {
  const reduce = useReduce();
  const label = formatBadge(format, effective);
  return (
    <span className={cn("inline-flex h-5 shrink-0 items-center overflow-hidden rounded-full px-2 font-mono text-2xs transition-colors duration-[calc(200ms*var(--k-dur,1))]", formatTone[effective], className)}>
      <AnimatePresence initial={false} mode="popLayout">
        <motion.span
          key={label}
          initial={reduce ? { opacity: 0 } : { y: 8, opacity: 0, filter: "blur(1px)" }}
          animate={{ y: 0, opacity: 1, filter: "blur(0px)" }}
          exit={reduce ? { opacity: 0 } : { y: -8, opacity: 0, filter: "blur(1px)" }}
          transition={{ type: "spring", duration: 0.35, bounce: 0.25 }}
        >
          {label}
        </motion.span>
      </AnimatePresence>
    </span>
  );
}

export function Pill({ children, tone = "neutral", icon: Icon, title }: { children: ReactNode; tone?: "neutral" | "warn" | "danger" | "ok"; icon?: typeof Clock; title?: string }) {
  const tones = { neutral: "bg-tint/[0.06] text-fg-muted", warn: "bg-warning/14 text-warning", danger: "bg-danger/14 text-danger", ok: "bg-live/12 text-live" };
  return (
    <span title={title} className={cn("inline-flex h-5 shrink-0 items-center gap-1 rounded-full px-2 text-2xs font-medium", tones[tone])}>
      {Icon && <Icon aria-hidden size={11} strokeWidth={2.2} />}
      {children}
    </span>
  );
}

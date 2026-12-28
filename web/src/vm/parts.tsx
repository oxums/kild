// Pieces the machine's card and its panel share: the state in words with its
// mark, the address that copies itself, and the quiet lines and banners.
import { Check, ChevronDown, Copy, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copyText } from "@/panel/CopyButton";
import { SettingText } from "@/settings/SettingLink";
import { getSetting } from "@/settings/store";
import { SpinnerClassic, SpinnerTrace } from "@/ui/spinners";
import { toneText } from "@/ui/status";
import { Tip } from "@/ui/tooltip";
import type { Machine } from "./logic";

const dot: Partial<Record<Machine["tone"], string>> = { live: "bg-live", crashed: "bg-crashed", old: "bg-old" };

/** The state's mark: trace while it boots (loading.dev), classic while it goes down, a hollow ring when it is off. */
function Mark({ m, progress }: { m: Machine; progress?: number }) {
  if (m.state === "creating" || m.state === "starting") return <SpinnerTrace size={11} progress={progress} />;
  if (m.busy) return <SpinnerClassic size={12} />;
  if (m.state === "off") return <span aria-hidden className="size-2 rounded-full border-[1.5px] border-current" />;
  return <span aria-hidden className={cn("size-1.5 rounded-full", dot[m.tone] ?? "bg-current")} />;
}

/** The state in its colour; the words crossfade in a fixed-height line when it changes. `note` follows, dimmed. */
export function MachineLine({ m, label, progress, note, className }: { m: Machine; label?: string; progress?: number; note?: string; className?: string }) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  return (
    // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a live state, not a form's result
    <span role="status" className={cn("relative flex h-4 min-w-0 items-center gap-1.5 text-xs leading-4 tabular transition-colors duration-[calc(300ms*var(--k-dur,1))]", toneText[m.tone], className)}>
      <span className="grid size-3 shrink-0 place-items-center">
        <Mark m={m} progress={progress} />
      </span>
      <AnimatePresence initial={false} mode="popLayout">
        <motion.span
          key={m.state}
          className="min-w-0 truncate"
          initial={{ opacity: 0, y: reduce ? 0 : 5, filter: "blur(2px)" }}
          animate={{ opacity: 1, y: 0, filter: "blur(0px)" }}
          exit={{ opacity: 0, y: reduce ? 0 : -5, filter: "blur(2px)", transition: { duration: 0.1 } }}
          transition={spring}
        >
          {label ?? m.label}
          {note && <span className="text-fg-subtle"> · {note}</span>}
        </motion.span>
      </AnimatePresence>
    </span>
  );
}

/** The machine's address: click to copy. The icon's box is always there, so nothing moves when it shows. */
export function AddressChip({ address, className }: { address: string; className?: string }) {
  const [copied, setCopied] = useState(0);
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  useEffect(() => {
    if (!copied) return;
    const t = setTimeout(() => setCopied(0), getSetting("ui.feedback.copied_duration"));
    return () => clearTimeout(t);
  }, [copied]);
  const Icon = copied ? Check : Copy;
  return (
    <Tip content={copied ? "Copied" : "Its address on the environment's network. Click to copy"}>
      <button
        type="button"
        aria-label={`Copy address ${address}`}
        onClick={(e) => {
          e.stopPropagation();
          void copyText(address, "address").then((ok) => ok && setCopied((n) => n + 1));
        }}
        onDoubleClick={(e) => e.stopPropagation()}
        className={cn(
          "k-ring group/addr -mx-1 flex h-[18px] min-w-0 items-center gap-1 rounded-[5px] px-1 font-mono text-2xs text-fg-muted outline-none transition-[background-color,color,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out hover:bg-tint/[0.06] hover:text-fg active:scale-[0.97]",
          className,
        )}
      >
        <span className="truncate tabular">{address}</span>
        <span className={cn("grid size-3 shrink-0 place-items-center transition-opacity duration-150", copied ? "text-live" : "opacity-0 group-hover/addr:opacity-100 group-focus-visible/addr:opacity-100")}>
          <AnimatePresence initial={false} mode="popLayout">
            <motion.span key={copied ? "y" : "n"} initial={{ scale: reduce ? 1 : 0.5, opacity: 0 }} animate={{ scale: 1, opacity: 1 }} exit={{ scale: reduce ? 1 : 0.5, opacity: 0, transition: { duration: 0.1 } }} transition={spring}>
              <Icon size={11} strokeWidth={copied ? 2.6 : 2} aria-hidden />
            </motion.span>
          </AnimatePresence>
        </span>
        <span aria-live="polite" className="sr-only">
          {copied ? "Address copied" : ""}
        </span>
      </button>
    </Tip>
  );
}

/** A block that opens and closes by its height. */
export function Reveal({ show, children, className }: { show: boolean; children: ReactNode; className?: string }) {
  const spring = useSpring("snappy");
  return (
    <AnimatePresence initial={false}>
      {show && (
        <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className={cn("shrink-0 overflow-hidden", className)}>
          {children}
        </motion.div>
      )}
    </AnimatePresence>
  );
}

/** One quiet line: what is so, and what to do about it. */
export function Quiet({ icon: Icon, children }: { icon: LucideIcon; children: ReactNode }) {
  return (
    <p className="flex gap-2 text-2xs text-pretty text-fg-subtle">
      <Icon size={12} aria-hidden className="mt-[3px] shrink-0" />
      <span className="min-w-0 flex-1">{children}</span>
    </p>
  );
}

/** What went wrong, with its details to unfold. */
export function Banner({ icon: Icon, tone, title, body, errors = [], log, actions }: { icon: LucideIcon; tone: "danger" | "warning"; title: string; body: ReactNode; errors?: string[]; log?: string; actions?: ReactNode }) {
  const [open, setOpen] = useState(false);
  const spring = useSpring("snappy");
  const danger = tone === "danger";
  return (
    <div
      role="alert"
      className={cn(
        "flex items-start gap-2.5 rounded-lg px-3 py-2.5 text-xs text-pretty text-fg-muted",
        danger ? "bg-danger/10 shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-danger)_30%,transparent)]" : "bg-warning/[0.07] shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-warning)_24%,transparent)]",
      )}
    >
      <Icon size={14} className={cn("mt-px shrink-0", danger ? "text-danger" : "text-warning")} aria-hidden />
      <div className="flex min-w-0 flex-1 flex-col gap-1.5">
        <p>
          <span className={cn("font-medium", danger ? "text-danger" : "text-warning")}>{title} </span>
          {typeof body === "string" ? <SettingText text={body} /> : body}
        </p>
        {errors.length > 0 && (
          <ul className="flex max-h-24 flex-col gap-0.5 overflow-y-auto font-mono text-2xs text-fg">
            {errors.map((e, i) => (
              <li key={i} className="break-words">
                {e}
              </li>
            ))}
          </ul>
        )}
        {(log || actions) && (
          <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
            {log && (
              <button type="button" aria-expanded={open} onClick={() => setOpen(!open)} className="k-ring -mx-1 flex items-center gap-1 rounded-[5px] px-1 text-fg-muted transition-colors duration-150 hover:text-fg">
                <motion.span animate={{ rotate: open ? 0 : -90 }} transition={spring} className="inline-flex">
                  <ChevronDown size={13} aria-hidden />
                </motion.span>
                {open ? "Hide its log" : "Show its log"}
              </button>
            )}
            {actions}
          </div>
        )}
        {log && (
          <Reveal show={open}>
            <pre className="max-h-44 overflow-auto rounded-md bg-bg p-2.5 font-mono text-2xs leading-[1.5] whitespace-pre-wrap text-fg-muted shadow-[inset_0_0_0_1px_var(--color-line)] [scrollbar-width:thin]">{log}</pre>
          </Reveal>
        )}
      </div>
    </div>
  );
}

/** What is said over a console or a screen: in its middle, or as a pill at its top. */
export function Overlay({ id, top, children }: { id: string; top?: boolean; children: ReactNode }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <AnimatePresence initial={false}>
      {children && (
        <motion.div
          key={id}
          initial={reduce ? { opacity: 0 } : { opacity: 0, scale: 0.97, y: 4 }}
          animate={{ opacity: 1, scale: 1, y: 0 }}
          exit={{ opacity: 0, scale: 0.98 }}
          transition={spring}
          className={cn("pointer-events-none absolute inset-0 grid p-6", top ? "place-items-start justify-center pt-3" : "place-items-center bg-bg/70 backdrop-blur-[2px]")}
        >
          <div className="pointer-events-auto">{children}</div>
        </motion.div>
      )}
    </AnimatePresence>
  );
}

export function Line({ pill, children }: { pill?: boolean; children: ReactNode }) {
  return <div className={cn("flex items-center gap-2.5 text-[13px] text-fg-muted", pill && "rounded-full bg-surface px-3 py-1.5 text-xs shadow-pop")}>{children}</div>;
}

/** Why there is nothing to see, and the way to it. */
export function Card({ icon: Icon, title, text, children }: { icon?: LucideIcon; title: string; text: string; children?: ReactNode }) {
  return (
    <div className="flex max-w-80 flex-col items-center gap-2 rounded-lg bg-surface px-5 py-4 text-center shadow-float">
      {Icon && <Icon size={18} strokeWidth={1.75} className="text-fg-muted" aria-hidden />}
      <div className="font-display text-sm text-fg">{title}</div>
      <div className="max-h-40 overflow-y-auto text-[12.5px] break-words text-pretty text-fg-muted">
        <SettingText text={text} />
      </div>
      {children && <div className="mt-1 flex gap-2">{children}</div>}
    </div>
  );
}

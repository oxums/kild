// Toasts, modelled on Sonner (https://sonner.emilkowal.ski, Emil Kowalski's
// "Building a toast component"): a stack where older toasts tuck behind the
// newest, expand on hover, pause their timers on hover and while the tab is
// hidden, swipe to dismiss, undo toasts with a countdown ring, and
// toast.promise for loading → success / error. Every undo toast is also an
// entry on the global undo stack (lib/undo.ts), so ⌘Z undoes it too.
//
// Default position is bottom-right: the canvas floating bar owns bottom-centre
// (docs/18-ui-design.md), and bottom-right is where Sonner and macOS put
// transient notices. Configurable with ui.feedback.toast_position.
import { AlertCircle, CheckCircle2, Info, X } from "lucide-react";
import { AnimatePresence, motion, type PanInfo } from "motion/react";
import { useEffect, useLayoutEffect, useRef, useState, useSyncExternalStore, type CSSProperties } from "react";
import { createPortal } from "react-dom";
import { ApiError } from "@/api/api";
import { cn } from "@/lib/cn";
import { forgetUndo, pushUndo, type UndoEntry } from "@/lib/undo";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { useBusy } from "./button";
import { SpinnerFill } from "./spinners";
import "./ui.css";

export type ToastTone = "neutral" | "success" | "danger" | "info";

export interface ToastOptions {
  title: string;
  description?: string;
  tone?: ToastTone;
  action?: { label: string; onClick(): void };
  /** Shows an Undo button with a countdown ring; the toast lasts ui.feedback.undo_duration. */
  undo?: () => void | Promise<unknown>;
  /** With undo: lets ⇧⌘Z redo the action after ⌘Z undid it. */
  redo?: () => void | Promise<unknown>;
  /** Milliseconds; Infinity keeps it until dismissed. */
  duration?: number;
  /** Reusing an id updates that toast in place. */
  id?: string;
}

interface ToastData extends ToastOptions {
  id: string;
  loading?: boolean;
  version: number;
}

// ---------------------------------------------------------------- store

let toasts: ToastData[] = [];
let nextId = 0;
const listeners = new Set<() => void>();
const emit = () => listeners.forEach((f) => f());
/** The undo-stack entry of each live undo toast. */
const undoOf = new Map<string, UndoEntry>();

function upsert(t: Omit<ToastData, "version">) {
  const prev = undoOf.get(t.id);
  if (prev && prev.undo !== t.undo) {
    forgetUndo(prev);
    undoOf.delete(t.id);
  }
  if (t.undo && prev?.undo !== t.undo) {
    const id = t.id;
    const entry: UndoEntry = { label: t.title, undo: t.undo, redo: t.redo, onUse: () => dismiss(id) };
    undoOf.set(id, entry);
    pushUndo(entry);
  }
  const i = toasts.findIndex((x) => x.id === t.id);
  if (i >= 0) toasts = toasts.map((x, k) => (k === i ? { ...t, version: x.version + 1 } : x));
  else toasts = [{ ...t, version: 0 }, ...toasts];
  emit();
  return t.id;
}

function dismiss(id?: string) {
  // The entry stays on the undo stack (it expires with ui.undo.depth); only the link to the toast goes.
  if (id) undoOf.delete(id);
  else undoOf.clear();
  toasts = id ? toasts.filter((t) => t.id !== id) : [];
  emit();
}

type Msg<T> = string | ToastOptions | ((v: T) => string | ToastOptions);
const resolveMsg = <T,>(m: Msg<T>, v: T): ToastOptions => {
  const r = typeof m === "function" ? m(v) : m;
  return typeof r === "string" ? { title: r } : r;
};

/** What went wrong, for a toast under its title: the API problem's detail, else the error's message. */
function errorDetail(e: unknown, title: string): string | undefined {
  const text = e instanceof ApiError ? [e.message, e.detail].filter((x) => x && x !== title).join(": ") : e instanceof Error ? e.message : typeof e === "string" ? e : "";
  return text || undefined;
}

/** A toast button that opens the guide where the server says it explains this error. */
export function guideAction(e: unknown): ToastOptions["action"] {
  const docs = e instanceof ApiError ? e.docs : undefined;
  return docs ? { label: "Open the guide", onClick: () => void window.open(docs, "_blank", "noopener") } : undefined;
}

export const toast = Object.assign(
  (opts: ToastOptions): string => upsert({ ...opts, id: opts.id ?? `t${++nextId}` }),
  {
    dismiss,
    /** Loading toast that turns into success or error when the promise settles. Returns the promise. */
    promise<T>(p: Promise<T>, m: { loading: string; success: Msg<T>; error: Msg<unknown> }): Promise<T> {
      const id = upsert({ id: `t${++nextId}`, title: m.loading, loading: true, duration: Infinity });
      p.then(
        (v) => upsert({ tone: "success", ...resolveMsg(m.success, v), id }),
        (e) => {
          // A bare title ("Couldn't restart") gets the server's what/why/fix as its description.
          const o = resolveMsg(m.error, e);
          upsert({ tone: "danger", action: guideAction(e), ...o, description: o.description ?? errorDetail(e, o.title), id });
        },
      );
      return p;
    },
  },
);

// ---------------------------------------------------------------- toaster

function useDocumentHidden() {
  return useSyncExternalStore(
    (f) => {
      document.addEventListener("visibilitychange", f);
      return () => document.removeEventListener("visibilitychange", f);
    },
    () => document.hidden,
    () => false,
  );
}

export function Toaster() {
  const list = useSyncExternalStore(
    (f) => {
      listeners.add(f);
      return () => listeners.delete(f);
    },
    () => toasts,
    () => toasts,
  );
  const position = useSetting("ui.feedback.toast_position");
  const max = useSetting("ui.feedback.toast_max");
  const alwaysExpand = useSetting("ui.feedback.toast_expand");
  const gap = useSetting("ui.feedback.toast_gap");
  const [hoveredRaw, setHovered] = useState(false);
  const [focused, setFocused] = useState(false);
  const section = useRef<HTMLElement>(null);
  // A button that goes while it has the keyboard says nothing, and the toasts would stay for ever.
  const stillFocused = () => setFocused((was) => was && !!section.current?.contains(document.activeElement));
  useEffect(stillFocused, [list]);
  const [dragging, setDragging] = useState(false);
  const [heights, setHeights] = useState<Record<string, number>>({});
  const hidden = useDocumentHidden();
  const hovered = (hoveredRaw || focused) && list.length > 0;
  const expanded = alwaysExpand || hovered || dragging;
  const paused = hovered || dragging || hidden;
  const top = position.startsWith("top");
  const center = position.endsWith("center");

  const shown = list.slice(0, max + 1); // one extra so the leaving one animates out from behind
  const h = (id: string | undefined) => heights[id ?? ""] ?? 56;
  const frontH = h(shown[0]?.id);
  const offsets = shown.map((_, i) => shown.slice(0, i).reduce((sum, t) => sum + h(t.id) + gap, 0));
  const total = expanded
    ? shown.reduce((sum, t) => sum + h(t.id) + gap, -gap)
    : frontH + Math.max(0, Math.min(shown.length, max) - 1) * 10;

  return createPortal(
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- it only hears that a button inside has the keyboard
    <section
      ref={section}
      aria-label="Notifications"
      aria-live="polite"
      onPointerEnter={() => setHovered(true)}
      onPointerLeave={() => !dragging && setHovered(false)}
      onFocus={(e) => e.target.matches(":focus-visible") && setFocused(true)} // or Tab leads to buttons nobody sees
      onBlur={(e) => !e.currentTarget.contains(e.relatedTarget) && setFocused(false)}
      style={{ height: list.length ? total : 0 }}
      className={cn(
        "pointer-events-auto fixed z-[70] w-[min(356px,calc(100vw-32px))]",
        top ? "top-4" : "bottom-4",
        center ? "left-1/2 -translate-x-1/2" : "right-4",
      )}
    >
      <AnimatePresence initial={false} onExitComplete={() => requestAnimationFrame(stillFocused)}>
        {shown.map((t, i) => (
          <ToastItem
            key={t.id}
            t={t}
            index={i}
            hiddenBehind={i >= max}
            expanded={expanded}
            offset={offsets[i]!}
            frontH={frontH}
            top={top}
            paused={paused}
            setHeights={setHeights}
            onDrag={setDragging}
          />
        ))}
      </AnimatePresence>
    </section>,
    document.body,
  );
}

const toneIcon = {
  success: <CheckCircle2 size={16} className="text-live" strokeWidth={2} />,
  danger: <AlertCircle size={16} className="text-danger" strokeWidth={2} />,
  info: <Info size={16} className="text-accent" strokeWidth={2} />,
  neutral: null,
};

function ToastItem({
  t,
  index,
  hiddenBehind,
  expanded,
  offset,
  frontH,
  top,
  paused,
  setHeights,
  onDrag,
}: {
  t: ToastData;
  index: number;
  hiddenBehind: boolean;
  expanded: boolean;
  offset: number;
  frontH: number;
  top: boolean;
  paused: boolean;
  setHeights: (f: (m: Record<string, number>) => Record<string, number>) => void;
  onDrag: (d: boolean) => void;
}) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const inner = useRef<HTMLDivElement>(null);
  const [exitX, setExitX] = useState(0);
  const undoDuration = useSetting("ui.feedback.undo_duration");
  const toastDuration = useSetting("ui.feedback.toast_duration");
  const duration = t.duration ?? (t.undo ? undoDuration : toastDuration);
  const remaining = useRef({ version: -1, ms: duration });
  const swipe = useSetting("ui.feedback.toast_swipe");
  const undo = useBusy();

  useLayoutEffect(() => {
    const el = inner.current;
    if (!el) return;
    const id = t.id;
    const report = () => {
      const px = el.offsetHeight;
      setHeights((m) => (m[id] === px ? m : { ...m, [id]: px }));
    };
    report();
    const ro = new ResizeObserver(report);
    ro.observe(el);
    return () => {
      ro.disconnect();
      setHeights((m) => {
        const { [id]: _, ...rest } = m;
        return rest;
      });
    };
  }, [t.id, setHeights]);

  useEffect(() => {
    if (paused || t.loading || !Number.isFinite(duration) || undo.busy) return;
    const rem = remaining.current;
    if (rem.version !== t.version) Object.assign(rem, { version: t.version, ms: duration }); // updated toast: full time again
    const start = Date.now();
    const timer = setTimeout(() => dismiss(t.id), rem.ms);
    return () => {
      clearTimeout(timer);
      rem.ms -= Date.now() - start;
    };
  }, [paused, t.version, t.loading, duration, t.id, undo.busy]);

  const dir = top ? 1 : -1;
  const collapsedBehind = !expanded && index > 0;
  const y = expanded ? dir * offset : dir * index * 10;
  const scale = expanded ? 1 : 1 - index * 0.05;

  const onDragEnd = (_: unknown, info: PanInfo) => {
    onDrag(false);
    if (Math.abs(info.offset.x) > swipe || Math.abs(info.velocity.x) > 600) {
      setExitX(Math.sign(info.offset.x || info.velocity.x) * 420);
      dismiss(t.id);
    }
  };

  // Beside the text, a long label would leave it a column one word wide.
  const below = !!t.action && t.action.label.length > 16;
  const action = t.action && (
    <button
      type="button"
      onClick={() => {
        t.action!.onClick();
        dismiss(t.id);
      }}
      className={cn(
        "inline-flex h-7 shrink-0 items-center rounded-sm bg-fg px-2.5 text-xs font-medium text-bg transition-[scale,opacity] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:opacity-90 active:scale-[0.96]",
        below ? "mt-2" : "-my-1",
      )}
    >
      {t.action.label}
    </button>
  );

  return (
    <motion.div
      layout={false}
      role={t.tone === "danger" ? "alert" : "status"}
      initial={reduce ? { opacity: 0 } : { opacity: 0, y: dir * -1 * 24, scale: 0.96 }}
      animate={{
        opacity: hiddenBehind ? 0 : 1,
        y,
        scale,
        height: collapsedBehind ? frontH : "auto",
        transition: spring,
      }}
      exit={exitX ? { x: exitX, opacity: 0, transition: { duration: 0.2 } } : { opacity: 0, scale: reduce ? 1 : 0.94, y: y + dir * -8, transition: { duration: 0.18 } }}
      drag="x"
      dragConstraints={{ left: 0, right: 0 }}
      dragElastic={0.6}
      dragSnapToOrigin
      onDragStart={() => onDrag(true)}
      onDragEnd={onDragEnd}
      style={{ zIndex: 100 - index, [top ? "top" : "bottom"]: 0, transformOrigin: top ? "bottom center" : "top center" } as CSSProperties}
      inert={hiddenBehind} // or Tab leads into it
      className={cn(
        "group/toast absolute right-0 left-0 overflow-hidden rounded-md border border-line bg-surface-2/95 shadow-float backdrop-blur-xl",
        hiddenBehind && "pointer-events-none",
      )}
    >
      <div
        ref={inner}
        className={cn(
          "flex items-start gap-2.5 px-3.5 py-3 transition-opacity duration-[calc(200ms*var(--k-dur,1))]",
          collapsedBehind && "opacity-0",
        )}
      >
        {(t.loading || (t.tone && t.tone !== "neutral")) && (
          <span className="mt-px grid size-4 shrink-0 place-items-center text-fg-muted">
            {t.loading ? <SpinnerFill size={14} /> : toneIcon[t.tone ?? "neutral"]}
          </span>
        )}
        <div className="min-w-0 flex-1">
          <div className="text-[13px] leading-[18px] font-medium text-fg">{t.title}</div>
          {t.description && (
            <div className="mt-0.5 text-xs leading-4 text-pretty text-fg-muted">
              <SettingText text={t.description} />
            </div>
          )}
          {below && action}
        </div>
        {t.undo && (
          <button
            type="button"
            aria-busy={undo.busy || undefined}
            onClick={() => {
              if (undo.busy) return;
              const entry = undoOf.get(t.id);
              if (entry) forgetUndo(entry); // so ⌘Z doesn't undo it a second time
              const r = t.undo!();
              if (r instanceof Promise) void undo.track(r).then(() => dismiss(t.id), () => {});
              else dismiss(t.id);
            }}
            className="relative -my-1 inline-flex h-7 shrink-0 items-center gap-1.5 rounded-sm bg-tint/[0.07] pr-2.5 pl-1.5 text-xs font-medium text-fg transition-[background-color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:bg-tint/[0.12] active:scale-[0.96]"
          >
            {undo.spinning ? <SpinnerFill size={14} /> : <CountdownRing duration={duration} paused={paused || undo.busy} key={t.version} />}
            Undo
          </button>
        )}
        {!below && action}
        {t.tone === "danger" && (
          // errors are often pasted into a bug report or a chat: title and what/why/fix in one go
          <CopyButton text={t.description ? `${t.title}\n${t.description}` : t.title} what="error" className="-my-0.5" />
        )}
        <button
          type="button"
          aria-label="Dismiss"
          onClick={() => dismiss(t.id)}
          className="-mt-0.5 -mr-1.5 grid size-5 shrink-0 place-items-center rounded-full text-fg-subtle opacity-0 transition-[opacity,background-color,scale] duration-[calc(140ms*var(--k-dur,1))] group-hover/toast:opacity-100 hover:bg-tint/10 hover:text-fg focus-visible:opacity-100 active:scale-90"
        >
          <X size={12} />
        </button>
      </div>
    </motion.div>
  );
}

/** A ring that empties over the undo window; pauses with the toast timer. */
function CountdownRing({ duration, paused }: { duration: number; paused: boolean }) {
  const c = 2 * Math.PI * 6;
  return (
    <svg aria-hidden width="16" height="16" viewBox="0 0 16 16" className="-rotate-90">
      <circle cx="8" cy="8" r="6" fill="none" stroke="currentColor" strokeOpacity="0.2" strokeWidth="2" />
      <circle
        cx="8"
        cy="8"
        r="6"
        fill="none"
        stroke="currentColor"
        strokeWidth="2"
        strokeLinecap="round"
        strokeDasharray={c}
        className="k-countdown"
        style={{ "--c": c, animationDuration: `${duration}ms`, animationPlayState: paused ? "paused" : "running" } as CSSProperties}
      />
    </svg>
  );
}

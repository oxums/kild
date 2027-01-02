// Confirmation for dangerous actions.
// - confirm() opens a modal and resolves true/false; skipped when ui.danger.skip_confirm.
// - typeToConfirm: the user types the resource name (GitHub's repo-delete pattern)
//   when ui.feedback.typed_confirm is on. If that setting is off, a hold is
//   required instead, so a delete never becomes a single click.
// - hold: the confirm button is a HoldButton (Emil Kowalski's hold-to-delete:
//   a clip-path fill that runs linearly over ui.feedback.hold_confirm and
//   snaps back quickly on release). Holding Space or Enter works too.
import { Check } from "lucide-react";
import { useEffect, useId, useRef, useState, useSyncExternalStore, type CSSProperties, type ReactNode, type Ref } from "react";
import { cn } from "@/lib/cn";
import { settingNode } from "@/settings/SettingLink";
import { getSetting, useSetting } from "@/settings/store";
import { Button } from "./button";
import { Dialog } from "./dialog";
import { Input } from "./input";
import { Truncated } from "./tooltip";
import "./ui.css";

export interface ConfirmOptions {
  title: string;
  body?: ReactNode;
  confirmLabel?: string;
  danger?: boolean;
  typeToConfirm?: string;
  hold?: boolean;
  /** Another yes beside the first one: `pick` runs, then confirm() resolves true. Such a question is always asked, and starts on Cancel: Enter does not choose between them. */
  second?: { label: string; pick(): void };
  /** Something to read before a yes: it asks also when ui.danger.skip_confirm is on, and starts on Cancel, so a held Enter approves nothing. */
  approve?: boolean;
}

interface Pending extends ConfirmOptions {
  id: number;
  resolve: (v: boolean) => void;
}

let queue: Pending[] = [];
let seq = 0;
const listeners = new Set<() => void>();
const emit = () => listeners.forEach((f) => f());

export function confirm(opts: ConfirmOptions): Promise<boolean> {
  if (!opts.approve && !opts.second && getSetting("ui.danger.skip_confirm")) return Promise.resolve(true);
  return new Promise((resolve) => {
    queue = [...queue, { ...opts, id: ++seq, resolve }];
    emit();
  });
}

function settle(id: number, v: boolean) {
  const p = queue.find((q) => q.id === id);
  if (!p) return;
  p.resolve(v);
  queue = queue.filter((q) => q.id !== id);
  emit();
}

export function ConfirmHost() {
  const q = useSyncExternalStore(
    (f) => {
      listeners.add(f);
      return () => listeners.delete(f);
    },
    () => queue,
    () => queue,
  );
  // Keep the last request rendered while the dialog animates out.
  const [last, setLast] = useState<Pending | null>(null);
  const cur = q[0] ?? null;
  if (cur && cur !== last) setLast(cur);
  const shown = cur ?? last;
  if (!shown) return null;
  return <ConfirmDialog key={shown.id} p={shown} open={!!cur && cur.id === shown.id} />;
}

function ConfirmDialog({ p, open }: { p: Pending; open: boolean }) {
  const typedSetting = useSetting("ui.feedback.typed_confirm");
  const typed = !!p.typeToConfirm && typedSetting;
  const hold = !!p.hold || (!!p.typeToConfirm && !typedSetting);
  const [text, setText] = useState("");
  const [shake, setShake] = useState(0);
  const inputRef = useRef<HTMLInputElement>(null);
  const confirmRef = useRef<HTMLButtonElement>(null);
  const cancelRef = useRef<HTMLButtonElement>(null);
  const matches = !typed || text.trim() === p.typeToConfirm;
  const label = p.confirmLabel ?? (p.danger ? "Delete" : "Confirm");
  const done = (v: boolean) => settle(p.id, v);

  const submit = () => {
    if (hold) return;
    if (!matches) return setShake((n) => n + 1);
    done(true);
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && done(false)}
      title={p.title}
      size="sm"
      initialFocus={typed ? inputRef : p.approve || p.second ? cancelRef : confirmRef}
      footer={
        <>
          <Button ref={cancelRef} variant="ghost" onClick={() => done(false)}>
            Cancel
          </Button>
          {p.second && (
            <Button
              onClick={() => {
                p.second!.pick();
                done(true);
              }}
            >
              {p.second.label}
            </Button>
          )}
          {hold ? (
            <HoldButton onConfirm={() => matches && done(true)} disabled={!matches} ref={confirmRef}>
              {label}
            </HoldButton>
          ) : (
            <Button ref={confirmRef} variant={p.danger ? "danger" : "primary"} disabled={!matches} onClick={submit} className="max-w-full [&>span]:min-w-0">
              <Truncated>{label}</Truncated>
            </Button>
          )}
        </>
      }
    >
      {(p.body || typed) && (
        <form
          onSubmit={(e) => {
            e.preventDefault();
            submit();
          }}
          className="flex flex-col gap-3"
        >
          {p.body && (
            // Who follows a link in the text has left the question: it does not stay open over the next page.
            // oxlint-disable-next-line jsx-a11y/click-events-have-key-events, jsx-a11y/no-static-element-interactions -- the link is what is clicked, and Enter on it is a click
            <div onClick={(e) => (e.target as Element).closest("a[href]:not([target=_blank])") && !(e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) && done(false)} className="text-pretty whitespace-pre-line text-fg-muted">
              {settingNode(p.body)}
            </div>
          )}
          {typed && <TypedName name={p.typeToConfirm!} value={text} onChange={setText} shake={shake} ref={inputRef} />}
        </form>
      )}
    </Dialog>
  );
}

/** The field a name is typed in to confirm; count shake up when it was submitted too early. Also for dialogs that ask more than confirm() can. */
export function TypedName({ name, value, onChange, shake = 0, ref }: { name: string; value: string; onChange(v: string): void; shake?: number; ref?: Ref<HTMLInputElement> }) {
  const id = useId();
  return (
    <div className="flex flex-col gap-1.5">
      <label htmlFor={id} className="text-xs text-fg-muted">
        Type <span className="rounded-[4px] bg-tint/[0.06] px-1 py-px font-mono text-fg select-all">{name}</span> to confirm
      </label>
      <div key={shake} className={cn("relative", shake > 0 && "k-shake")}>
        <Input
          ref={ref}
          id={id}
          mono
          value={value}
          autoComplete="off"
          spellCheck={false}
          aria-invalid={!name.startsWith(value.trim()) || undefined}
          onChange={(e) => onChange(e.target.value)}
          placeholder={name}
          className="pr-8"
        />
        <Check
          aria-hidden
          size={14}
          className={cn(
            "absolute top-1/2 right-2.5 -translate-y-1/2 text-live transition-[opacity,scale] duration-[calc(200ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.5,0.64,1)]",
            value.trim() === name ? "scale-100 opacity-100" : "scale-50 opacity-0",
          )}
        />
      </div>
    </div>
  );
}

/** Press and hold to fire. Pointer or Space/Enter. Releasing early snaps the fill back. */
export function HoldButton({
  onConfirm,
  children,
  duration,
  disabled,
  className,
  ref,
}: {
  onConfirm: () => void;
  children: ReactNode;
  duration?: number;
  disabled?: boolean;
  className?: string;
  ref?: Ref<HTMLButtonElement>;
}) {
  const setting = useSetting("ui.feedback.hold_confirm");
  const ms = duration ?? setting;
  const [holding, setHolding] = useState(false);
  const [fired, setFired] = useState(false);
  const timer = useRef<ReturnType<typeof setTimeout>>(undefined);
  useEffect(() => () => clearTimeout(timer.current), []);

  const start = () => {
    if (disabled || fired || holding) return;
    setHolding(true);
    timer.current = setTimeout(() => {
      setFired(true);
      setHolding(false);
      onConfirm();
    }, ms);
  };
  const stop = () => {
    clearTimeout(timer.current);
    setHolding(false);
  };
  const isKey = (k: string) => k === " " || k === "Enter";

  return (
    <button
      ref={ref}
      type="button"
      disabled={disabled}
      aria-label={`Hold to ${typeof children === "string" ? children.toLowerCase() : "confirm"}`}
      onPointerDown={(e) => {
        if (e.button !== 0) return;
        e.currentTarget.setPointerCapture(e.pointerId);
        start();
      }}
      onPointerUp={stop}
      onPointerCancel={stop}
      onLostPointerCapture={stop}
      onKeyDown={(e) => {
        if (!isKey(e.key)) return;
        e.preventDefault();
        if (!e.repeat) start();
      }}
      onKeyUp={(e) => isKey(e.key) && stop()}
      onBlur={stop}
      onContextMenu={(e) => e.preventDefault()}
      style={{ "--hold": `${ms}ms` } as CSSProperties}
      className={cn(
        "relative isolate inline-flex h-8 shrink-0 cursor-default items-center justify-center overflow-hidden rounded-sm px-3 text-[13px] font-medium whitespace-nowrap select-none",
        "bg-danger/15 text-danger shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-danger)_35%,transparent)]",
        "transition-[scale,opacity] duration-[calc(160ms*var(--k-dur,1))] ease-out disabled:opacity-45",
        holding && "scale-[0.97]",
        fired && "scale-100",
        "k-ring",
        className,
      )}
    >
      <span className="inline-flex items-center gap-1.5">{children}</span>
      {/* The fill: an identical label on solid red, revealed left→right with clip-path. */}
      <span
        aria-hidden
        className={cn(
          "absolute inset-0 inline-flex items-center justify-center gap-1.5 bg-danger text-on-accent",
          holding || fired
            ? "[clip-path:inset(0_0_0_0)] transition-[clip-path] duration-(--hold) ease-linear"
            : "[clip-path:inset(0_100%_0_0)] transition-[clip-path] duration-[calc(200ms*var(--k-dur,1))] ease-out",
        )}
      >
        {children}
      </span>
    </button>
  );
}

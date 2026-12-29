// Inputs shared by the sign-in and setup screens.
import { FixCard } from "@/fixes/FixHint";
import type { FixHint } from "@/fixes/logic";
import { Eye, EyeOff, TriangleAlert } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState, type KeyboardEvent, type MouseEvent, type ReactNode, type Ref } from "react";
import { ApiError } from "@/api/api";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { IconButton } from "@/ui/button";
import { Field, Input } from "@/ui/input";
import { passwordStrength } from "./password";

/** A short shake after a failed try. The form is not drawn anew for it, so the field keeps the cursor and a shown password stays shown. */
export function useShake() {
  const [on, setOn] = useState(false);
  return [{ className: on ? "k-shake" : undefined, onAnimationEnd: () => setOn(false) }, () => setOn(true)] as const;
}

/** To be typed over: after a failed try the cursor is there again, whatever sent the form. */
export function retype(input: HTMLInputElement | null) {
  input?.focus();
  input?.select();
}

/** Password with show/hide and a Caps Lock hint (web.dev sign-in form best practices). */
export function PasswordField({
  id,
  label,
  value,
  onChange,
  autoComplete,
  hint,
  error,
  ref,
}: {
  id: string;
  label: string;
  value: string;
  onChange(v: string): void;
  autoComplete: "current-password" | "new-password";
  hint?: ReactNode;
  error?: string;
  ref?: Ref<HTMLInputElement>;
}) {
  const [shown, setShown] = useState(false);
  const [caps, setCaps] = useState(false);
  const capsCheck = (e: KeyboardEvent | MouseEvent) => setCaps(e.getModifierState("CapsLock"));
  return (
    <Field label={label} htmlFor={id} error={error} hint={caps ? <span className="text-warning">Caps Lock is on</span> : hint}>
      <div className="relative">
        <Input
          ref={ref}
          id={id}
          type={shown ? "text" : "password"}
          autoComplete={autoComplete}
          spellCheck={false}
          required
          className="h-9 pr-10"
          value={value}
          aria-invalid={!!error || undefined}
          onChange={(e) => onChange(e.target.value)}
          onKeyDown={capsCheck}
          onKeyUp={capsCheck}
          onMouseDown={capsCheck}
          onBlur={() => setCaps(false)}
        />
        <IconButton
          label={shown ? "Hide password" : "Show password"}
          icon={shown ? EyeOff : Eye}
          size="icon-sm"
          className="absolute top-1 right-1"
          onClick={() => setShown((s) => !s)}
        />
      </div>
    </Field>
  );
}

const meterTone = ["bg-danger", "bg-danger", "bg-warning", "bg-live", "bg-live"];

/** The field for a new password, with what would make it better and four segments that fill with its strength. about: the person's name and address, which are poor ones. */
export function NewPasswordField({ about, ...field }: Omit<Parameters<typeof PasswordField>[0], "autoComplete" | "hint"> & { about?: string[] }) {
  const s = passwordStrength(field.value, about);
  const score = field.value ? s.score : -1;
  return (
    <div>
      <PasswordField {...field} autoComplete="new-password" hint={field.value ? `${s.label} · ${s.tip}` : s.tip} />
      {/* oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a segmented bar; <meter> can't be styled this way across browsers */}
      <div role="meter" aria-label="Password strength" aria-valuemin={0} aria-valuemax={4} aria-valuenow={Math.max(0, score)} aria-valuetext={s.label || undefined} className="mt-2 flex gap-1">
        {[0, 1, 2, 3].map((i) => (
          <span key={i} className="h-1 flex-1 overflow-hidden rounded-full bg-surface-3">
            <span
              className={cn(
                "block h-full w-full origin-left rounded-full transition-[scale,background-color] duration-[calc(320ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.36,0.64,1)]",
                meterTone[Math.max(0, score)],
                score >= i && score > 0 ? "scale-x-100" : i === 0 && score === 0 ? "scale-x-50" : "scale-x-0",
              )}
            />
          </span>
        ))}
      </div>
    </div>
  );
}

/** What went wrong, in words: the problem's title and its detail. */
export function problemOf(e: unknown): { title: string; detail?: string; hint?: FixHint } {
  if (e instanceof ApiError) return { title: e.message, detail: e.detail, ...(e.hint ? { hint: e.hint } : {}) };
  if (e instanceof TypeError) return { title: "Can't reach the Kild server", detail: "Check that it is running and that this address is right." };
  return { title: e instanceof Error ? e.message : String(e) };
}

/** An error banner that springs in and shakes on each new failure. */
export function FormError({ error, attempt }: { error: { title: string; detail?: string; hint?: FixHint } | null; attempt: number }) {
  const spring = useSpring("bouncy");
  return (
    <AnimatePresence initial={false}>
      {error && (
        <motion.div
          initial={{ opacity: 0, height: 0 }}
          animate={{ opacity: 1, height: "auto" }}
          exit={{ opacity: 0, height: 0 }}
          transition={spring}
          className="overflow-hidden"
        >
          <div key={attempt} role="alert" className="k-shake mb-4 flex gap-2.5 rounded-md bg-danger/10 px-3 py-2.5 text-[13px] shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-danger)_30%,transparent)]">
            <TriangleAlert size={15} className="mt-0.5 shrink-0 text-danger" />
            <div className="min-w-0">
              <div className="text-fg">{error.title}</div>
              {error.detail && <div className="mt-0.5 text-xs text-fg-muted">{error.detail}</div>}
            </div>
          </div>
          {error.hint && <FixCard hint={error.hint} className="mb-4 -mt-2" />}
        </motion.div>
      )}
    </AnimatePresence>
  );
}

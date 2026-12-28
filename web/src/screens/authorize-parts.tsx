// Shared by the public "authorize this" pages (/cli/authorize, /ssh/authorize):
// the spring height and state swap of the card, its skeleton, notices, the
// inline sign-in (password or SSO, which comes back to the same URL), who is
// signed in, and the success check.
import { useQueryClient } from "@tanstack/react-query";
import { ArrowRight, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type MouseEvent, type ReactNode } from "react";
import { api } from "@/api/api";
import { qk } from "@/api/queries";
import type { Session } from "@/api/types";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { focusOnMount } from "@/panel/ops";
import { FormError, PasswordField, problemOf as formProblem } from "@/screens/fields";
import { MainButton } from "@/peers/signin/MainButton";
import { SignInNotice, SsoButtons } from "@/team/SsoButtons";
import { Button } from "@/ui/button";
import { Field, Input } from "@/ui/input";
import { Skeleton } from "@/ui/skeleton";

/** Animates the card's height with a spring as its content changes, so states never jump. */
export function AutoHeight({ children }: { children: ReactNode }) {
  const inner = useRef<HTMLDivElement>(null);
  const [h, setH] = useState<number | "auto">("auto");
  const spring = useSpring("snappy");
  useEffect(() => {
    const el = inner.current;
    if (!el) return;
    const ro = new ResizeObserver(() => setH(el.offsetHeight));
    ro.observe(el);
    return () => ro.disconnect();
  }, []);
  return (
    // The 4px bleed keeps focus rings inside the clip.
    <motion.div initial={false} animate={{ height: h }} transition={spring} className="-m-1 overflow-hidden">
      <div ref={inner} className="p-1">
        {children}
      </div>
    </motion.div>
  );
}

/** Cross-fades one state into the next; the old one leaves the flow at once so AutoHeight sees the new height. */
export function Swap({ k, children }: { k: string; children: ReactNode }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <AnimatePresence mode="popLayout" initial={false}>
      <motion.div
        key={k}
        initial={{ opacity: 0, scale: reduce ? 1 : 0.97, filter: reduce ? "none" : "blur(2px)" }}
        animate={{ opacity: 1, scale: 1, filter: "blur(0px)" }}
        exit={{ opacity: 0, scale: reduce ? 1 : 0.98, transition: { duration: 0.12 } }}
        transition={spring}
      >
        {children}
      </motion.div>
    </AnimatePresence>
  );
}

export function Loading() {
  return (
    <div className="flex flex-col gap-3 py-1" aria-busy>
      <div className="flex items-center gap-3">
        <Skeleton className="size-9 rounded-md" />
        <span className="flex flex-1 flex-col gap-1.5">
          <Skeleton className="h-4 w-56" />
          <Skeleton className="h-3.5 w-40" />
        </span>
      </div>
      <Skeleton className="mt-2 h-16 w-full rounded-lg" />
      <Skeleton className="h-4 w-full" />
      <Skeleton className="h-4 w-3/4" />
      <Skeleton className="mt-3 h-9 w-full" />
    </div>
  );
}

/** Text with `backticked` commands shown as copyable code. */
export function Rich({ text }: { text: string }) {
  return (
    <>
      {text.split(/(`[^`]+`)/).map((p, i) =>
        p.startsWith("`") ? (
          <code key={i} className="rounded-[4px] bg-surface-3 px-1 font-mono text-[11.5px] text-fg select-all">
            {p.slice(1, -1)}
          </code>
        ) : (
          p
        ),
      )}
    </>
  );
}

export function Notice({ icon: Icon, tone = "muted", title, body, action }: { icon: LucideIcon; tone?: "muted" | "warn" | "danger"; title: string; body: string; action?: ReactNode }) {
  return (
    <div className="flex flex-col items-center gap-2 py-2 text-center">
      <span className={cn("mb-1 grid size-10 place-items-center rounded-md bg-surface-2 shadow-pop", tone === "warn" ? "text-warning" : tone === "danger" ? "text-crashed" : "text-fg-muted")}>
        <Icon size={18} strokeWidth={1.75} />
      </span>
      <h2 className="text-base font-medium text-pretty text-fg">{title}</h2>
      <p className="text-[13px] text-pretty text-fg-muted">
        <Rich text={body} />
      </p>
      {action && <div className="mt-2">{action}</div>}
    </div>
  );
}

export function SignedInAs({ me }: { me: Session }) {
  const qc = useQueryClient();
  const signOut = async () => {
    await api.signOut().catch(() => {});
    qc.setQueryData(qk.session, null);
  };
  return (
    <span>
      Signed in as <span className="text-fg-muted">{me.user.email}</span> ·{" "}
      <button type="button" onClick={() => void signOut()} className="text-fg-muted underline-offset-2 hover:text-fg hover:underline">
        Not you? Sign out
      </button>
    </span>
  );
}

/** Email and password (or SSO, which returns to `redirect`), under a header that says what signing in leads to. */
export function InlineSignIn({ id, icon: Icon, title, subtitle, redirect, above }: { id: string; icon: LucideIcon; title: string; subtitle: ReactNode; redirect: string; above?: ReactNode }) {
  const qc = useQueryClient();
  const [email, setEmail] = useState("");
  const [password, setPassword] = useState("");
  const [error, setError] = useState<{ title: string; detail?: string } | null>(null);
  const [attempt, setAttempt] = useState(0);
  const fail = (e: { title: string; detail?: string }) => {
    setError(e);
    setAttempt((n) => n + 1);
  };
  const submit = async (e: MouseEvent) => {
    e.preventDefault();
    if (!email.trim() || !password) return fail({ title: !email.trim() ? "Enter your email" : "Enter your password" });
    try {
      qc.setQueryData(qk.session, await api.signIn(email.trim(), password));
    } catch (err) {
      fail(formProblem(err));
    }
  };
  return (
    <form className="flex flex-col" noValidate>
      <div className="mb-4 flex items-start gap-3">
        <span className="grid size-9 shrink-0 place-items-center rounded-md bg-surface-3 text-fg">
          <Icon size={16} strokeWidth={1.9} />
        </span>
        <div className="min-w-0">
          <h2 className="text-base font-medium text-pretty text-fg">{title}</h2>
          <p className="mt-0.5 text-[13px] text-pretty text-fg-muted">{subtitle}</p>
        </div>
      </div>
      {above}
      <SignInNotice />
      <FormError error={error} attempt={attempt} />
      <Field label="Email" htmlFor={`${id}-email`}>
        <Input ref={focusOnMount} id={`${id}-email`} type="email" inputMode="email" autoComplete="username" spellCheck={false} className="h-9" value={email} onChange={(e) => setEmail(e.target.value)} />
      </Field>
      <PasswordField id={`${id}-password`} label="Password" autoComplete="current-password" value={password} onChange={setPassword} />
      <Button type="submit" variant="primary" size="lg" iconRight={ArrowRight} className="mt-1 w-full" onClick={submit}>
        Sign in
      </Button>
      <MainButton next={redirect} below />
      <SsoButtons redirect={redirect} className="mt-2" />
    </form>
  );
}

/** A green disc that springs in, then its check draws. */
export function CheckBurst() {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  return (
    <motion.span
      initial={{ scale: reduce ? 1 : 0.5, opacity: 0 }}
      animate={{ scale: 1, opacity: 1 }}
      transition={spring}
      className="mb-1 grid size-10 place-items-center rounded-full bg-live text-bg shadow-pop"
      aria-hidden
    >
      <svg viewBox="0 0 16 16" width="20" height="20" fill="none" stroke="currentColor" strokeWidth="2.4" strokeLinecap="round" strokeLinejoin="round">
        <motion.path d="M3.5 8.5l3 3 6-7" initial={{ pathLength: reduce ? 1 : 0 }} animate={{ pathLength: 1 }} transition={{ duration: 0.3, delay: 0.12, ease: [0.23, 1, 0.32, 1] }} />
      </svg>
    </motion.span>
  );
}

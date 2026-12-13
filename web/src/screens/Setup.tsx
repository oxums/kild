// First run (docs/11-platform-core.md "First admin"): the one-time setup token
// from the installer's link, then the owner account, then the recovery key
// (docs/11-platform-core.md "Secrets at rest": the wizard requires saving a
// copy), then a short welcome. Delight is allowed here: it is seen once.
//
// The recovery step can't be skipped: Continue stays disabled until "I saved
// it" is ticked, and the app routes here on every load while the session says
// recoveryKeyPending (the owner reloaded mid-step).
//
// After the key: Your host → Reachability → Storage & database → Summary →
// First project (SetupSteps.tsx). Those steps are skippable and resume after a
// reload from sessionStorage (setup-wizard.ts).
//
// The token is checked as you type, once you pause for ui.setup.token_check_delay
// (debounced inline validation: Wroblewski, "Inline Validation in Web Forms",
// A List Apart 2009). The verdict sits in a fixed slot inside the field and the
// message line is reserved, so nothing moves. A server without the check
// endpoint just shows no verdict; the token is still verified on submit.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { ArrowLeft, ArrowRight, Check, KeyRound, LayoutDashboard, Server, ShieldCheck, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useCallback, useEffect, useRef, useState, type MouseEvent } from "react";
import { api, ApiError } from "@/api/api";
import { qk, sessionQuery } from "@/api/queries";
import type { Session } from "@/api/types";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { focusOnMount } from "@/panel/ops";
import { getSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { Field, Input } from "@/ui/input";
import { Skeleton } from "@/ui/skeleton";
import { Spinner } from "@/ui/spinners";
import { toast } from "@/ui/toast";
import { AuthCard, AuthLayout } from "./AuthLayout";
import { FormError, PasswordField, problemOf } from "./fields";
import { MIN_PASSWORD, passwordStrength } from "./password";
import { RecoveryCode, SavedCheck } from "./recovery-key";
import { FirstStep, HostStep, ReachStep, StorageStep, SummaryStep, type StepProps } from "./SetupSteps";
import { clearWizard, initialWizard, loadWizard, POST_STEPS, saveWizard, type PostStep, type WizardState } from "./setup-wizard";

type Step = "token" | "owner" | "recovery" | PostStep;
const STEPS: { id: Step; label: string }[] = [
  { id: "token", label: "Setup token" },
  { id: "owner", label: "Owner account" },
  { id: "recovery", label: "Recovery key" },
  { id: "host", label: "Your host" },
  { id: "reach", label: "Reachability" },
  { id: "storage", label: "Storage & database" },
  { id: "summary", label: "Summary" },
  { id: "first", label: "First project" },
];
const isPost = (s: Step): s is PostStep => (POST_STEPS as readonly string[]).includes(s);

export function SetupScreen({ token: initialToken }: { token?: string }) {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const status = useQuery({ queryKey: ["setup-status"], queryFn: () => api.setupStatus() });
  const sessionQ = useQuery(sessionQuery);
  const session = sessionQ.data;
  const [wiz, setWizState] = useState<WizardState>(() => loadWizard() ?? initialWizard());
  const setWiz = useCallback((f: (w: WizardState) => WizardState) => setWizState(f), []);
  const [step, setStep] = useState<Step>(session?.recoveryKeyPending ? "recovery" : loadWizard()?.step ?? (initialToken ? "owner" : "token"));
  const [dir, setDir] = useState(1);
  const [token, setToken] = useState(initialToken ?? "");
  const [name, setName] = useState("");
  const [email, setEmail] = useState("");
  const [password, setPassword] = useState("");
  const [error, setError] = useState<{ title: string; detail?: string } | null>(null);
  const [attempt, setAttempt] = useState(0);
  const [welcome, setWelcome] = useState<string | null>(null);
  const spring = useSpring("gentle");
  const reduce = useReduce();
  const strength = passwordStrength(password, [name, email.split("@")[0] ?? ""]);
  const check = useTokenCheck(token.trim());
  // A link with a stale token: back to the token step before the user fills in the account.
  const [bounced, setBounced] = useState(false);
  if (step === "owner" && check.verdict === "invalid" && !bounced) {
    setBounced(true);
    setStep("token");
    setDir(-1);
  }

  // Signed in with the key still unsaved (a reload, or a sign-in mid-setup): straight to that step.
  if (session?.recoveryKeyPending && step !== "recovery") {
    setStep("recovery");
    setDir(1);
  }
  // A remembered post-key step but nobody signed in (the session ended): start over.
  if (session === null && isPost(step)) {
    clearWizard();
    setStep(initialToken ? "owner" : "token");
  }

  // The steps after the key survive a reload (this tab only).
  useEffect(() => {
    if (isPost(step)) saveWizard({ ...wiz, step });
  }, [step, wiz]);

  const go = (s: Step) => {
    setDir(STEPS.findIndex((x) => x.id === s) >= STEPS.findIndex((x) => x.id === step) ? 1 : -1);
    setError(null);
    setStep(s);
  };
  const fail = (title: string, detail?: string) => {
    setError({ title, detail });
    setAttempt((n) => n + 1);
  };

  const next = (e: MouseEvent) => {
    e.preventDefault();
    if (!token.trim()) return fail("Paste the setup token", "It is in the link `kild serve` printed the first time it started.");
    if (check.verdict === "invalid") return fail("That setup token isn't valid", "Copy it again from the link the server printed. It works once.");
    go("owner");
  };

  const create = async (e: MouseEvent) => {
    e.preventDefault();
    if (!name.trim()) return fail("Enter your name");
    if (!/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(email.trim())) return fail("Enter a valid email", "You sign in with it.");
    // Only length is enforced (the server's auth.password.min_length); strength is advice, shown as a hint.
    if (password.length < MIN_PASSWORD) return fail(`Use at least ${MIN_PASSWORD} characters`, strength.tip);
    try {
      const created = await api.setup({ token: token.trim(), name: name.trim(), email: email.trim(), password });
      qc.setQueryData(qk.session, created);
      void qc.invalidateQueries({ queryKey: ["setup-status"] });
      go(created.recoveryKeyPending ? "recovery" : "host");
    } catch (err) {
      const p = problemOf(err);
      if (err instanceof ApiError && err.status === 403) {
        go("token");
        setError(p);
        setAttempt((n) => n + 1);
      } else fail(p.title, p.detail);
    }
  };

  /** Leaves the wizard: the dashboard (with the one-time welcome) or the new-project screen. */
  const finish = (to: "/" | "/new", skipped = false) => {
    clearWizard();
    if (skipped) toast({ title: "Setup can wait", description: "Run the same checks any time on the doctor page: ⌘K › Open doctor." });
    const s = qc.getQueryData<Session>(qk.session) ?? session;
    if (to === "/" && s && getSetting("ui.auth.welcome")) setWelcome(s.user.name.trim().split(/\s+/)[0] ?? "");
    else void navigate({ to });
  };

  // Until the session is known, which step this is isn't (a reload mid-recovery must not flash another step).
  if (sessionQ.isPending) return <AuthLayout>{null}</AuthLayout>;

  if (welcome !== null) return <Welcome name={welcome} onDone={() => void navigate({ to: "/" })} />;

  if (status.data?.setupComplete && (step === "token" || step === "owner") && session)
    return (
      <AuthLayout>
        <AuthCard className="text-center">
          <h2 className="mb-1 text-base font-medium">This instance is already set up</h2>
          <p className="mb-5 text-[13px] text-fg-muted">You're signed in. Open the dashboard, or walk through the host, reachability and storage steps again.</p>
          <div className="flex flex-col gap-2">
            <Button variant="primary" size="lg" className="w-full" icon={LayoutDashboard} onClick={() => navigate({ to: "/" })}>
              Open the dashboard
            </Button>
            <Button variant="secondary" size="lg" className="w-full" icon={Server} onClick={() => go("host")}>
              Check this host
            </Button>
          </div>
        </AuthCard>
      </AuthLayout>
    );

  if (status.data?.setupComplete && (step === "token" || step === "owner"))
    return (
      <AuthLayout>
        <AuthCard className="text-center">
          <h2 className="mb-1 text-base font-medium">This instance is already set up</h2>
          <p className="mb-5 text-[13px] text-fg-muted">The setup link works once. Sign in with the owner account, or ask its owner for an invite.</p>
          <Button variant="primary" size="lg" className="w-full" iconRight={ArrowRight} onClick={() => navigate({ to: "/signin" })}>
            Go to sign in
          </Button>
        </AuthCard>
      </AuthLayout>
    );

  const variants = {
    enter: (d: number) => ({ opacity: 0, x: reduce ? 0 : d * 24 }),
    center: { opacity: 1, x: 0 },
    exit: (d: number) => ({ opacity: 0, x: reduce ? 0 : d * -24 }),
  };

  return (
    <AuthLayout wide footer="Kild keeps everything on this machine. Nothing is sent anywhere.">
      <AuthCard className="overflow-hidden">
        <StepDots step={step} onJump={(s) => go(s)} />
        <FormError error={error} attempt={attempt} />
        <AnimatePresence mode="popLayout" initial={false} custom={dir}>
          <motion.form
            key={step}
            custom={dir}
            variants={variants}
            initial="enter"
            animate="center"
            exit="exit"
            transition={spring}
            noValidate
            className="flex flex-col"
          >
            {step === "token" ? (
              <>
                <h2 className="mb-1 text-base font-medium">Set up Kild</h2>
                <p className="mb-5 text-[13px] text-fg-muted">
                  Paste the one-time token from the link the installer printed. Whoever uses it becomes the owner.
                </p>
                <Field
                  label="Setup token"
                  htmlFor="setup-token"
                  hint={
                    check.verdict === "valid" ? (
                      <span className="text-live">Token accepted. Continue to create your account.</span>
                    ) : check.retryAt ? (
                      <RetryHint key={check.retryAt} at={check.retryAt} onDone={check.retry} />
                    ) : (
                      "Opening the printed link fills this in for you."
                    )
                  }
                  error={check.verdict === "invalid" ? "This token isn't valid. It works once; copy it again from the server's output." : undefined}
                >
                  <div className="relative">
                    <KeyRound size={14} className="pointer-events-none absolute top-1/2 left-2.5 -translate-y-1/2 text-fg-subtle" />
                    <Input
                      ref={focusOnMount}
                      id="setup-token"
                      mono
                      autoComplete="one-time-code"
                      spellCheck={false}
                      className="h-9 pr-9 pl-8"
                      aria-invalid={check.verdict === "invalid"}
                      value={token}
                      onChange={(e) => setToken(e.target.value)}
                    />
                    <TokenVerdict verdict={check.verdict} />
                  </div>
                </Field>
                <Button type="submit" variant="primary" size="lg" iconRight={ArrowRight} className="mt-1 w-full" onClick={next}>
                  Continue
                </Button>
              </>
            ) : step === "recovery" ? (
              <RecoveryStep onDone={async () => go("host")} onError={(t, d) => fail(t, d)} />
            ) : isPost(step) ? (
              <PostStepView step={step} props={{ wiz, setWiz, go, finish, onError: fail }} />
            ) : (
              <>
                <h2 className="mb-1 text-base font-medium">Create the owner account</h2>
                <p className="mb-5 text-[13px] text-fg-muted">You can invite everyone else later.</p>
                <Field label="Name" htmlFor="setup-name">
                  <Input ref={focusOnMount} id="setup-name" autoComplete="name" className="h-9" value={name} onChange={(e) => setName(e.target.value)} />
                </Field>
                <Field label="Email" htmlFor="setup-email">
                  <Input
                    id="setup-email"
                    type="email"
                    inputMode="email"
                    autoComplete="username"
                    spellCheck={false}
                    className="h-9"
                    value={email}
                    onChange={(e) => setEmail(e.target.value)}
                  />
                </Field>
                <PasswordField
                  id="setup-password"
                  label="Password"
                  autoComplete="new-password"
                  value={password}
                  onChange={setPassword}
                  hint={password ? `${strength.label} · ${strength.tip}` : strength.tip}
                />
                <Meter score={password ? strength.score : -1} />
                <div className="mt-4 flex gap-2">
                  <Button variant="ghost" size="lg" icon={ArrowLeft} onClick={() => go("token")}>
                    Back
                  </Button>
                  <Button type="submit" variant="primary" size="lg" iconRight={ArrowRight} className="flex-1" onClick={create}>
                    Create account
                  </Button>
                </div>
              </>
            )}
          </motion.form>
        </AnimatePresence>
      </AuthCard>
    </AuthLayout>
  );
}

function PostStepView({ step, props }: { step: PostStep; props: StepProps }) {
  switch (step) {
    case "host":
      return <HostStep {...props} />;
    case "reach":
      return <ReachStep {...props} />;
    case "storage":
      return <StorageStep {...props} />;
    case "summary":
      return <SummaryStep {...props} />;
    case "first":
      return <FirstStep {...props} />;
  }
}

/**
 * Where you are: one dot per step (done ones turn into checks) and the current
 * step's name in a fixed slot on the right, so eight steps fit and nothing moves.
 * Done steps after the recovery key are buttons: jump back without losing input.
 */
function StepDots({ step, onJump }: { step: Step; onJump(s: Step): void }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const at = STEPS.findIndex((x) => x.id === step);
  return (
    <div className="mb-4 flex items-center gap-3 text-2xs text-fg-subtle">
      <ol className="flex items-center gap-1" aria-label={`Step ${at + 1} of ${STEPS.length}`}>
        {STEPS.map((s, i) => {
          const past = i < at;
          const jump = past && isPost(s.id) && isPost(step);
          const dot = (
            <span
              className={cn(
                "grid size-4 place-items-center rounded-full font-mono text-[9px] transition-[background-color,color,scale] duration-200 ease-out",
                step === s.id ? "bg-fg text-bg" : past ? "bg-live/20 text-live" : "bg-surface-3",
                jump && "group-hover/dot:scale-110 group-active/dot:scale-95",
              )}
            >
              {past ? <Check size={9} strokeWidth={3.5} aria-hidden /> : i + 1}
            </span>
          );
          return (
            <li key={s.id} className="flex items-center gap-1" aria-current={step === s.id ? "step" : undefined}>
              {i > 0 && <span className={cn("h-px w-2.5 transition-colors duration-200", past || step === s.id ? "bg-live/40" : "bg-line-strong")} />}
              {jump ? (
                <button type="button" title={s.label} aria-label={`Back to ${s.label}`} onClick={() => onJump(s.id)} className="group/dot k-ring cursor-default rounded-full">
                  {dot}
                </button>
              ) : (
                <span title={s.label} aria-label={`${s.label}${past ? ", done" : ""}`}>
                  {dot}
                </span>
              )}
            </li>
          );
        })}
      </ol>
      <span className="relative ml-auto grid h-4 min-w-0 flex-1 justify-items-end overflow-hidden">
        <AnimatePresence initial={false} mode="popLayout">
          <motion.span
            key={step}
            initial={{ opacity: 0, y: reduce ? 0 : 8, filter: reduce ? "none" : "blur(2px)" }}
            animate={{ opacity: 1, y: 0, filter: "blur(0px)" }}
            exit={{ opacity: 0, y: reduce ? 0 : -8, filter: reduce ? "none" : "blur(2px)" }}
            transition={spring}
            className="truncate text-fg"
          >
            {STEPS[at]?.label}
          </motion.span>
        </AnimatePresence>
      </span>
    </div>
  );
}

/** The master key's recovery copy: shown once here, confirmed saved before anything else opens. */
function RecoveryStep({ onDone, onError }: { onDone(): Promise<void>; onError(title: string, detail?: string): void }) {
  const qc = useQueryClient();
  const [saved, setSaved] = useState(false);
  const rows = Math.ceil(13 / getSetting("ui.security.code_columns"));
  // Never cached past this screen: the key is the most sensitive thing Kild has.
  const key = useQuery({ queryKey: ["setup-recovery-key"], queryFn: () => api.setupRecoveryKey(), staleTime: Infinity, gcTime: 0, retry: 1 });
  const alreadySaved = key.error instanceof ApiError && key.error.code === "recovery_key_saved";

  const done = async () => {
    qc.setQueryData<Session | null>(qk.session, (s) => (s ? { ...s, recoveryKeyPending: false } : s));
    qc.removeQueries({ queryKey: ["setup-recovery-key"] });
    await onDone();
  };
  const confirmSaved = async (e: MouseEvent) => {
    e.preventDefault();
    try {
      await api.confirmRecoveryKeySaved();
      await done();
    } catch (err) {
      const p = problemOf(err);
      onError(p.title, p.detail);
    }
  };

  return (
    <>
      <h2 className="mb-1 flex items-center gap-2 text-base font-medium">
        <ShieldCheck size={16} className="text-live" aria-hidden />
        Save your recovery key
      </h2>
      <p className="mb-4 text-[13px] text-pretty text-fg-muted">
        This key decrypts every secret Kild stores. If the key file on this server is lost and you don't have this copy, every secret is gone for good: nobody can recover it.
      </p>
      {key.data ? (
        <RecoveryCode rk={key.data} />
      ) : alreadySaved ? (
        <p className="rounded-lg bg-canvas/70 px-4 py-6 text-center text-[13px] text-fg-muted shadow-[inset_0_0_0_1px_var(--color-line)]">
          It's already saved. You can download it again later from Settings › Security.
        </p>
      ) : key.error ? (
        <div className="flex flex-col items-center gap-2 rounded-lg bg-canvas/70 px-4 py-5 text-center text-[13px] shadow-[inset_0_0_0_1px_var(--color-line)]">
          <span className="text-fg-muted">{problemOf(key.error).title}</span>
          <Button size="sm" onClick={() => key.refetch()}>
            Try again
          </Button>
        </div>
      ) : (
        // The code's footprint, so nothing moves when it arrives.
        <div aria-busy className="flex flex-col gap-2.5">
          <div style={{ height: rows * 24 + (rows - 1) * 6 + 28 }}>
            <Skeleton className="h-full rounded-lg" />
          </div>
          <div className="h-8" />
          <div className="h-4" />
        </div>
      )}
      <div className="mt-4">
        <SavedCheck checked={saved || alreadySaved} onChange={setSaved} />
      </div>
      <Button type="submit" variant="primary" size="lg" iconRight={ArrowRight} className="mt-3 w-full" disabled={!saved && !alreadySaved} onClick={
          alreadySaved
            ? (e) => {
                e.preventDefault();
                return done();
              }
            : confirmSaved
        }
      >
        Continue
      </Button>
    </>
  );
}

type Verdict = "idle" | "checking" | "valid" | "invalid";

/**
 * Checks the token once typing pauses. Unknown (no endpoint, offline) stays idle.
 * Rate limited (429): idle too, with `retryAt` for a calm countdown; it checks again by itself then.
 */
function useTokenCheck(token: string): { verdict: Verdict; retryAt?: number; retry(): void } {
  const [settled, setSettled] = useState(token);
  useEffect(() => {
    const t = setTimeout(() => setSettled(token), getSetting("ui.setup.token_check_delay"));
    return () => clearTimeout(t);
  }, [token]);
  const q = useQuery({
    queryKey: ["setup-token", settled],
    queryFn: () => api.checkSetupToken(settled),
    enabled: settled !== "",
    retry: false,
    staleTime: Infinity, // a verdict doesn't change while the screen is open
  });
  const retry = () => void q.refetch();
  if (!token) return { verdict: "idle", retry };
  if (settled !== token || q.isFetching) return { verdict: "checking", retry };
  if (q.data === true) return { verdict: "valid", retry };
  if (q.data === false) return { verdict: "invalid", retry };
  if (q.error instanceof ApiError && q.error.status === 429) return { verdict: "idle", retryAt: q.errorUpdatedAt + (q.error.retryAfter ?? 30) * 1000, retry };
  return { verdict: "idle", retry };
}

/** "Too many checks… in 0:42", counting down, then checks again. Calm on purpose: nothing is wrong with the token. */
function RetryHint({ at, onDone }: { at: number; onDone(): void }) {
  const [now, setNow] = useState(Date.now);
  const left = Math.max(0, Math.ceil((at - now) / 1000));
  const fired = useRef(false);
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(t);
  }, []);
  useEffect(() => {
    if (left > 0 || fired.current) return;
    fired.current = true;
    onDone();
  }, [left, onDone]);
  return (
    <span className="text-fg-muted">
      Many checks from this address. Checking again in <span className="font-mono tabular">{Math.floor(left / 60)}:{String(left % 60).padStart(2, "0")}</span>, or just continue.
    </span>
  );
}

/** The verdict's fixed slot inside the field: spinner (only after ui.feedback.spinner_delay), check or cross. */
function TokenVerdict({ verdict }: { verdict: Verdict }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const show = { opacity: 1, scale: 1, filter: "blur(0px)" };
  const hide = { opacity: 0, scale: reduce ? 1 : 0.5, filter: reduce ? "none" : "blur(2px)" };
  return (
    <span aria-live="polite" className="pointer-events-none absolute top-1/2 right-2.5 grid size-4 -translate-y-1/2 place-items-center">
      <AnimatePresence initial={false} mode="popLayout">
        {verdict !== "idle" && (
          <motion.span
            key={verdict}
            initial={hide}
            animate={{ ...show, transition: { ...spring, delay: verdict === "checking" ? getSetting("ui.feedback.spinner_delay") / 1000 : 0 } }}
            exit={{ ...hide, transition: { duration: 0.12 } }}
            className={cn("grid place-items-center", verdict === "valid" ? "text-live" : verdict === "invalid" ? "text-danger" : "text-fg-subtle")}
          >
            {verdict === "checking" ? (
              <Spinner kind="fill" size={13} />
            ) : verdict === "valid" ? (
              <Check size={14} strokeWidth={2.5} aria-label="Token is valid" />
            ) : (
              <X size={14} strokeWidth={2.5} aria-label="Token is not valid" />
            )}
          </motion.span>
        )}
      </AnimatePresence>
    </span>
  );
}

const meterTone = ["bg-danger", "bg-danger", "bg-warning", "bg-live", "bg-live"];

/** Four segments that fill with the score (ARIA meter). */
function Meter({ score }: { score: number }) {
  return (
    // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a segmented bar; <meter> can't be styled this way across browsers
    <div role="meter" aria-label="Password strength" aria-valuemin={0} aria-valuemax={4} aria-valuenow={Math.max(0, score)} className="mt-2 flex gap-1">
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
  );
}

/** The first-time-only welcome: the wordmark settles, dots ripple out, then the dashboard opens. */
function Welcome({ name, onDone }: { name: string; onDone(): void }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  useEffect(() => {
    const t = setTimeout(onDone, getSetting("ui.auth.welcome_duration"));
    return () => clearTimeout(t);
  }, [onDone]);
  const dots = Array.from({ length: 18 }, (_, i) => i);
  return (
    <AuthLayout>
      <button type="button" onClick={onDone} className="relative grid place-items-center outline-none" aria-label="Open the dashboard">
        {!reduce &&
          dots.map((i) => {
            const a = (i / dots.length) * Math.PI * 2;
            return (
              <motion.span
                key={i}
                aria-hidden
                className="absolute size-1.5 rounded-full"
                style={{ background: ["var(--color-net-in)", "var(--color-net-out)", "var(--color-ram)", "var(--color-cpu)"][i % 4] }}
                initial={{ x: 0, y: 0, opacity: 0, scale: 0.4 }}
                animate={{ x: Math.cos(a) * 140, y: Math.sin(a) * 90, opacity: [0, 1, 0], scale: 1 }}
                transition={{ duration: 1.4, ease: [0.23, 1, 0.32, 1], delay: 0.15 + (i % 3) * 0.04 }}
              />
            );
          })}
        <motion.div
          initial={{ opacity: 0, scale: 0.92, filter: "blur(6px)" }}
          animate={{ opacity: 1, scale: 1, filter: "blur(0px)" }}
          transition={spring}
          className="flex flex-col items-center gap-2"
        >
          <span className="font-display text-3xl font-semibold">Welcome{name ? `, ${name}` : ""}</span>
          <span className="text-[13px] text-fg-muted">Your instance is ready. Let's ship something.</span>
        </motion.div>
      </button>
    </AuthLayout>
  );
}

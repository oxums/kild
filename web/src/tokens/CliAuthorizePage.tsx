// /cli/authorize?code=WDJB-MJHT: the browser half of `kild link` (RFC 8628
// device grant). Public route: without a code it asks for one, signed out it
// signs in inline (password or SSO, which returns here with the code), then
// shows who is asking (client, machine, address and whether it is your
// network, when it asked) next to the code in large type to compare with the
// terminal, what the token may do and for how long (both can only be
// narrowed), and Approve / Deny with equal weight. After approving it polls
// every ui.tokens.cli_poll until the CLI picked the token up.
//
// Anti-phishing (RFC 8628 5.4, the cross-device BCP 6.1.14): the code must be
// compared, the request's address, network and time are shown, a different
// network is called out, and the page says to approve only a `kild link` you
// just ran yourself.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate } from "@tanstack/react-router";
import { ArrowRight, Ban, Clock, KeyRound, ShieldAlert, ShieldCheck, ShieldOff, SquareTerminal, TriangleAlert, WifiOff } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type ChangeEvent, type FormEvent, type MouseEvent, type ReactNode } from "react";
import { api, ApiError } from "@/api/api";
import { qk, sessionQuery } from "@/api/queries";
import type { Session } from "@/api/types";
import { cliAuthorizeRoute } from "@/app/router";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { focusOnMount } from "@/panel/ops";
import { AuthCard, AuthLayout } from "@/screens/AuthLayout";
import { FormError, PasswordField, problemOf as formProblem } from "@/screens/fields";
import { useSetting } from "@/settings/store";
import { SignInNotice, SsoButtons } from "@/team/SsoButtons";
import { Button } from "@/ui/button";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerFill } from "@/ui/spinners";
import { Tip } from "@/ui/tooltip";
import { tokensApi } from "./api";
import { choiceOf, cleanCode, codeFromParam, codeProblem, CODE_LENGTH, formatCode, lifetimeChoices, networkHint, osLabel, SCOPE_CHOICES, scopeChoices, type ScopeChoice } from "./device";
import { ago, countdown, fullDate, humanDuration, parsePresets } from "./logic";
import { OsIcon, ProblemCard, problemOf } from "./parts";
import { tk } from "./queries";
import type { DeviceRequest } from "./types";

export function CliAuthorizePage() {
  const search = cliAuthorizeRoute.useSearch();
  const code = codeFromParam(search.code);
  const session = useQuery({ ...sessionQuery, retry: false });
  const me = session.data ?? null;

  let view: { key: string; node: ReactNode };
  if (!code) view = { key: "entry", node: <CodeEntry initial={search.code} /> };
  else if (session.isPending) view = { key: "loading", node: <Loading /> };
  else if (!me) view = { key: "signin", node: <SignIn code={code} /> };
  else view = { key: "device", node: <DeviceStep code={code} /> };

  return (
    <AuthLayout wide footer={me ? <SignedInAs me={me} /> : <a href="/signin" className="text-fg-muted underline-offset-2 hover:text-fg hover:underline">Go to sign in</a>}>
      <AuthCard>
        <AutoHeight>
          <Swap k={view.key}>{view.node}</Swap>
        </AutoHeight>
      </AuthCard>
    </AuthLayout>
  );
}

// ---------------------------------------------------------------- motion

/** Animates the card's height with a spring as its content changes, so states never jump. */
function AutoHeight({ children }: { children: ReactNode }) {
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
function Swap({ k, children }: { k: string; children: ReactNode }) {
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

/** Now, every `ms` while `on`: the code's own countdown. */
function useTick(ms: number, on: boolean) {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!on) return;
    const t = setInterval(() => setNow(Date.now()), ms);
    return () => clearInterval(t);
  }, [ms, on]);
  return now;
}

// ---------------------------------------------------------------- small pieces

function Loading() {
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
function Rich({ text }: { text: string }) {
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

function Notice({ icon: Icon, tone = "muted", title, body, action }: { icon: typeof Clock; tone?: "muted" | "warn" | "danger"; title: string; body: string; action?: ReactNode }) {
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

function SignedInAs({ me }: { me: Session }) {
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

/** Back to the code field (a mistyped code, or a fresh `kild link`). */
function useEnterAnother() {
  const navigate = useNavigate({ from: cliAuthorizeRoute.fullPath });
  return () => void navigate({ search: {}, replace: true });
}

// ---------------------------------------------------------------- code entry

function CodeEntry({ initial }: { initial?: string }) {
  const navigate = useNavigate({ from: cliAuthorizeRoute.fullPath });
  // The field only ever holds valid letters; what was dropped from the last edit is explained under it until the next one.
  const [raw, setRaw] = useState(() => (initial ? formatCode(cleanCode(initial).letters) : ""));
  const [bad, setBad] = useState(() => (initial ? cleanCode(initial).rejected : ""));
  const [tried, setTried] = useState(!!initial);
  const letters = cleanCode(raw).letters;
  const error = bad ? codeProblem(bad) : tried ? codeProblem(raw) : null;
  const onChange = (e: ChangeEvent<HTMLInputElement>) => {
    const c = cleanCode(e.target.value);
    setRaw(formatCode(c.letters));
    setBad(c.rejected);
  };
  const submit = (e: FormEvent) => {
    e.preventDefault();
    setTried(true);
    setBad("");
    if (letters.length < CODE_LENGTH) return;
    void navigate({ search: { code: formatCode(letters) }, replace: true });
  };
  return (
    <form className="flex flex-col" noValidate onSubmit={submit}>
      <div className="mb-5 flex items-start gap-3">
        <span className="grid size-9 shrink-0 place-items-center rounded-md bg-surface-3 text-fg">
          <SquareTerminal size={16} strokeWidth={1.9} />
        </span>
        <div className="min-w-0">
          <h2 className="text-base font-medium text-pretty text-fg">Link the Kild CLI</h2>
          <p className="mt-0.5 text-[13px] text-pretty text-fg-muted">
            Enter the code <Rich text="`kild link`" /> shows in your terminal.
          </p>
        </div>
      </div>
      <Field htmlFor="cli-code" hint={letters.length ? `${letters.length} of ${CODE_LENGTH} letters. Any case; the dash is added for you.` : "Eight letters, any case. Pasting the whole code works too."} error={error}>
        <Input
          ref={focusOnMount}
          id="cli-code"
          aria-label="Code from your terminal"
          autoComplete="one-time-code"
          autoCapitalize="characters"
          spellCheck={false}
          inputMode="text"
          placeholder="XXXX-XXXX"
          maxLength={CODE_LENGTH + 2}
          value={raw}
          onChange={onChange}
          className="h-12 text-center font-mono text-xl tracking-[0.2em] uppercase placeholder:text-fg-faint"
        />
      </Field>
      <Button type="submit" variant="primary" size="lg" iconRight={ArrowRight} className="mt-3 w-full">
        Continue
      </Button>
    </form>
  );
}

// ---------------------------------------------------------------- sign in

function SignIn({ code }: { code: string }) {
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
          <KeyRound size={16} strokeWidth={1.9} />
        </span>
        <div className="min-w-0">
          <h2 className="text-base font-medium text-pretty text-fg">Sign in to link the Kild CLI</h2>
          <p className="mt-0.5 text-[13px] text-pretty text-fg-muted">
            Then you'll check the code <span className="font-mono text-fg">{code}</span> and approve.
          </p>
        </div>
      </div>
      <SignInNotice />
      <FormError error={error} attempt={attempt} />
      <Field label="Email" htmlFor="cli-signin-email">
        <Input ref={focusOnMount} id="cli-signin-email" type="email" inputMode="email" autoComplete="username" spellCheck={false} className="h-9" value={email} onChange={(e) => setEmail(e.target.value)} />
      </Field>
      <PasswordField id="cli-signin-password" label="Password" autoComplete="current-password" value={password} onChange={setPassword} />
      <Button type="submit" variant="primary" size="lg" iconRight={ArrowRight} className="mt-1 w-full" onClick={submit}>
        Sign in
      </Button>
      <SsoButtons redirect={`/cli/authorize?code=${encodeURIComponent(code)}`} className="mt-2" />
    </form>
  );
}

// ---------------------------------------------------------------- the request

function DeviceStep({ code }: { code: string }) {
  const poll = useSetting("ui.tokens.cli_poll");
  const q = useQuery({
    queryKey: tk.device(code),
    queryFn: () => tokensApi.deviceRequest(code),
    retry: false,
    // Only while waiting for the terminal: pending needs a person, the rest are final.
    refetchInterval: (query) => (query.state.data?.state === "approved" ? Math.max(500, poll) : false),
    refetchOnWindowFocus: (query) => query.state.data?.state === "approved",
  });
  const now = useTick(1000, q.data?.state === "pending");

  let view: { key: string; node: ReactNode };
  if (q.isPending) view = { key: "loading", node: <Loading /> };
  else if (q.isError) view = { key: "error", node: <RequestError err={q.error} code={code} /> };
  else {
    const d = q.data;
    const state = d.state === "pending" && Date.parse(d.expiresAt) <= now ? "expired" : d.state;
    view = { key: state, node: <StateView d={d} state={state} /> };
  }
  return <Swap k={view.key}>{view.node}</Swap>;
}

function StateView({ d, state }: { d: DeviceRequest; state: DeviceRequest["state"] }) {
  const again = useEnterAnother();
  switch (state) {
    case "pending":
      return <Approval d={d} />;
    case "approved":
      return <Waiting d={d} />;
    case "linked":
      return <Linked d={d} />;
    case "denied":
      return <Notice icon={Ban} title="Denied. Nothing was linked." body="Your terminal shows that the sign-in was refused, and no token was made. If that was a mistake, run `kild link` again." />;
    default:
      return (
        <Notice
          icon={Clock}
          title="This code has expired"
          body={`The code ${d.userCode} stopped working ${fullDate(d.expiresAt)}, so nothing can be approved with it. Codes only last a few minutes to keep stolen links useless. Run \`kild link\` again for a new one.`}
          action={
            <Button size="sm" onClick={again}>
              Enter a new code
            </Button>
          }
        />
      );
  }
}

function RequestError({ err, code }: { err: unknown; code: string }) {
  const again = useEnterAnother();
  const qc = useQueryClient();
  const enter = (
    <Button size="sm" onClick={again}>
      Enter the code again
    </Button>
  );
  if (err instanceof ApiError) {
    if (err.status === 404)
      return <Notice icon={SquareTerminal} title={`No sign-in is waiting for ${code}`} body="The code may be mistyped, or it was already used or cleaned up. Compare it with your terminal and enter it again, or run `kild link` for a new one." action={enter} />;
    if (err.status === 429) {
      const wait = err.retryAfter ? humanDuration(Math.ceil(err.retryAfter / 60) * 60_000) : "a few minutes";
      return <Notice icon={Clock} tone="warn" title="Too many wrong codes" body={`Your account tried too many codes that don't exist, so checking is paused (auth.cli.code_attempts). Wait ${wait}, then reload this page. If you didn't type them, someone may be guessing: change your password.`} />;
    }
    if (err.status === 403)
      return (
        <Notice
          icon={ShieldOff}
          tone="warn"
          title={err.message || "Browser sign-in for the CLI is off"}
          body={err.detail ?? "This instance doesn't allow `kild link` through the browser (auth.cli.enabled). Ask an admin to turn it on, or create a token under Settings › API tokens and run `kild link --token -`."}
        />
      );
    if (err.status === 401)
      return (
        <Notice
          icon={KeyRound}
          title="Your session ended"
          body="You were signed out while this page was open. Sign in again to approve the CLI."
          action={
            <Button size="sm" variant="primary" onClick={() => void qc.setQueryData(qk.session, null)}>
              Sign in again
            </Button>
          }
        />
      );
    if (err.status === 0) return <Notice icon={WifiOff} tone="danger" title={err.message} body={err.detail ?? "Check your connection and reload."} />;
  }
  const p = problemOf(err);
  return <Notice icon={TriangleAlert} tone="danger" title={p.what} body={`${p.why} ${p.fix}`} />;
}

// ---------------------------------------------------------------- approve

function Approval({ d }: { d: DeviceRequest }) {
  const qc = useQueryClient();
  const presets = useSetting("ui.tokens.cli_lifetimes");
  const own = choiceOf(d.scopes);
  const choices = scopeChoices(d.scopes);
  const lifetimes = lifetimeChoices(parsePresets(presets), d.lifetimeSeconds * 1000, d.maxLifetimeSeconds * 1000);
  const top = lifetimes.at(-1)?.ms ?? d.lifetimeSeconds * 1000;
  const [scope, setScope] = useState<ScopeChoice>(own);
  const [life, setLife] = useState(top);
  const [name, setName] = useState(d.tokenName);
  const [busy, setBusy] = useState<"approve" | "deny" | null>(null);
  const [error, setError] = useState<unknown>(null);
  const now = useTick(1000, true);
  const net = networkHint(d.network);
  const picked = choices.find((c) => c.id === scope) ?? choices[0]!;

  const decide = async (kind: "approve" | "deny") => {
    setBusy(kind);
    setError(null);
    try {
      const next =
        kind === "deny"
          ? await tokensApi.denyDevice(d.userCode)
          : await tokensApi.approveDevice(d.userCode, {
              name: name.trim() && name.trim() !== d.tokenName ? name.trim() : undefined,
              scopes: scope === own ? undefined : picked.scopes,
              lifetimeSeconds: life === d.lifetimeSeconds * 1000 ? undefined : Math.round(life / 1000),
            });
      qc.setQueryData(tk.device(d.userCode), next);
    } catch (err) {
      // 409: decided elsewhere (another tab, or the code expired); show what it is now.
      if (err instanceof ApiError && err.status === 409) await qc.invalidateQueries({ queryKey: tk.device(d.userCode) });
      else setError(err);
    } finally {
      setBusy(null);
    }
  };

  return (
    <div className="flex flex-col">
      <div className="mb-4 flex items-start gap-3">
        <OsIcon os={d.os} size={16} className="size-9 text-fg" />
        <div className="min-w-0">
          <h2 className="text-base font-medium text-pretty text-fg">Link the Kild CLI to your account?</h2>
          <p className="mt-0.5 text-[13px] text-pretty text-fg-muted">
            {d.clientName || "kild CLI"} {d.version} wants a token that acts as you.
          </p>
        </div>
      </div>

      <div className="mb-4 flex flex-col items-center gap-1 rounded-lg bg-surface-2 px-3 py-3 shadow-[inset_0_0_0_1px_var(--color-line)]">
        <span className="font-mono text-[28px] leading-9 font-semibold tracking-[0.18em] text-fg select-all">{d.userCode}</span>
        <span className="text-xs text-fg-muted">Check that this matches the code in your terminal</span>
      </div>

      <dl className="mb-3 grid grid-cols-[88px_minmax(0,1fr)] gap-x-3 gap-y-1.5 text-xs">
        <dt className="text-fg-subtle">Machine</dt>
        <dd className="truncate text-fg-muted">
          <span className="text-fg">{d.hostname || "Unknown"}</span> · {osLabel(d.os, d.arch)}
        </dd>
        <dt className="text-fg-subtle">Address</dt>
        <dd className="flex min-w-0 items-center gap-1.5">
          <span className="truncate font-mono text-fg-muted">{d.address}</span>
          <span className={cn("inline-flex shrink-0 items-center gap-1 rounded-full px-1.5 text-[10px] leading-4", net.tone === "ok" ? "bg-live/14 text-live" : "bg-warning/14 text-warning")}>
            {net.tone === "ok" ? <ShieldCheck size={10} aria-hidden /> : <ShieldAlert size={10} aria-hidden />}
            {net.tone === "ok" ? net.text : "Different network"}
          </span>
        </dd>
        <dt className="text-fg-subtle">Asked</dt>
        <dd className="text-fg-muted tabular">
          <Tip content={fullDate(d.createdAt)}>
            <span>{ago(Date.parse(d.createdAt), now)}</span>
          </Tip>
          <span className="text-fg-subtle"> · code expires </span>
          <Tip content={fullDate(d.expiresAt)}>
            <span className={cn("font-mono", Date.parse(d.expiresAt) - now < 60_000 && "text-warning")}>{countdown(d.expiresAt, now)}</span>
          </Tip>
        </dd>
      </dl>

      {net.tone === "warn" && (
        <div className="mb-3 flex gap-2.5 rounded-md bg-warning/10 px-3 py-2 text-xs text-pretty shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-warning)_30%,transparent)]">
          <ShieldAlert size={14} className="mt-0.5 shrink-0 text-warning" aria-hidden />
          <span className="text-fg">{net.text}. Someone may have sent you this link to get access to your account.</span>
        </div>
      )}

      <div className="mb-3 flex flex-col gap-3 border-t border-line pt-3">
        <Row label="Access" hint={picked.id === "requested" ? `As the CLI asked: ${picked.scopes.join(", ")}.` : SCOPE_CHOICES[picked.id as Exclude<ScopeChoice, "requested">].hint}>
          <Segmented<ScopeChoice> size="sm" aria-label="What the token may do" value={scope} onChange={setScope} items={choices.map((c) => ({ value: c.id, label: c.label, disabled: c.disabled }))} />
        </Row>
        <Row label="Lifetime" hint={`Until ${fullDate(new Date(now + life).toISOString())}. The CLI renews it while you use it.`}>
          <Segmented<string>
            size="sm"
            aria-label="Token lifetime"
            value={String(life)}
            onChange={(v) => setLife(Number(v))}
            items={lifetimes.map((c) => ({ value: String(c.ms), label: c.label, title: humanDuration(c.ms) }))}
          />
        </Row>
        <Row label="Name" hint={name.trim() ? "How it shows under Settings › API tokens › Linked CLIs." : "Give it a name to approve, e.g. the machine's."}>
          <Input aria-label="Token name" maxLength={200} value={name} onChange={(e) => setName(e.target.value)} className="h-7 text-[13px]" />
        </Row>
      </div>

      <AnimatePresence initial={false}>
        {!!error && (
          <motion.div initial={{ opacity: 0, height: 0 }} animate={{ opacity: 1, height: "auto" }} exit={{ opacity: 0, height: 0 }} className="overflow-hidden">
            <ProblemCard problem={problemOf(error)} className="mb-3" />
          </motion.div>
        )}
      </AnimatePresence>

      <p className="mb-3 flex items-center gap-1.5 text-xs text-fg">
        <TriangleAlert size={13} className="shrink-0 text-warning" aria-hidden />
        Only approve if you just ran <Rich text="`kild link`" /> yourself.
      </p>
      {/* Deny weighs as much as Approve (cross-device BCP 6.1.14); neither changes width while busy. */}
      <div className="grid grid-cols-2 gap-2">
        <Button size="lg" icon={Ban} disabled={busy === "approve"} onClick={() => decide("deny")}>
          Deny
        </Button>
        <Button size="lg" variant="primary" icon={ShieldCheck} disabled={busy === "deny" || !name.trim()} onClick={() => decide("approve")}>
          Approve
        </Button>
      </div>
    </div>
  );
}

function Row({ label, hint, children }: { label: string; hint: string; children: ReactNode }) {
  return (
    <div className="grid grid-cols-[88px_minmax(0,1fr)] items-start gap-x-3">
      <span className="pt-1 text-xs text-fg-subtle">{label}</span>
      <div className="flex min-w-0 flex-col items-start gap-1">
        {children}
        <span className="min-h-4 text-2xs leading-4 text-pretty text-fg-subtle">{hint}</span>
      </div>
    </div>
  );
}

// ---------------------------------------------------------------- after

function Waiting({ d }: { d: DeviceRequest }) {
  return (
    <div className="flex flex-col items-center gap-2 py-2 text-center">
      <span className="mb-1 grid size-10 place-items-center rounded-md bg-surface-2 text-fg-muted shadow-pop">
        <SpinnerFill size={18} />
      </span>
      <h2 className="text-base font-medium text-fg" aria-live="polite">
        Approved. Waiting for your terminal...
      </h2>
      <p className="text-[13px] text-pretty text-fg-muted">
        <span className="text-fg">{d.hostname || "The CLI"}</span> picks the token up on its next check, within a few seconds. Keep <Rich text="`kild link`" /> running. If it stopped, run it again: nothing was linked yet.
      </p>
    </div>
  );
}

function Linked({ d }: { d: DeviceRequest }) {
  return (
    <div className="flex flex-col items-center gap-2 py-2 text-center">
      <CheckBurst />
      <h2 className="text-base font-medium text-fg" aria-live="polite">
        Linked. You can close this tab.
      </h2>
      <p className="text-[13px] text-pretty text-fg-muted">
        <span className="text-fg">{d.hostname || "Your terminal"}</span> is signed in. Revoke it any time under{" "}
        <Link to="/tokens" className="text-fg underline-offset-2 hover:underline">
          Settings › API tokens
        </Link>
        .
      </p>
    </div>
  );
}

/** A green disc that springs in, then its check draws. */
function CheckBurst() {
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
